package scriptcrawler

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/persistence"
)

const pythonSessionPrelude = `import json, sys, os, time
job = json.load(open(sys.argv[sys.argv.index("--job")+1]))
def read(): return json.loads(sys.stdin.readline())
def send(command, kind, **fields):
    print(json.dumps(dict(type=kind, request_id=command["request_id"], **fields)), flush=True)
def stop():
    command=read()
    assert command["type"] == "stop"
    send(command, "stopped")
`

func newRuntimeTestCrawler(t *testing.T, body, protocol string, mutate func(*CrawlerConfig)) *Crawler {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatal("Python is required for protocol tests")
	}
	dir := t.TempDir()
	cat, err := catalog.Open(filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	script := filepath.Join(dir, "crawler.py")
	if err := os.WriteFile(script, []byte("CRAWLER_NAME = 'Runtime Test'\nCRAWLER_PROTOCOL = '"+protocol+"'\n"+pythonSessionPrelude+body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := CrawlerConfig{
		Driver:           New(Config{ID: "runtime-test", RootDir: filepath.Join(dir, "crawler")}),
		Catalog:          cat,
		ScriptPath:       script,
		RunTimeout:       3 * time.Second,
		OperationTimeout: time.Second,
		StopGrace:        200 * time.Millisecond,
		FFprobePath:      writeScriptCrawlerFFprobeStub(t, dir, true),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewCrawler(cfg)
}

type importRoundTripper func(*http.Request) (*http.Response, error)

func (f importRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type importResponseBody struct {
	io.Reader
	onClose func()
}

func (b importResponseBody) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	return nil
}

func TestKnownSourcesAndDiscoveryAliases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Pre-bound aliases and known source IDs skip resolve.
	c := newRuntimeTestCrawler(t, `c=read()
send(c,"page",items=[dict(discovery_key="direct",source_id="known",locator={}),dict(discovery_key="alias",locator={})],next_cursor=None)
stop()
`, ProtocolV3, nil)
	if err := c.cfg.Catalog.MarkCrawlerSourceSeen(ctx, Kind, c.cfg.Driver.ID(), "known", "imported", "video", "", 1); err != nil {
		t.Fatal(err)
	}
	if err := c.cfg.Catalog.BindCrawlerDiscovery(ctx, c.cfg.Driver.ID(), "alias", "known"); err != nil {
		t.Fatal(err)
	}
	if r, err := c.RunOnce(ctx, 1); err != nil || r.Known != 2 || r.ResolveCalls != 0 || r.NewVideos != 0 || r.StopReason != "source_exhausted" {
		t.Fatalf("%+v %v", r, err)
	}

	// Resolving an unknown discovery_key that maps to a known source_id creates an alias for subsequent runs.
	c2 := newRuntimeTestCrawler(t, `c=read(); send(c,"page",items=[dict(discovery_key="new-alias",locator={})],next_cursor=None)
c=read()
if c["type"]=="resolve":
    send(c,"item",discovery_key="new-alias",source_id="known",title="Known",media=dict(type="url",url="https://unused.example/video.mp4"))
    stop()
else:
    assert c["type"]=="stop"
    send(c,"stopped")
`, ProtocolV3, nil)
	if err := c2.cfg.Catalog.MarkCrawlerSourceSeen(ctx, Kind, c2.cfg.Driver.ID(), "known", "imported", "existing", "", 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if r, err := c2.RunOnce(ctx, 1); err != nil || r.Known != 1 || r.Resolved != 1-i {
			t.Fatalf("run=%d %+v %v", i, r, err)
		}
	}
}

func TestCrawlerFeedSnapshotAndSharedIdentity(t *testing.T) {
	t.Parallel()
	mediaURL := serveScriptCrawlerMedia(t, "video")
	body := testFeedsDeclaration + fmt.Sprintf(`c=read()
send(c,"page",items=[dict(discovery_key="one",source_id="one",locator={})],next_cursor=None)
c=read()
if c["type"] == "resolve":
    send(c,"item",discovery_key="one",source_id="one",title=job["feed_id"],media=dict(type="url",url=%q))
    stop()
else:
    assert c["type"] == "stop"
    send(c,"stopped")
`, mediaURL)
	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) { cfg.FeedID = "hot" })
	source, err := os.ReadFile(c.cfg.ScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	task, err := c.Prepare(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	// Mutating feed config and script after Prepare must not affect the snapshotted task.
	c.cfg.FeedID = "latest"
	if err := os.WriteFile(c.cfg.ScriptPath, []byte("broken replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := c.RunTask(ctx, task, nil)
	if err != nil || result.NewVideos != 1 || result.FeedID != "hot" || result.FeedLabel != "最热" {
		t.Fatalf("snapshot result=%+v err=%v", result, err)
	}
	if video, err := c.cfg.Catalog.GetVideo(ctx, importVideoID(c.cfg.Driver.ID(), "one")); err != nil || video.Title != "hot" {
		t.Fatalf("script did not receive snapshot feed: %+v %v", video, err)
	}
	if stored, err := c.cfg.Catalog.GetCrawlerTask(ctx, c.cfg.Driver.ID(), result.TaskID); err != nil || stored.FeedID != "hot" || stored.FeedLabel != "最热" {
		t.Fatalf("stored feed=%+v err=%v", stored, err)
	}
	// New run must reject broken script on Prepare.
	if _, err := c.Prepare(ctx, 1, ""); err == nil {
		t.Fatal("new run accepted invalid script")
	}
	// Restoring script under a different feed shares crawler identity (skips resolve).
	if err := os.WriteFile(c.cfg.ScriptPath, source, 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err = c.RunOnce(ctx, 1); err != nil || result.FeedID != "latest" || result.NewVideos != 0 || result.Known != 1 || result.ResolveCalls != 0 {
		t.Fatalf("identity changed across feeds: %+v %v", result, err)
	}
}

func TestScopeAndRetryPolicies(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"not_found", "auth_required", "rate_limited"} {
		t.Run(code, func(t *testing.T) {
			body := `c=read(); send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read(); send(c,"error",scope="item",code="` + code + `",message="test",retryable=True,retry_after_seconds=1)
`
			if code == "not_found" {
				body += "stop()\n"
			}
			if code == "rate_limited" {
				body += `c=read(); send(c,"item",discovery_key="one",source_id="known",title="known",media=dict(type="url",url="https://unused.example/video.mp4")); stop()`
			}
			c := newRuntimeTestCrawler(t, body, ProtocolV3, nil)
			_ = c.cfg.Catalog.MarkCrawlerSourceSeen(context.Background(), Kind, c.cfg.Driver.ID(), "known", "imported", "video", "", 1)
			r, err := c.RunOnce(context.Background(), 1)
			switch code {
			case "not_found":
				if err == nil || r.Failed != 1 || r.Retries != 0 || r.State != "failed" {
					t.Fatalf("%+v %v", r, err)
				}
			case "auth_required":
				if err == nil || r.StopReason != "source_error" || r.Retries != 0 {
					t.Fatalf("%+v %v", r, err)
				}
			case "rate_limited":
				if err != nil || r.Retries != 1 || r.ResolveCalls != 2 || r.Known != 1 {
					t.Fatalf("%+v %v", r, err)
				}
			}
		})
	}
}

func TestActualImportTargetStopsResolveAndFailedCandidatesRemainRetryable(t *testing.T) {
	t.Parallel()
	mediaURL := serveScriptCrawlerMedia(t, "video")
	c := newRuntimeTestCrawler(t, fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="bad",locator={}),dict(discovery_key="good",locator={}),dict(discovery_key="extra",locator={})],next_cursor=None)
c=read(); assert c["candidate"]["discovery_key"]=="bad"
send(c,"item",discovery_key="bad",source_id="bad",title="Bad",media=dict(type="url",url="http://127.0.0.1:1/not-found"))
c=read(); assert c["candidate"]["discovery_key"]=="good"
send(c,"item",discovery_key="good",source_id="源站:123/视频",title="Good",media=dict(type="url",url=%q))
stop()
`, mediaURL), ProtocolV3, nil)
	ctx := context.Background()
	r, err := c.RunOnce(ctx, 1)
	if err == nil || r.NewVideos != 1 || r.Failed != 1 || r.ResolveCalls != 2 || r.Checked != 3 || !r.TargetReached || r.StopReason != "target_reached" {
		t.Fatalf("%+v %v", r, err)
	}
	if known, err := c.cfg.Catalog.KnownCrawlerCandidates(ctx, r.DriveID, []catalog.CrawlerIdentity{{DiscoveryKey: "bad"}, {DiscoveryKey: "good"}}); err != nil || known["bad"] || !known["good"] {
		t.Fatalf("history=%v %v", known, err)
	}
	if videos, err := c.cfg.Catalog.ListVideosByDrive(ctx, r.DriveID); err != nil || len(videos) != 1 || filepath.Base(videos[0].FileID) != videos[0].FileID {
		t.Fatalf("%+v %v", videos, err)
	}
	if sources, err := c.cfg.Catalog.ListCrawlerSourceIDs(ctx, Kind, r.DriveID); err != nil || len(sources) != 1 || sources[0] != "源站:123/视频" {
		t.Fatalf("sources=%v %v", sources, err)
	}
}

func TestCompletionStagesAndOutcomePersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("generation_failure_persists_partial", func(t *testing.T) {
		mediaURL := serveScriptCrawlerMedia(t, "new video")
		c := newRuntimeTestCrawler(t, fmt.Sprintf(`c=read();send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read();send(c,"item",discovery_key="one",source_id="source",title="New",media=dict(type="url",url=%q));stop()
`, mediaURL), ProtocolV3, nil)
		task, err := c.Prepare(ctx, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		result, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
			return task.RunStage(ctx, "generation", func(ctx context.Context) error {
				video, err := c.cfg.Catalog.GetVideo(ctx, task.Result.ImportedVideoIDs[0])
				if err != nil {
					return err
				}
				return c.cfg.Catalog.UpdatePreviewForSource(ctx, video, "", "failed")
			})
		})
		if err == nil || result.State != "partial" || result.NewVideos != 1 || result.Failed != 1 || len(result.Issues) != 1 || result.Issues[0].Stage != "generation" || result.Issues[0].VideoID == "" {
			t.Fatalf("%+v %v", result, err)
		}
	})

	for _, tc := range []struct{ name, body, reason string }{
		{"source", `c=read();send(c,"error",scope="source",code="source_unavailable",message="site unavailable",retryable=False)`, "source_error"},
		{"protocol", `read();print("invalid protocol output",flush=True)`, "protocol_error"},
		{"timeout", `read();time.sleep(30)`, "operation_timeout"},
	} {
		t.Run("acquisition_"+tc.name, func(t *testing.T) {
			c := newRuntimeTestCrawler(t, tc.body, ProtocolV3, func(cfg *CrawlerConfig) {
				if tc.name == "timeout" {
					cfg.OperationTimeout = 100 * time.Millisecond
				}
			})
			task, err := c.Prepare(ctx, 1, "")
			if err != nil {
				t.Fatal(err)
			}
			var stages []string
			result, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
				if ctx.Err() != nil {
					t.Errorf("acquisition failure canceled completion: %v", ctx.Err())
				}
				for _, stage := range []string{"generation", "upload"} {
					if err := task.RunStage(ctx, stage, func(context.Context) error {
						stages = append(stages, stage)
						return nil
					}); err != nil {
						return err
					}
				}
				return nil
			})
			if err == nil || result.State != "failed" || result.StopReason != tc.reason || result.NewVideos != 0 || strings.Join(stages, ",") != "generation,upload" {
				t.Fatalf("result=%+v stages=%v err=%v", result, stages, err)
			}
			if len(result.Issues) != 1 || result.Issues[0].Stage != "discover" {
				t.Fatalf("issues=%+v", result.Issues)
			}
		})
	}
}

func TestTaskLifecycleCancellationAndRestartRecovery(t *testing.T) {
	t.Parallel()
	// Queued cancellation persists before progress callback and cleans up workspace; restart interrupts queued tasks.
	c := newRuntimeTestCrawler(t, `raise Exception("must not execute")`, ProtocolV3, nil)
	ctx, cancel := context.WithCancel(context.Background())
	task, err := c.Prepare(ctx, 2, "parent")
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := c.cfg.Catalog.GetCrawlerTask(ctx, c.cfg.Driver.ID(), task.Result.TaskID); err != nil || stored.State != "queued" {
		t.Fatalf("%+v %v", stored, err)
	}
	c.cfg.OnProgress = func(r crawljob.Result) {
		if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), r.DriveID, r.TaskID); err != nil || stored.State != r.State {
			t.Errorf("progress preceded persistence: %+v %v", stored, err)
		}
	}
	cancel()
	r, err := c.RunTask(ctx, task, nil)
	if !errors.Is(err, context.Canceled) || r.State != "canceled" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(task.dir); !os.IsNotExist(err) {
		t.Fatalf("workspace not removed: %v", err)
	}
	task, err = c.Prepare(context.Background(), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.cfg.Catalog.InterruptCrawlerTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), r.DriveID, task.Result.TaskID); err != nil || stored.State != "interrupted" || stored.StopReason != "service_restart" {
		t.Fatalf("%+v %v", stored, err)
	}

	// Running cancellation persists terminal state and releases active-task uniqueness guard.
	c2 := newRuntimeTestCrawler(t, `c=read(); send(c,"heartbeat"); time.sleep(30)`, ProtocolV3, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	task2, err := c2.Prepare(ctx2, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	c2.cfg.OnProgress = func(r crawljob.Result) {
		if r.State == "running" {
			cancel2()
		}
	}
	r2, err := c2.RunTask(ctx2, task2, nil)
	if !errors.Is(err, context.Canceled) || r2.State != "canceled" {
		t.Fatalf("%+v %v", r2, err)
	}
	if stored, err := c2.cfg.Catalog.GetCrawlerTask(context.Background(), r2.DriveID, r2.TaskID); err != nil || stored.State != "canceled" {
		t.Fatalf("%+v %v", stored, err)
	}
	if _, err := c2.Prepare(context.Background(), 1, ""); err != nil {
		t.Fatalf("active-task guard not released: %v", err)
	}
}

func TestCrawlerCancellationFinishesDownloadedVideo(t *testing.T) {
	t.Parallel()
	thumb, err := base64.StdEncoding.DecodeString(scriptCrawlerWebPBase64)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"url", "duplicate", "invalid", "thumbnail"} {
		t.Run(mode, func(t *testing.T) {
			body := `c=read(); send(c,"page",items=[dict(discovery_key="one",locator={}),dict(discovery_key="two",locator={})],next_cursor="next")
c=read(); assert c["candidate"]["discovery_key"]=="one"
send(c,"item",discovery_key="one",source_id="one",title="Complete video",media=dict(type="url",url="http://download.test/video.mp4"),thumbnail=dict(type="url",url="http://download.test/thumb.webp"))
time.sleep(30)
`
			c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) { cfg.CommonThumbDir = t.TempDir() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "duplicate" {
				seedURL := serveScriptCrawlerMedia(t, "complete-video")
				if outcome, err := c.Import(ctx, ctx, Item{DiscoveryKey: "seed", SourceID: "seed", Title: "Existing", Media: MediaRef{Type: "url", URL: seedURL}}); err != nil || outcome != ImportAdded {
					t.Fatalf("seed import: %s %v", outcome, err)
				}
			}
			if mode == "invalid" {
				c.Importer.cfg.FFprobePath = writeScriptCrawlerFFprobeStub(t, t.TempDir(), false)
			}
			task, err := c.Prepare(ctx, 2, "")
			if err != nil {
				t.Fatal(err)
			}
			stop := func() {
				if !c.CancelTask(task.Result.TaskID) {
					t.Error("task released before import completed")
				}
				if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), task.Result.DriveID, task.Result.TaskID); err != nil || stored.State != "running" || !stored.FinishedAt.IsZero() {
					t.Errorf("task finished before import: %+v %v", stored, err)
				}
				if _, err := os.Stat(task.dir); err != nil {
					t.Errorf("workspace removed before import: %v", err)
				}
			}
			c.Importer.cfg.HTTPClient = &http.Client{Transport: importRoundTripper(func(req *http.Request) (*http.Response, error) {
				payload := "complete-video"
				var onClose func()
				if req.URL.Path == "/thumb.webp" {
					payload = string(thumb)
					if mode == "thumbnail" {
						stop()
					}
				} else if mode != "thumbnail" {
					onClose = func() {
						stop()
						<-req.Context().Done()
					}
				}
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: importResponseBody{Reader: strings.NewReader(payload), onClose: onClose}}, nil
			})}
			var stages []string
			result, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
				for _, stage := range []string{"generation", "upload"} {
					if err := task.RunStage(ctx, stage, func(ctx context.Context) error {
						stages = append(stages, stage)
						c.StopTasks()
						return ctx.Err()
					}); err != nil {
						return err
					}
				}
				return nil
			})
			if !errors.Is(err, context.Canceled) || result.State != "canceled" || result.StopReason != "user_canceled" || result.ResolveCalls != 1 || result.DiscoverCalls != 1 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			wantNew, wantDup := 1, 0
			if mode == "duplicate" {
				wantNew, wantDup = 0, 1
			} else if mode == "invalid" {
				wantNew = 0
			}
			if (wantNew == 1 && strings.Join(stages, ",") != "generation,upload") || (wantNew == 0 && len(stages) != 0) {
				t.Fatalf("completion stages=%v new=%d", stages, wantNew)
			}
			stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), result.DriveID, result.TaskID)
			if err != nil || stored.NewVideos != wantNew || stored.Duplicates != wantDup || stored.State != "canceled" || len(stored.ImportedVideoIDs) != wantNew {
				t.Fatalf("persisted=%+v err=%v", stored, err)
			}
			videoID := importVideoID(result.DriveID, "one")
			videoPath := filepath.Join(c.cfg.Driver.VideosDir(), mediaFileStem("one")+".mp4")
			if wantNew == 1 {
				if v, err := c.cfg.Catalog.GetVideo(context.Background(), videoID); err != nil || v.FingerprintStatus != "ready" || v.SampledSHA256 == "" || v.ThumbnailURL == "" || v.ThumbnailSource != catalog.ThumbnailProvided {
					t.Fatalf("incomplete video publication: %+v %v", v, err)
				}
				if data, err := os.ReadFile(videoPath); err != nil || string(data) != "complete-video" {
					t.Fatalf("downloaded video lost: %q %v", data, err)
				}
			} else {
				if _, err := os.Stat(videoPath); !os.IsNotExist(err) {
					t.Fatalf("rejected video retained: %v", err)
				}
				if _, err := c.cfg.Catalog.GetVideo(context.Background(), videoID); err == nil {
					t.Fatal("rejected video published")
				}
			}
			if known, err := c.cfg.Catalog.KnownCrawlerCandidates(context.Background(), result.DriveID, []catalog.CrawlerIdentity{{DiscoveryKey: "one"}, {DiscoveryKey: "two"}}); err != nil || known["one"] != (mode != "invalid") || known["two"] {
				t.Fatalf("source history=%v err=%v", known, err)
			}
			if mode == "invalid" {
				found := false
				for _, issue := range stored.Issues {
					found = found || issue.Code == "import_failed"
				}
				if !found {
					t.Fatal("cancellation hid validation failure")
				}
			}
			if _, err := os.Stat(task.dir); !os.IsNotExist(err) {
				t.Fatalf("workspace retained: %v", err)
			}
		})
	}
}

func TestCrawlerCancellationRemovesPartialDownload(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Length", "10000")
		_, _ = io.WriteString(w, "partial-video")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer server.Close()
	c := newRuntimeTestCrawler(t, fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="one",locator={}),dict(discovery_key="two",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="one",title="Partial",media=dict(type="url",url=%q))
time.sleep(30)
`, server.URL+"/video.mp4"), ProtocolV3, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task, err := c.Prepare(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var result *crawljob.Result
	var runErr error
	go func() {
		result, runErr = c.RunTask(ctx, task, nil)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	path := filepath.Join(c.cfg.Driver.VideosDir(), mediaFileStem("one")+".mp4")
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := os.Stat(path + ".part")
		if err == nil && info.Size() > 0 {
			break
		}
		select {
		case <-done:
			t.Fatalf("download finished early: %+v %v", result, runErr)
		case <-deadline.C:
			t.Fatal("download did not create partial file")
		case <-ticker.C:
		}
	}
	if !c.CancelTask(task.Result.TaskID) {
		t.Fatal("could not stop partial download")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("partial download did not stop promptly")
	}
	if !errors.Is(runErr, context.Canceled) || result.State != "canceled" || result.NewVideos != 0 || result.ResolveCalls != 1 {
		t.Fatalf("result=%+v err=%v", result, runErr)
	}
	for _, file := range []string{path, path + ".part", task.dir} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("incomplete file retained: %s %v", file, err)
		}
	}
	if known, err := c.cfg.Catalog.KnownCrawlerCandidates(context.Background(), result.DriveID, []catalog.CrawlerIdentity{{DiscoveryKey: "one"}}); err != nil || known["one"] {
		t.Fatalf("partial download marked known: %v %v", known, err)
	}
}

func TestCrawlerPauseDuringCompletionPreservesFailuresAndHardCancellation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pause", "upload_failure", "hard_cancel"} {
		t.Run(mode, func(t *testing.T) {
			mediaURL := serveScriptCrawlerMedia(t, "new video")
			c := newRuntimeTestCrawler(t, fmt.Sprintf(`c=read();send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read();send(c,"item",discovery_key="one",source_id="one",title="New",media=dict(type="url",url=%q));stop()
`, mediaURL), ProtocolV3, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			task, err := c.Prepare(ctx, 1, "")
			if err != nil {
				t.Fatal(err)
			}
			uploadFailure := errors.New("upload unavailable")
			r, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
				return task.RunStage(ctx, "upload", func(ctx context.Context) error {
					c.CancelTask(task.Result.TaskID)
					if mode == "hard_cancel" {
						cancel()
						if !errors.Is(ctx.Err(), context.Canceled) {
							t.Error("hard cancellation did not reach completion")
						}
						return ctx.Err()
					}
					if ctx.Err() != nil {
						t.Fatal("pause interrupted upload")
					}
					if mode == "upload_failure" {
						return uploadFailure
					}
					return nil
				})
			})
			if !errors.Is(err, context.Canceled) || r.State != "canceled" || r.NewVideos != 1 || !r.StopRequested {
				t.Fatalf("result=%+v err=%v", r, err)
			}
			if mode == "upload_failure" && (!errors.Is(err, uploadFailure) || len(r.Issues) < 2 || r.Issues[0].Stage != "upload") {
				t.Fatalf("lost completion failure: %+v %v", r, err)
			}
		})
	}
}

func TestCrawlerTerminalSaveRetriesAndRecovery(t *testing.T) {
	t.Run("retries_write_failure_before_releasing", func(t *testing.T) {
		for _, canceled := range []bool{false, true} {
			wantState := "completed"
			if canceled {
				wantState = "canceled"
			}
			t.Run(wantState, func(t *testing.T) {
				c := newRuntimeTestCrawler(t, `c=read();send(c,"page",items=[],next_cursor=None);stop()`, ProtocolV3, nil)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				task, err := c.Prepare(ctx, 1, "")
				if err != nil {
					t.Fatal(err)
				}
				db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(c.cfg.ScriptPath), "catalog.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`CREATE TABLE terminal_save_attempts (count INTEGER);
INSERT INTO terminal_save_attempts VALUES (0);
CREATE TRIGGER reject_terminal BEFORE UPDATE ON crawler_tasks
WHEN NEW.state NOT IN ('queued','running') BEGIN
 UPDATE terminal_save_attempts SET count=count+1;
 SELECT RAISE(FAIL,'temporary terminal write failure');
END;`); err != nil {
					t.Fatal(err)
				}
				var terminalProgress atomic.Bool
				c.cfg.OnProgress = func(r crawljob.Result) {
					if r.State == "queued" || r.State == "running" {
						return
					}
					if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), r.DriveID, r.TaskID); err != nil || stored.State != r.State {
						t.Errorf("terminal progress preceded persistence: %+v %v", stored, err)
					}
					if _, err := os.Stat(task.dir); err != nil {
						t.Errorf("workspace removed before terminal persistence: %v", err)
					}
					terminalProgress.Store(true)
				}
				if canceled {
					cancel()
				}
				type outcome struct {
					result *crawljob.Result
					err    error
				}
				finished := make(chan outcome, 1)
				exited := make(chan struct{})
				go func() {
					defer close(exited)
					r, err := c.RunTask(ctx, task, nil)
					finished <- outcome{r, err}
				}()
				defer func() {
					_, _ = db.Exec(`DROP TRIGGER IF EXISTS reject_terminal`)
					select {
					case <-exited:
					case <-time.After(10 * time.Second):
						t.Error("task did not finish after recovery")
					}
				}()
				deadline := time.NewTimer(5 * time.Second)
				defer deadline.Stop()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					var attempts int
					if err := db.QueryRow(`SELECT count FROM terminal_save_attempts`).Scan(&attempts); err != nil {
						t.Fatal(err)
					}
					if attempts >= 3 {
						break
					}
					select {
					case r := <-finished:
						t.Fatalf("task released before terminal commit: %+v %v", r.result, r.err)
					case <-deadline.C:
						t.Fatalf("terminal save not retried: attempts=%d", attempts)
					case <-ticker.C:
					}
				}
				if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), task.Result.DriveID, task.Result.TaskID); err != nil || (stored.State != "queued" && stored.State != "running") || terminalProgress.Load() {
					t.Fatalf("unfinished commit exposed terminal state: %+v %v", stored, err)
				}
				if _, err := c.Prepare(context.Background(), 1, ""); err == nil {
					t.Fatal("accepted another task before terminal commit")
				}
				if _, err := db.Exec(`DROP TRIGGER reject_terminal`); err != nil {
					t.Fatal(err)
				}
				var r outcome
				select {
				case r = <-finished:
				case <-time.After(5 * time.Second):
					t.Fatal("task did not recover")
				}
				if r.result.State != wantState || (canceled && !errors.Is(r.err, context.Canceled)) || (!canceled && r.err != nil) {
					t.Fatalf("retry changed outcome: %+v %v", r.result, r.err)
				}
				if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), r.result.DriveID, r.result.TaskID); err != nil || stored.State != wantState || !terminalProgress.Load() {
					t.Fatalf("terminal outcome missing: %+v %v", stored, err)
				}
				if _, err := os.Stat(task.dir); !os.IsNotExist(err) {
					t.Fatalf("committed workspace retained: %v", err)
				}
				c.cfg.OnProgress = nil
				if _, err := c.RunOnce(context.Background(), 1); err != nil {
					t.Fatalf("crawler remained blocked after recovery: %v", err)
				}
			})
		}
	})

	t.Run("exits_promptly_when_task_row_deleted", func(t *testing.T) {
		ctx := context.Background()
		c := newRuntimeTestCrawler(t, "", ProtocolV3, nil)
		task, err := c.Prepare(ctx, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := c.cfg.Catalog.DeleteDrive(ctx, task.Result.DriveID); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { task.saveTerminal(ctx); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("saveTerminal hung when task row was deleted")
		}
	})

	t.Run("recovers_after_snapshot_timeout", func(t *testing.T) {
		c := newRuntimeTestCrawler(t, `c=read();send(c,"page",items=[],next_cursor=None);stop()`, ProtocolV3, nil)
		task, err := c.Prepare(context.Background(), 1, "")
		if err != nil {
			t.Fatal(err)
		}
		barrierHeld := make(chan struct{})
		finished := make(chan error, 1)
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			_, err := c.RunTask(context.Background(), task, func(context.Context, *Task) error {
				persistence.Lock()
				close(barrierHeld)
				return nil
			})
			finished <- err
		}()
		select {
		case <-barrierHeld:
		case err := <-finished:
			t.Fatalf("task failed before terminal persistence: %v", err)
		}
		locked := true
		defer func() {
			if locked {
				persistence.Unlock()
			}
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Error("task did not finish after snapshot unlock")
			}
		}()
		select {
		case err := <-finished:
			t.Fatalf("snapshot timeout abandoned terminal persistence: %v", err)
		case <-time.After(5200 * time.Millisecond):
		}
		if _, err := os.Stat(task.dir); err != nil {
			t.Fatalf("workspace removed while snapshot blocked saving: %v", err)
		}
		persistence.Unlock()
		locked = false
		select {
		case err := <-finished:
			if err != nil {
				t.Fatalf("snapshot recovery changed crawl outcome: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("terminal persistence did not recover")
		}
		if stored, err := c.cfg.Catalog.GetCrawlerTask(context.Background(), task.Result.DriveID, task.Result.TaskID); err != nil || stored.State != "completed" {
			t.Fatalf("terminal outcome missing: %+v %v", stored, err)
		}
	})
}

func TestCrawlerTimeLimitAndDeadlines(t *testing.T) {
	ctx := context.Background()

	t.Run("stops_acquisition_and_runs_completion", func(t *testing.T) {
		for _, tc := range []struct{ name, body string }{
			{"discover", "c=read()\nwhile True:\n    send(c,\"heartbeat\")\n    time.sleep(.005)\n"},
			{"resolve", "c=read();send(c,\"page\",items=[dict(discovery_key=\"one\",locator={})],next_cursor=None)\nc=read()\nwhile True:\n    send(c,\"heartbeat\")\n    time.sleep(.005)\n"},
			{"retry_wait", "c=read();send(c,\"error\",scope=\"source\",code=\"rate_limited\",message=\"wait\",retryable=True,retry_after_seconds=60)\nread()\n"},
			{"known_pages", "i=0\nwhile True:\n    c=read()\n    send(c,\"page\",items=[dict(discovery_key=\"alias-\"+str(i),source_id=\"known\",locator={})],next_cursor=str(i+1))\n    i+=1\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newRuntimeTestCrawler(t, tc.body, ProtocolV3, func(cfg *CrawlerConfig) { cfg.RunTimeout = 250 * time.Millisecond })
				_ = c.cfg.Catalog.MarkCrawlerSourceSeen(ctx, Kind, c.cfg.Driver.ID(), "known", "imported", "old", "", 1)
				task, err := c.Prepare(ctx, 10, "")
				if err != nil {
					t.Fatal(err)
				}
				var stages []string
				r, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
					if ctx.Err() != nil {
						t.Fatalf("time limit canceled completion: %v", ctx.Err())
					}
					for _, s := range []string{"generation", "upload"} {
						if err := task.RunStage(ctx, s, func(context.Context) error { stages = append(stages, s); return nil }); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil || r.StopReason != "time_limit" || r.Failed != 0 || len(r.Issues) != 0 || strings.Join(stages, ",") != "generation,upload" {
					t.Fatalf("result=%+v stages=%v err=%v", r, stages, err)
				}
				if _, err := os.Stat(task.dir); !os.IsNotExist(err) {
					t.Fatalf("workspace retained: %v", err)
				}
			})
		}
	})

	t.Run("completed_download_and_completion_outlast_acquisition_budget", func(t *testing.T) {
		c := newRuntimeTestCrawler(t, `c=read(); send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="one",title="Complete",media=dict(type="url",url="http://download.test/video.mp4"))
time.sleep(30)
`, ProtocolV3, func(cfg *CrawlerConfig) { cfg.RunTimeout = 400 * time.Millisecond })
		c.Importer.cfg.HTTPClient = &http.Client{Transport: importRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: importResponseBody{
				Reader: strings.NewReader("complete-video"), onClose: func() { <-req.Context().Done() },
			}}, nil
		})}
		task, err := c.Prepare(ctx, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
			return task.RunStage(ctx, "upload", func(ctx context.Context) error {
				if _, hasDeadline := ctx.Deadline(); hasDeadline || ctx.Err() != nil {
					t.Fatal("completion inherited expired acquisition budget")
				}
				timer := time.NewTimer(500 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-timer.C:
					return nil
				}
			})
		})
		if err != nil || r.NewVideos != 1 || r.StopReason != "time_limit" || r.Failed != 0 {
			t.Fatalf("result=%+v err=%v", r, err)
		}
	})

	t.Run("partial_download_cleanup_time_limit_vs_download_timeout", func(t *testing.T) {
		for _, mode := range []string{"time_limit", "download_timeout"} {
			t.Run(mode, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					w.Header().Set("Content-Length", "10000")
					_, _ = io.WriteString(w, "partial-video")
					w.(http.Flusher).Flush()
					<-req.Context().Done()
				}))
				defer server.Close()
				c := newRuntimeTestCrawler(t, fmt.Sprintf(`c=read();send(c,"page",items=[dict(discovery_key="one",source_id="one",locator={})],next_cursor=None)
c=read();send(c,"item",discovery_key="one",source_id="one",title="Partial",media=dict(type="url",url=%q))
stop()
`, server.URL+"/video.mp4"), ProtocolV3, func(cfg *CrawlerConfig) {
					if mode == "time_limit" {
						cfg.RunTimeout = 300 * time.Millisecond
					} else {
						cfg.DownloadTimeout = 150 * time.Millisecond
					}
				})
				task, err := c.Prepare(ctx, 1, "")
				if err != nil {
					t.Fatal(err)
				}
				r, err := c.RunTask(ctx, task, nil)
				if mode == "time_limit" {
					if err != nil || r.StopReason != "time_limit" || r.Failed != 0 {
						t.Fatalf("time_limit=%+v err=%v", r, err)
					}
				} else if err == nil || r.Failed != 1 || len(r.Issues) != 1 || r.Issues[0].Code != "operation_timeout" || r.Issues[0].Stage != "import" {
					t.Fatalf("download_timeout=%+v err=%v", r, err)
				}
				path := filepath.Join(c.cfg.Driver.VideosDir(), mediaFileStem("one")+".mp4")
				for _, f := range []string{path, path + ".part", task.dir} {
					if _, err := os.Stat(f); !os.IsNotExist(err) {
						t.Fatalf("incomplete file retained: %s", f)
					}
				}
			})
		}
	})

	t.Run("precedence_and_heartbeat", func(t *testing.T) {
		// Heartbeat cannot extend operation deadline.
		c1 := newRuntimeTestCrawler(t, "c=read()\nwhile True:\n    send(c,\"heartbeat\")\n    time.sleep(.005)\n", ProtocolV3, func(cfg *CrawlerConfig) { cfg.OperationTimeout = 80 * time.Millisecond })
		if r, err := c1.RunOnce(ctx, 1); !errors.Is(err, context.DeadlineExceeded) || r.StopReason != "operation_timeout" {
			t.Fatalf("heartbeat: %+v %v", r, err)
		}

		// Time limit does not hide completion failure.
		c2 := newRuntimeTestCrawler(t, `read();time.sleep(30)`, ProtocolV3, func(cfg *CrawlerConfig) { cfg.RunTimeout = 150 * time.Millisecond })
		task, err := c2.Prepare(ctx, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		uploadErr := errors.New("upload unavailable")
		if r, err := c2.RunTask(ctx, task, func(ctx context.Context, task *Task) error {
			return task.RunStage(ctx, "upload", func(context.Context) error { return uploadErr })
		}); !errors.Is(err, uploadErr) || r.State != "failed" || r.StopReason != "backend_error" {
			t.Fatalf("completion failure hidden: %+v %v", r, err)
		}

		// Parent context deadline is not mislabeled as time_limit.
		c3 := newRuntimeTestCrawler(t, `read();time.sleep(30)`, ProtocolV3, nil)
		pCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		if r, err := c3.RunOnce(pCtx, 1); !errors.Is(err, context.DeadlineExceeded) || r.StopReason != "timeout" || r.Failed != 1 {
			t.Fatalf("parent deadline: %+v %v", r, err)
		}

		// Earlier operation_timeout is not masked by RunTimeout during SIGTERM grace.
		c4 := newRuntimeTestCrawler(t, "import signal\nsignal.signal(signal.SIGTERM,signal.SIG_IGN)\nread();time.sleep(30)\n", ProtocolV3, func(cfg *CrawlerConfig) {
			cfg.OperationTimeout = 120 * time.Millisecond
			cfg.RunTimeout = 200 * time.Millisecond
			cfg.StopGrace = 250 * time.Millisecond
		})
		if r, err := c4.RunOnce(ctx, 1); !errors.Is(err, errOperationTimeout) || r.StopReason != "operation_timeout" || r.Failed != 1 {
			t.Fatalf("operation timeout masked: %+v %v", r, err)
		}
	})

	t.Run("continues_beyond_100_known_pages", func(t *testing.T) {
		newURL := serveScriptCrawlerMedia(t, "different-new-video")
		body := fmt.Sprintf(`for i in range(125):
    c=read()
    key="candidate-"+str(i)
    send(c,"page",items=[dict(discovery_key=key,source_id=key,locator={})],next_cursor=str(i+1))
c=read()
send(c,"page",items=[dict(discovery_key="new",source_id="new",locator={})],next_cursor="more")
c=read()
send(c,"item",discovery_key="new",source_id="new",title="New video",media=dict(type="url",url=%q))
stop()
`, newURL)
		c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) { cfg.PageSize = 1; cfg.RunTimeout = 10 * time.Second })
		for i := 0; i < 125; i++ {
			_ = c.cfg.Catalog.MarkCrawlerSourceSeen(ctx, Kind, c.cfg.Driver.ID(), fmt.Sprintf("candidate-%d", i), "imported", "old", "", 1)
		}
		if r, err := c.RunOnce(ctx, 1); err != nil || r.StopReason != "target_reached" || r.NewVideos != 1 || r.Known != 125 || r.Pages != 126 {
			t.Fatalf("count limit stopped crawl: %+v %v", r, err)
		}
	})
}
