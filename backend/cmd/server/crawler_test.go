package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/crawlerupload"
	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/preview"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

type finishingRoundTripper func(*http.Request) (*http.Response, error)

func (f finishingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type finishingResponseBody struct {
	io.ReadCloser
	afterClose func()
}

func (b finishingResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.afterClose()
	return err
}

type finishingUploadDrive struct {
	serverFakeKindDrive
	beforeUpload func(context.Context) error
	payload      []byte
}

func (d *finishingUploadDrive) EnsureDir(context.Context, string) (string, error) {
	return "uploads", nil
}
func (d *finishingUploadDrive) Rename(context.Context, string, string) error { return nil }
func (d *finishingUploadDrive) UploadAndReportHash(ctx context.Context, _, _ string, r io.Reader, size int64) (crawlerupload.UploadResult, error) {
	if err := d.beforeUpload(ctx); err != nil {
		return crawlerupload.UploadResult{}, err
	}
	var err error
	d.payload, err = io.ReadAll(r)
	return crawlerupload.UploadResult{FileID: "uploaded-video", Size: size}, err
}

type finishingGenerator struct {
	serverFakeTeaserGenerator
	dir           string
	beforePreview func(context.Context) error
}

func (g *finishingGenerator) Generate(ctx context.Context, link *drives.StreamLink, duration float64, request preview.MediaRequest) (preview.Media, error) {
	if g.beforePreview != nil {
		if err := g.beforePreview(ctx); err != nil {
			return preview.Media{}, err
		}
	}
	return g.serverFakeTeaserGenerator.Generate(ctx, link, duration, request)
}
func (g *finishingGenerator) MoveToLocal(_ string, id string) (string, error) {
	path := filepath.Join(g.dir, id+".mp4")
	return path, os.WriteFile(path, []byte("preview"), 0o600)
}
func (g *finishingGenerator) GenerateThumbnail(ctx context.Context, _ *drives.StreamLink, id string, _ float64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	g.record("thumbnail:" + id)
	path := filepath.Join(g.dir, id+".jpg")
	return path, os.WriteFile(path, []byte("thumbnail"), 0o600)
}

func newCrawlerFinishingHarness(t *testing.T, ctx context.Context, scriptBody string, withTarget bool) (string, *App, *scriptcrawler.Driver, *finishingUploadDrive, *finishingGenerator, string) {
	t.Helper()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	script := filepath.Join(root, "crawler.py")
	writeTestFile(t, script, scriptBody)
	source := scriptcrawler.New(scriptcrawler.Config{ID: "crawler", RootDir: filepath.Join(root, "source")})
	if err := source.Init(ctx); err != nil {
		t.Fatal(err)
	}
	target := &finishingUploadDrive{serverFakeKindDrive: serverFakeKindDrive{id: "target", kind: "test-upload"}}
	creds := map[string]string{"script_path": script, "target_new": "1"}
	if withTarget {
		creds["upload_drive_id"] = target.ID()
	}
	for _, d := range []*catalog.Drive{
		{ID: source.ID(), Kind: scriptcrawler.Kind, Name: "Crawler", RootID: "/", Credentials: creds},
		{ID: target.ID(), Kind: target.Kind(), RootID: "/"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	reg := proxy.NewRegistry()
	reg.Set(source.ID(), source)
	reg.Set(target.ID(), target)
	app := &App{cat: cat, registry: reg, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: root}}}
	app.crawlerUploader = crawlerupload.New(crawlerupload.Config{Catalog: cat, Registry: reg, GetDrive: app.activeDriveConfig, PreviewEnabled: app.previewEnabled})
	gen := &finishingGenerator{dir: root}
	return root, app, source, target, gen, script
}

func TestPausedCrawlerFinishesGenerationAndUpload(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "ffprobe")
	if runtime.GOOS == "windows" {
		probe += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", probe, "./testdata/ffprobe").CombinedOutput(); err != nil {
		t.Fatalf("build ffprobe stub: %v\n%s", err, out)
	}
	const scriptBody = `CRAWLER_NAME = "Finishing test"
CRAWLER_PROTOCOL = "crawler.v3"
import json, sys
def read(): return json.loads(sys.stdin.readline())
def send(c, kind, **fields): print(json.dumps(dict(type=kind,request_id=c["request_id"],**fields)),flush=True)
c=read();send(c,"page",items=[dict(discovery_key="one",locator={}),dict(discovery_key="two",locator={})],next_cursor=None)
c=read();send(c,"item",discovery_key="one",source_id="one",title="Complete",media=dict(type="url",url="http://download.test/video.mp4"))
c=read()
assert c["type"]=="stop", "must not resolve the next video"
send(c,"stopped")
`
	for _, mode := range []string{"import", "generation", "upload", "upload_failure", "local_only", "preview_disabled", "pending_config"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			root, app, source, target, gen, script := newCrawlerFinishingHarness(t, ctx, scriptBody, mode != "local_only")
			app.previewGate.Set(mode != "preview_disabled")
			runCtx, runCancel := context.WithCancel(ctx)
			t.Cleanup(runCancel)
			runner := startPausedTestGeneration(t, runCtx, app, source, gen, gen)
			pause := func() error {
				generating := !runner.Status().Paused
				if !app.stopDriveTasks(ctx, source.ID()) || !app.stopDriveTasks(ctx, source.ID()) {
					return errors.New("pause lost active crawler task")
				}
				if !app.driveHasActiveWork(source.ID()) || (generating && runner.Status().Paused) {
					return errors.New("pause released ownership or stopped generation")
				}
				return nil
			}
			gen.beforePreview = func(ctx context.Context) error {
				if mode == "generation" {
					return pause()
				}
				return ctx.Err()
			}
			var taskID, localFile string
			target.beforeUpload = func(uploadCtx context.Context) error {
				if mode == "upload" {
					if err := pause(); err != nil {
						return err
					}
				}
				if uploadCtx.Err() != nil {
					return uploadCtx.Err()
				}
				res, err := app.cat.GetCrawlerTask(uploadCtx, source.ID(), taskID)
				if err != nil || res.State != "running" || res.Stage != "upload" {
					return fmt.Errorf("task state before upload: %+v err=%v", res, err)
				}
				v, err := app.cat.GetVideo(uploadCtx, res.ImportedVideoIDs[0])
				if err != nil {
					return err
				}
				localFile = v.FileID
				if v.ThumbnailURL == "" || (mode != "preview_disabled" && v.PreviewStatus != "ready") {
					return fmt.Errorf("upload preceded generation: %+v", v)
				}
				if mode == "upload_failure" {
					return errors.New("destination unavailable")
				}
				return nil
			}
			crawler := scriptcrawler.NewCrawler(scriptcrawler.CrawlerConfig{
				Driver: source, Catalog: app.cat, ScriptPath: script, FFprobePath: probe,
				OnProgress: func(r crawljob.Result) { app.updateDriveScanProgress(source.ID(), r.Checked, r.NewVideos) },
				HTTPClient: &http.Client{Transport: finishingRoundTripper(func(req *http.Request) (*http.Response, error) {
					if err := req.Context().Err(); err != nil {
						return nil, err
					}
					body := finishingResponseBody{ReadCloser: io.NopCloser(strings.NewReader("complete-video")), afterClose: func() {
						if mode == "generation" || mode == "upload" {
							return
						}
						if err := pause(); err != nil {
							t.Error(err)
						}
						if mode == "pending_config" {
							for _, id := range []string{source.ID(), target.ID()} {
								_, _ = app.activeDriveConfig(ctx, id)
								g := app.driveOperationGate(id)
								g.mu.Lock()
								g.pending = true
								g.beginBlockedLocked()
								g.mu.Unlock()
							}
						}
					}}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
				})},
			})
			app.scriptCrawlers = map[string]*scriptcrawler.Crawler{source.ID(): crawler}
			taskCtx, accepted, task, release, err := app.acceptCrawlerTask(ctx, source.ID())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			taskID = task.Result.TaskID
			result, runErr := app.executeCrawlerTask(taskCtx, source.ID(), accepted, task)
			if !errors.Is(runErr, context.Canceled) || result.State != "canceled" || result.NewVideos != 1 || !result.StopRequested {
				t.Fatalf("result=%+v err=%v", result, runErr)
			}
			v, err := app.cat.GetVideo(context.Background(), result.ImportedVideoIDs[0])
			if err != nil || v.ThumbnailURL == "" || (mode != "preview_disabled" && v.PreviewStatus != "ready") {
				t.Fatalf("video = %+v err=%v", v, err)
			}
			assertPathExists(t, filepath.Join(root, v.ID+".jpg"), true)
			if mode != "preview_disabled" {
				assertPathExists(t, filepath.Join(root, v.PreviewLocal), true)
			}
			if mode == "upload_failure" || mode == "local_only" {
				if v.DriveID != source.ID() {
					t.Fatalf("local/failed video migrated: %+v", v)
				}
				if data, err := os.ReadFile(filepath.Join(source.VideosDir(), v.FileID)); err != nil || string(data) != "complete-video" {
					t.Fatalf("local file lost: %q %v", data, err)
				}
			} else {
				if v.DriveID != target.ID() || string(target.payload) != "complete-video" {
					t.Fatalf("upload mismatch: %+v payload=%q", v, target.payload)
				}
				assertPathExists(t, filepath.Join(source.VideosDir(), localFile), false)
			}
			if mode == "upload_failure" {
				if results, err := app.cat.LatestCrawlerUploadResults(context.Background()); err != nil || results[source.ID()].State != "failed" || results[source.ID()].FailedCount != 1 {
					t.Fatalf("upload failure missing: %+v %v", results, err)
				}
				if len(result.Issues) < 2 || result.Issues[0].Stage != "upload" {
					t.Fatalf("crawl hid upload failure: %+v", result)
				}
			}
			release()
			if app.driveHasActiveWork(source.ID()) {
				t.Fatal("finished task still owns source drive")
			}
		})
	}
}

func TestFailedCrawlerProcessesBacklogAndRestoreRequests(t *testing.T) {
	t.Parallel()
	const scriptBody = `CRAWLER_NAME = "Backlog test"
CRAWLER_PROTOCOL = "crawler.v3"
import json, sys
c=json.loads(sys.stdin.readline())
print(json.dumps(dict(type="error", request_id=c["request_id"], scope="source", code="source_unavailable", message="site unavailable", retryable=False)),flush=True)
`
	for _, uploadFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("uploadFails=%v", uploadFails), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, app, source, target, gen, script := newCrawlerFinishingHarness(t, ctx, scriptBody, true)
			for _, id := range []string{"backlog", "restore"} {
				payload := id + "-video"
				writeTestFile(t, filepath.Join(source.VideosDir(), id+".mp4"), payload)
				if err := app.cat.UpsertVideo(ctx, &catalog.Video{
					ID: scriptcrawler.BuildVideoID(source.ID(), id), DriveID: source.ID(), FileID: id + ".mp4",
					FileName: id + ".mp4", Title: id, Size: int64(len(payload)), Ext: "mp4", PreviewStatus: "pending", FingerprintStatus: "pending",
				}); err != nil {
					t.Fatal(err)
				}
			}
			restoreID := scriptcrawler.BuildVideoID(source.ID(), "restore")
			if err := app.cat.DeleteVideoWithTombstoneOptions(ctx, restoreID, catalog.DeleteVideoTombstoneOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := app.cat.RemoveDeletedVideo(ctx, restoreID); err != nil {
				t.Fatal(err)
			}
			runCtx, runCancel := context.WithCancel(ctx)
			t.Cleanup(runCancel)
			startPausedTestGeneration(t, runCtx, app, source, gen, gen)
			var taskID string
			backlogID := scriptcrawler.BuildVideoID(source.ID(), "backlog")
			target.beforeUpload = func(ctx context.Context) error {
				task, err := app.cat.GetCrawlerTask(ctx, source.ID(), taskID)
				if err != nil {
					return err
				}
				v, err := app.cat.GetVideo(ctx, backlogID)
				if err != nil {
					return err
				}
				if task.State != "running" || task.Stage != "upload" || task.NewVideos != 0 || v.PreviewStatus != "ready" || v.ThumbnailURL == "" || v.FingerprintStatus != "ready" {
					t.Errorf("backlog upload preceded generation: task=%+v video=%+v", task, v)
				}
				if uploadFails {
					return errors.New("destination unavailable")
				}
				return ctx.Err()
			}
			app.scriptCrawlers = map[string]*scriptcrawler.Crawler{source.ID(): scriptcrawler.NewCrawler(scriptcrawler.CrawlerConfig{Driver: source, Catalog: app.cat, ScriptPath: script})}
			taskCtx, accepted, task, release, err := app.acceptCrawlerTask(ctx, source.ID())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			taskID = task.Result.TaskID
			result, runErr := app.executeCrawlerTask(taskCtx, source.ID(), accepted, task)
			var sourceErr *scriptcrawler.ScriptError
			if !errors.As(runErr, &sourceErr) || result.State != "failed" || result.StopReason != "source_error" || result.NewVideos != 0 {
				t.Fatalf("result=%+v err=%v", result, runErr)
			}
			uploads, err := app.cat.CrawlerTaskUploads(ctx, taskID)
			if err != nil || len(uploads) != 1 {
				t.Fatalf("uploads = %+v err=%v", uploads, err)
			}
			if uploadFails {
				if uploads[0].State != "failed" || result.Failed != 2 || result.Issues[0].Stage != "upload" {
					t.Fatalf("upload failure hidden: result=%+v uploads=%+v", result, uploads)
				}
			} else if uploads[0].UploadedCount != 1 || string(target.payload) != "backlog-video" {
				t.Fatalf("backlog not uploaded: %+v payload=%q", uploads, target.payload)
			}
			if _, err := app.cat.GetVideo(ctx, restoreID); err != nil {
				t.Fatalf("restoration failed: %v", err)
			}
			if reqs, err := app.cat.ListCrawlerRestoreRequests(ctx, source.ID()); err != nil || len(reqs) != 0 {
				t.Fatalf("restore requests remained: %+v %v", reqs, err)
			}
			waitGenerationIdle(t, app, source.ID())
		})
	}
}

func TestCleanupLegacyDeletedCrawlersRemovesOnlyUnconfiguredSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	const ghostID, activeID, targetID = "crawler-deleted", "crawler-active", "target-drive"
	for _, d := range []*catalog.Drive{
		{ID: ghostID, Kind: scriptcrawler.Kind, Name: "Deleted", RootID: "/", Credentials: map[string]string{"upload_drive_id": targetID}},
		{ID: activeID, Kind: scriptcrawler.Kind, Name: "Active", RootID: "/", Credentials: map[string]string{"script_path": "/tmp/active.py"}},
		{ID: targetID, Kind: "pikpak", Name: "Target"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	ghostDir := filepath.Join(root, "scriptcrawlers", ghostID)
	writeTestFile(t, filepath.Join(ghostDir, "videos", "source.mp4"), "local")
	activeSentinel := filepath.Join(root, "scriptcrawlers", activeID, "keep.txt")
	writeTestFile(t, activeSentinel, "keep")

	now := time.Now()
	localID := scriptcrawler.BuildVideoID(ghostID, "source")
	migratedID := scriptcrawler.BuildVideoID(ghostID, "migrated")
	for _, v := range []*catalog.Video{
		{ID: localID, DriveID: ghostID, FileID: "source.mp4", FileName: "source.mp4", Title: "Local", Size: 5, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: migratedID, DriveID: targetID, FileID: "remote", FileName: "remote.mp4", Title: "Migrated", Size: 10, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
	} {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, scriptcrawler.Kind, ghostID, "source", "imported", localID, "", 5); err != nil {
		t.Fatal(err)
	}
	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: filepath.Join(root, "previews")}}}
	stats, err := app.cleanupLegacyDeletedCrawlers(ctx)
	if err != nil || stats.RemovedCrawlers != 1 || stats.RemovedVideos != 1 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
	if _, err := cat.GetDrive(ctx, ghostID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ghost drive err = %v", err)
	}
	if _, err := cat.GetVideo(ctx, localID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("local video err = %v", err)
	}
	if _, err := cat.GetVideo(ctx, migratedID); err != nil {
		t.Fatalf("migrated video missing: %v", err)
	}
	if ids, err := cat.ListCrawlerSourceIDs(ctx, scriptcrawler.Kind, ghostID); err != nil || len(ids) != 1 || ids[0] != "migrated" {
		t.Fatalf("source ids = %v err=%v", ids, err)
	}
	assertPathExists(t, ghostDir, false)
	assertPathExists(t, activeSentinel, true)
	if _, err := cat.GetDrive(ctx, activeID); err != nil {
		t.Fatal(err)
	}
	if second, err := app.cleanupLegacyDeletedCrawlers(ctx); err != nil || second.RemovedCrawlers != 0 || second.RemovedVideos != 0 {
		t.Fatalf("repeat stats = %+v err=%v", second, err)
	}
}

func TestCleanupOrphanCrawlerArtifactsRemovesTempOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	previewDir := filepath.Join(root, "previews")
	cat, _ := openTestCatalog(t)
	activeScript := filepath.Join(root, "crawler-scripts", "import-active", "active.py")
	orphanImportDir := filepath.Join(root, "crawler-scripts", "import-orphan")
	writeTestFile(t, activeScript, "active")
	writeTestFile(t, filepath.Join(orphanImportDir, "stale.py"), "stale")
	if err := cat.UpsertDrive(ctx, &catalog.Drive{
		ID: "crawler-1", Kind: scriptcrawler.Kind, Name: "Active", RootID: "/",
		Credentials: map[string]string{"script_file": "import-active/active.py"},
	}); err != nil {
		t.Fatal(err)
	}

	driveDir := filepath.Join(root, "scriptcrawlers", "crawler-1")
	orphanWorkspace := filepath.Join(driveDir, ".crawl", "task-crashed")
	writeTestFile(t, filepath.Join(orphanWorkspace, "job.json"), "{}")
	pendingVideoID := scriptcrawler.BuildVideoID("crawler-1", "pending-publish")
	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: pendingVideoID, DriveID: "crawler-1", FileID: "pending-publish.mp4", FileName: "pending-publish.mp4",
		Title: "Committed", Size: 7, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	keepVideo := filepath.Join(driveDir, "videos", "committed.mp4")
	orphanVideoPart := filepath.Join(driveDir, "videos", "aborted.mp4.part")
	pendingVideoPart := filepath.Join(driveDir, "videos", "pending-publish.mp4.part")
	pendingVideoFinal := filepath.Join(driveDir, "videos", "pending-publish.mp4")
	keepThumb := filepath.Join(driveDir, "thumbs", "committed.jpg")
	orphanThumbPart := filepath.Join(driveDir, "thumbs", "aborted.jpg.part")
	pendingCommonThumbPart := filepath.Join(previewDir, "thumbs", pendingVideoID+".jpg.part")
	pendingCommonThumbFinal := filepath.Join(previewDir, "thumbs", pendingVideoID+".jpg")
	orphanCommonThumbPart := filepath.Join(previewDir, "thumbs", "nonexistent.jpg.part")
	for _, f := range []string{keepVideo, orphanVideoPart, pendingVideoPart, keepThumb, orphanThumbPart, pendingCommonThumbPart, orphanCommonThumbPart} {
		writeTestFile(t, f, "payload")
	}

	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
	stats, err := app.cleanupOrphanCrawlerArtifacts(ctx)
	if err != nil || stats.ReconciledPartFiles != 2 || stats.RemovedWorkspaces != 1 || stats.RemovedPartFiles != 3 || stats.RemovedScriptImports != 1 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
	for _, gone := range []string{orphanWorkspace, orphanVideoPart, orphanThumbPart, orphanCommonThumbPart, pendingVideoPart, pendingCommonThumbPart, orphanImportDir} {
		assertPathExists(t, gone, false)
	}
	for _, kept := range []string{keepVideo, keepThumb, pendingVideoFinal, pendingCommonThumbFinal, activeScript} {
		assertPathExists(t, kept, true)
	}
}

func TestCrawlerUploadSchedulingAndRunState(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	scriptPath := filepath.Join(root, "crawler.py")
	writeTestFile(t, scriptPath, "CRAWLER_NAME = \"Saved\"\nCRAWLER_PROTOCOL = 'crawler.v3'\n")
	if err := cat.UpsertDrive(ctx, &catalog.Drive{
		ID: "crawler-main", Kind: scriptcrawler.Kind, Name: "Crawler", RootID: "/",
		Credentials: map[string]string{"script_path": scriptPath, "target_new": "10"},
	}); err != nil {
		t.Fatal(err)
	}
	migrator := &serverFakeCrawlerUploadRunner{}
	reg := proxy.NewRegistry()
	app := &App{
		cfg:             &config.Config{Storage: config.Storage{LocalPreviewDir: filepath.Join(root, "previews")}},
		cat:             cat,
		registry:        reg,
		scriptCrawlers:  map[string]*scriptcrawler.Crawler{},
		crawlerUploader: migrator,
	}

	// updateScriptCrawlerRunState preserves credentials and sets last_crawl_at.
	if err := app.updateScriptCrawlerRunState(ctx, "crawler-main", nil); err != nil {
		t.Fatal(err)
	}
	if d, _ := cat.GetDrive(ctx, "crawler-main"); d.Status != "ok" || d.Credentials["last_crawl_at"] == "" || d.Credentials["target_new"] != "10" {
		t.Fatalf("run state = %+v", d)
	}

	// finishCrawlerProcessing skips without upload_drive_id, runs once target is set.
	app.finishCrawlerProcessing(ctx, "crawler-main")
	if migrator.called.Load() != 0 {
		t.Fatal("migrated without upload target")
	}
	d, _ := cat.GetDrive(ctx, "crawler-main")
	d.Credentials["upload_drive_id"] = "pikpak-target"
	if err := cat.UpsertDrive(ctx, d); err != nil {
		t.Fatal(err)
	}
	// reloadDriveRuntime attaches crawler without starting async upload migration.
	if err := app.reloadDriveRuntime(ctx, "crawler-main"); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get("crawler-main"); !ok {
		t.Fatal("crawler not attached")
	}
	time.Sleep(60 * time.Millisecond)
	if migrator.called.Load() != 0 {
		t.Fatal("reload started upload migration")
	}

	app.finishCrawlerProcessing(ctx, "crawler-main")
	if migrator.called.Load() != 1 || migrator.lastDriveID() != "crawler-main" {
		t.Fatalf("post-crawl migration calls=%d drive=%q", migrator.called.Load(), migrator.lastDriveID())
	}

	// Manual upload admits both ready and pending-fingerprint videos, and rejects when global uploader is busy.
	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: scriptcrawler.BuildVideoID("crawler-main", "s1"), DriveID: "crawler-main", FileID: "s1.mp4",
		FileName: "s1.mp4", Title: "S1", Size: 123, Ext: "mp4", PreviewStatus: "ready",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	reg.Set("pikpak-target", &serverFakeKindDrive{id: "pikpak-target", kind: "pikpak"})
	if accepted, msg := app.scheduleManualCrawlerUploadMigration(ctx, "crawler-main"); !accepted {
		t.Fatalf("manual upload rejected: %s", msg)
	}
	waitUntil(t, time.Second, "manual upload finish", func() bool {
		return migrator.called.Load() == 2 && !app.driveHasActiveWork("crawler-main")
	})
	migrator.rejectStart.Store(true)
	if accepted, msg := app.scheduleManualCrawlerUploadMigration(ctx, "crawler-main"); accepted || msg == "" {
		t.Fatalf("accepted=%v msg=%q, want busy rejection", accepted, msg)
	}
}

func TestScriptCrawlerDeleteCleanupAndPathGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	localDir := filepath.Join(root, "previews")
	cat, _ := openTestCatalog(t)
	const driveID = "crawler-main"
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: driveID, Kind: scriptcrawler.Kind, Name: "Crawler", RootID: "/"}); err != nil {
		t.Fatal(err)
	}
	app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat, registry: proxy.NewRegistry()}
	crawlerStorage := app.scriptCrawlerDriveDir(driveID)
	localPreview := filepath.Join(localDir, "scriptcrawler-crawler-main-source.mp4")
	localThumb := filepath.Join(localDir, "thumbs", "scriptcrawler-crawler-main-source.jpg")
	migratedPreview := filepath.Join(localDir, "scriptcrawler-crawler-main-migrated.mp4")
	migratedThumb := filepath.Join(localDir, "thumbs", "scriptcrawler-crawler-main-migrated.jpg")
	for _, p := range []string{
		filepath.Join(crawlerStorage, "videos", "source.mp4"),
		filepath.Join(crawlerStorage, ".crawl", "seen.txt"),
		localPreview, localThumb, migratedPreview, migratedThumb,
	} {
		writeTestFile(t, p, "asset")
	}
	now := time.Now()
	for _, v := range []*catalog.Video{
		{ID: "scriptcrawler-crawler-main-source", DriveID: driveID, FileID: "source.mp4", Title: "Local", PreviewLocal: localPreview, PreviewStatus: "ready", ThumbnailURL: "/p/thumb/scriptcrawler-crawler-main-source"},
		{ID: "scriptcrawler-crawler-main-migrated", DriveID: "PikPak", FileID: "pikpak-id", Title: "Migrated", PreviewLocal: migratedPreview, PreviewStatus: "ready", ThumbnailURL: "/p/thumb/scriptcrawler-crawler-main-migrated"},
	} {
		v.PublishedAt, v.CreatedAt, v.UpdatedAt = now, now, now
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := app.cleanupDriveVideosForDelete(ctx, driveID); err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, err := cat.GetVideo(ctx, "scriptcrawler-crawler-main-source"); err != sql.ErrNoRows {
		t.Fatalf("local row err = %v", err)
	}
	if _, err := cat.GetVideo(ctx, "scriptcrawler-crawler-main-migrated"); err != nil {
		t.Fatalf("migrated row missing: %v", err)
	}
	assertPathExists(t, crawlerStorage, false)
	assertPathExists(t, localPreview, false)
	assertPathExists(t, localThumb, false)
	assertPathExists(t, migratedPreview, true)
	assertPathExists(t, migratedThumb, true)

	// Path traversal guard rejects "." and "..".
	sentinel := filepath.Join(root, "keep.txt")
	writeTestFile(t, sentinel, "keep")
	for _, unsafe := range []string{".", ".."} {
		if err := app.removeScriptCrawlerStorageForDelete(unsafe); err == nil {
			t.Fatalf("unsafe driveID %q accepted", unsafe)
		}
	}
	assertPathExists(t, sentinel, true)
}
