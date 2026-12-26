package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/localupload"
	"github.com/nianzhibai/91/backend/internal/nightly"
	"github.com/nianzhibai/91/backend/internal/preview"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/scanjob"
)

type budgetTestDrive struct {
	drives.Drive
	id, kind string
	started  chan string
}

func (d *budgetTestDrive) ID() string { return d.id }
func (d *budgetTestDrive) Kind() string {
	if d.kind == "" {
		return "test"
	}
	return d.kind
}
func (d *budgetTestDrive) StreamURL(ctx context.Context, _ string) (*drives.StreamLink, error) {
	d.started <- d.id
	<-ctx.Done()
	return nil, ctx.Err()
}

func seedSettledVideos(t *testing.T, cat *catalog.Catalog, driveID string, count int) {
	t.Helper()
	for i := range count {
		id := fmt.Sprintf("%s-%d", driveID, i)
		if err := cat.UpsertVideo(context.Background(), &catalog.Video{
			ID: id, DriveID: driveID, FileID: id, Title: id, Size: 10,
			SampledSHA256: dedupe.SampledFingerprintPrefix + id, FingerprintStatus: "ready",
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func expectBudgetStarts(t *testing.T, started <-chan string, count int, distinct bool, reason string) map[string]bool {
	t.Helper()
	working := map[string]bool{}
	for i := range count {
		select {
		case id := <-started:
			if distinct && working[id] {
				t.Fatalf("%s: drive %s took a second slot", reason, id)
			}
			working[id] = true
		case <-time.After(time.Second):
			t.Fatalf("%s: only %d of %d started", reason, i, count)
		}
	}
	select {
	case id := <-started:
		t.Fatalf("%s: extra start %s", reason, id)
	case <-time.After(40 * time.Millisecond):
	}
	return working
}

func TestLiveGenerationBudgetAndDriveParallelism(t *testing.T) {
	t.Parallel()
	t.Run("shared cloud budget updates live without replacing limiter", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		a := &App{cat: cat}
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan string, 20)
		limiter := a.generationLimiter()
		for _, id := range []string{"drive-a", "drive-b", "drive-c"} {
			seedSettledVideos(t, cat, id, 2)
			drv := &budgetTestDrive{id: id, started: started}
			a.registerDriveGeneration(ctx, id, a.newDriveGenerationRunner(drv, &serverFakeTeaserGenerator{}, &serverFakeTeaserGenerator{}, false))
		}
		first := expectBudgetStarts(t, started, 1, true, "default budget")
		settings := config.DefaultLiveSettings()
		settings.GenerationConcurrency = 2
		if err := a.applyLiveConfig(ctx, settings); err != nil {
			t.Fatal(err)
		}
		second := expectBudgetStarts(t, started, 1, true, "live increase")
		for id := range second {
			if first[id] {
				t.Fatalf("drive %s started twice", id)
			}
		}
		if a.generationLimiter() != limiter {
			t.Fatal("live update replaced shared budget")
		}
		cancel()
		for _, r := range a.generationRunners() {
			waitCtx, stop := context.WithTimeout(context.Background(), time.Second)
			if err := r.WaitIdle(waitCtx); err != nil {
				t.Fatal(err)
			}
			stop()
		}
		assertBudgetAvailable(t, limiter, 2)
	})

	t.Run("per-drive parallelism override applies live", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		a := &App{cat: cat}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		settings := config.DefaultLiveSettings()
		settings.GenerationConcurrency = 3
		if err := a.applyLiveConfig(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "cloud", Kind: "webdav", Name: "cloud", RootID: "/"}); err != nil {
			t.Fatal(err)
		}
		seedSettledVideos(t, cat, "cloud", 4)
		started := make(chan string, 20)
		drv := &budgetTestDrive{id: "cloud", kind: "webdav", started: started}
		a.registerDriveGeneration(ctx, "cloud", a.newDriveGenerationRunner(drv, &serverFakeTeaserGenerator{}, &serverFakeTeaserGenerator{}, false))
		expectBudgetStarts(t, started, 1, false, "cloud default")

		if err := cat.SetDriveGenerationParallelism(ctx, "cloud", 2); err != nil {
			t.Fatal(err)
		}
		if err := a.applyDriveGenerationParallelism(ctx, "cloud"); err != nil {
			t.Fatal(err)
		}
		expectBudgetStarts(t, started, 1, false, "override of two")
	})
}

func teaserCount(gen *serverFakeTeaserGenerator) int {
	count := 0
	for _, event := range gen.Events() {
		if strings.HasPrefix(event, "preview") {
			count++
		}
	}
	return count
}

func TestPreviewEnabledHotReloadAndReconciliation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	cfgPath := filepath.Join(root, "config.yaml")
	writeTestFile(t, cfgPath, "preview: {enabled: false}\n")
	manager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cat: cat, configManager: manager, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: root}}}
	if err := manager.SetApply(func(s config.LiveSettings) error { return app.applyLiveConfig(ctx, s) }); err != nil {
		t.Fatal(err)
	}
	if app.previewEnabled() {
		t.Fatal("startup ignored disabled global switch")
	}

	now := time.Now()
	gens := map[string]*serverFakeTeaserGenerator{}
	for _, driveID := range []string{"storage", "crawler", localupload.DriveID} {
		if driveID != localupload.DriveID {
			seedGenerationDrive(t, cat, driveID)
		}
		vid := driveID + "-video"
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: vid, DriveID: driveID, FileID: "source", Title: "Pending", DurationSeconds: 30,
			ThumbnailURL: "/p/thumb/" + driveID, PreviewStatus: "pending", CreatedAt: now, UpdatedAt: now, PublishedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		markMediaDone(t, cat, vid)
		if driveID == "crawler" {
			// Also cover a deferred teaser skipped while previews were off.
			if err := cat.DeferGeneration(ctx, vid, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		gen := &serverFakeTeaserGenerator{}
		gens[driveID] = gen
		startTestGeneration(t, ctx, app, &serverFakeKindDrive{id: driveID, kind: "fake"}, gen, gen)
		app.wakeDriveGeneration(driveID)
		app.regenPreview(ctx, vid)
		if driveID != localupload.DriveID {
			if res, err := app.requestDriveGeneration(ctx, driveID); err != nil || res.State != "ready" {
				t.Fatalf("disabled %s request = %+v err=%v", driveID, res, err)
			}
		}
		waitGenerationIdle(t, app, driveID)
		if teaserCount(gen) != 0 {
			t.Fatalf("disabled %s generated a teaser", driveID)
		}
	}

	// Ready video pointing at a missing file is untouched by reconciliation while previews are off.
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "missing-preview", DriveID: "storage", FileID: "missing", Title: "Missing", DurationSeconds: 30,
		ThumbnailURL: "/p/thumb/missing-preview", PreviewLocal: filepath.Join(root, "missing-preview.mp4"), PreviewStatus: "ready",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	markMediaDone(t, cat, "missing-preview")
	if _, err := app.reconcileLocalGeneratedAssets(ctx); err != nil {
		t.Fatal(err)
	}
	waitGenerationIdle(t, app, "storage")
	if got, _ := cat.GetVideo(ctx, "missing-preview"); got.PreviewStatus != "ready" || teaserCount(gens["storage"]) != 0 {
		t.Fatalf("disabled maintenance touched preview: %+v", got)
	}

	// Hot-enabling backfills pending, deferred, and missing-file previews across every source.
	if res, err := manager.ReplaceYAML([]byte("preview: {enabled: true}\n"), ""); err != nil || res.RestartRequired || !app.previewEnabled() {
		t.Fatalf("hot enable = %+v err=%v", res, err)
	}
	for driveID, gen := range gens {
		want := 1
		if driveID == "storage" {
			want = 2
		}
		waitUntil(t, 3*time.Second, driveID+" backfill", func() bool { return teaserCount(gen) >= want })
		waitGenerationIdle(t, app, driveID)
		if got, err := cat.GetVideo(ctx, driveID+"-video"); err != nil || got.PreviewStatus != "ready" {
			t.Fatalf("source %s not backfilled: %+v err=%v", driveID, got, err)
		}
	}
	if got, err := cat.GetVideo(ctx, "missing-preview"); err != nil || got.PreviewStatus != "ready" || got.PreviewLocal != "missing-preview.mp4" {
		t.Fatalf("missing preview not repaired: %+v err=%v", got, err)
	}
}

type dependentCoverGenerator struct {
	serverFakeTeaserGenerator
	started, release chan struct{}
}

func (g *dependentCoverGenerator) GenerateThumbnail(ctx context.Context, _ *drives.StreamLink, id string, _ float64) (string, error) {
	close(g.started)
	select {
	case <-g.release:
		return "/tmp/" + id + ".jpg", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func newGenerationRequestApp(t *testing.T) (*App, func()) {
	t.Helper()
	cat, _ := openTestCatalog(t)
	seedGenerationDrive(t, cat, "drive-id")
	app := &App{cat: cat}
	releaseSlot, err := app.generationLimiter().Acquire(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	open := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(open); releaseSlot() }) }
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gen := &serverFakeTeaserGenerator{}
	startTestGeneration(t, ctx, app, gatedStreamDrive{Drive: &serverFakeDrive{}, open: open}, gen, gen)
	return app, release
}

func seedGenerationRequestVideo(t *testing.T, app *App, driveID, id, state string) *catalog.Video {
	t.Helper()
	now := time.Now()
	v := &catalog.Video{
		ID: id, DriveID: driveID, FileID: id, FileName: id + ".mp4", Title: id, Size: 123,
		PreviewStatus: state, FingerprintStatus: state, DurationSeconds: 30, CreatedAt: now, PublishedAt: now,
	}
	if state == "ready" {
		v.PreviewLocal = id + ".mp4"
		v.ThumbnailURL = "/p/thumb/" + id
		v.SampledSHA256 = "s2:" + strings.Repeat("a", 64)
	}
	if err := app.cat.UpsertVideo(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	markMediaDone(t, app.cat, id)
	if state == "failed" {
		if err := app.cat.UpdateVideoMeta(context.Background(), id, catalog.VideoMetaPatch{ThumbnailStatus: "failed"}); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := app.cat.GetVideo(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestGenerationWaitIncludesCoverAfterMediaJob(t *testing.T) {
	t.Parallel()
	for _, allDrives := range []bool{false, true} {
		t.Run(map[bool]string{false: "single", true: "all"}[allDrives], func(t *testing.T) {
			app, release := newGenerationRequestApp(t)
			video := seedGenerationRequestVideo(t, app, "drive-id", "dependent-cover", "pending")
			coverGen := &dependentCoverGenerator{started: make(chan struct{}), release: make(chan struct{})}
			runCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			startTestGeneration(t, runCtx, app, &serverFakeDrive{}, &serverFakeTeaserGenerator{}, coverGen)
			release()
			waited := make(chan error, 1)
			go func() {
				if allDrives {
					waited <- app.waitAllGenerationIdle(runCtx)
				} else {
					waited <- app.waitDriveGenerationIdle(runCtx, video.DriveID)
				}
			}()
			select {
			case <-coverGen.started:
			case <-runCtx.Done():
				t.Fatal("drive did not reach cover step")
			}
			select {
			case err := <-waited:
				t.Fatalf("wait returned before cover finished: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			close(coverGen.release)
			select {
			case err := <-waited:
				if err != nil {
					t.Fatal(err)
				}
			case <-runCtx.Done():
				t.Fatal("wait did not finish")
			}
		})
	}
}

func failedGenerationScanApp(t *testing.T, enabled bool) (*App, *serverTreeScanDrive) {
	t.Helper()
	app, drv := scanResultTestApp(t)
	ctx := context.Background()
	app.applyPreviewEnabled(ctx, enabled)
	now := time.Now()
	for _, id := range []string{"failed", "removed"} {
		if err := app.cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: drv.ID(), FileID: id, FileName: id + ".mp4", Title: id,
			ParentID: "root", AncestorDirIDs: []string{"root"}, Size: 123,
			PreviewStatus: "failed", FingerprintStatus: "failed", FingerprintError: "previous failure",
			CreatedAt: now, PublishedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := app.cat.UpdateVideoMeta(ctx, id, catalog.VideoMetaPatch{ThumbnailStatus: "failed"}); err != nil {
			t.Fatal(err)
		}
	}
	drv.entries["root"] = []drives.Entry{{ID: "failed", Name: "failed.mp4", Size: 123}}
	return app, drv
}

func TestScanRetriesFailedGenerationAfterCleanup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		enabled, fail, canc bool
		wantState           scanjob.State
		wantRetry           bool
	}{
		{"enabled", true, false, false, scanjob.Succeeded, true},
		{"preview disabled", false, false, false, scanjob.Succeeded, true},
		{"discovery failed", true, true, false, scanjob.Failed, false},
		{"canceled", true, false, true, scanjob.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, drv := failedGenerationScanApp(t, tc.enabled)
			release, err := app.generationLimiter().Acquire(context.Background(), "test")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			runCtx, stop := context.WithCancel(context.Background())
			defer stop()
			gen := &serverFakeTeaserGenerator{}
			runner := startPausedTestGeneration(t, runCtx, app, gatedStreamDrive{Drive: drv}, gen, gen)
			if tc.fail {
				drv.listErrors = map[string]error{"root": errors.New("unavailable")}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canc {
				cancel()
			}
			if res := app.runScan(ctx, drv.ID()); res.State != tc.wantState {
				t.Fatalf("scan = %+v", res)
			}
			if woken := !runner.Status().Paused; woken != tc.wantRetry {
				t.Fatalf("woken=%v want %v", woken, tc.wantRetry)
			}
			video, _ := app.cat.GetVideo(context.Background(), "failed")
			want := map[bool]string{false: "failed", true: "pending"}[tc.wantRetry]
			if video.PreviewStatus != want || video.FingerprintStatus != want {
				t.Fatalf("states = %s/%s want %s", video.PreviewStatus, video.FingerprintStatus, want)
			}
			if !tc.fail && !tc.canc {
				if _, err := app.cat.GetVideo(context.Background(), "removed"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("stale source not cleaned before retry: %v", err)
				}
			}
		})
	}
}

type failingRetryTeaserGenerator struct{ serverFakeTeaserGenerator }

func (g *failingRetryTeaserGenerator) Generate(context.Context, *drives.StreamLink, float64, preview.MediaRequest) (preview.Media, error) {
	g.record("attempt")
	return preview.Media{}, errors.New("invalid media")
}
func (g *failingRetryTeaserGenerator) attempts() int {
	n := 0
	for _, ev := range g.Events() {
		if ev == "attempt" {
			n++
		}
	}
	return n
}

func TestFailedGenerationRetryDisciplineAndNightlyWait(t *testing.T) {
	t.Parallel()
	t.Run("terminal failure waits for next scan before retrying", func(t *testing.T) {
		app, drv := failedGenerationScanApp(t, true)
		gen := &failingRetryTeaserGenerator{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		startPausedTestGeneration(t, ctx, app, drv, gen, gen)
		for round := 1; round <= 2; round++ {
			if res := app.runScan(ctx, drv.ID()); res.State != scanjob.Succeeded {
				t.Fatalf("scan = %+v", res)
			}
			waitGenerationIdle(t, app, drv.ID())
			if v, err := app.cat.GetVideo(ctx, "failed"); err != nil || v.PreviewStatus != "failed" {
				t.Fatalf("failed video = %+v err=%v", v, err)
			}
			app.wakeDriveGeneration(drv.ID())
			waitGenerationIdle(t, app, drv.ID())
			if gen.attempts() != round {
				t.Fatalf("round %d attempts=%d", round, gen.attempts())
			}
		}
	})

	for _, scheduled := range []bool{false, true} {
		t.Run(map[bool]string{false: "nightly manual", true: "nightly scheduled"}[scheduled], func(t *testing.T) {
			app, drv := failedGenerationScanApp(t, true)
			gen := &failingRetryTeaserGenerator{}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			runner := startPausedTestGeneration(t, ctx, app, drv, gen, gen)
			n := nightly.New(nightly.Config{
				Settings: app.cat, StartTime: "05:00", Timezone: "Etc/UTC",
				Now:                func() time.Time { return time.Date(2026, 9, 6, 6, 0, 0, 0, time.UTC) },
				ListScanTargets:    app.listScanTargetIDs,
				RunScan:            app.runScan,
				WaitGenerationIdle: app.waitAllGenerationIdle,
				RunDedupeAssetCleanup: func(context.Context) error {
					if gen.attempts() != 1 || runner.Busy() {
						return errors.New("dedupe started before retried generation finished")
					}
					return nil
				},
			})
			if scheduled {
				if err := n.UpdateStartTime("06:00"); err != nil {
					t.Fatal(err)
				}
			} else if !n.TriggerScanAll() {
				t.Fatal("manual trigger rejected")
			}
			done := make(chan struct{})
			go func() { defer close(done); n.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			waitUntil(t, 4*time.Second, "nightly finish", func() bool { return !n.Status().LastFinishedAt.IsZero() })
			if st := n.Status(); st.Outcome != scanjob.Succeeded || len(st.ScanResults) != 1 || gen.attempts() != 1 {
				t.Fatalf("nightly = %+v attempts=%d", st, gen.attempts())
			}
		})
	}
}

func TestRequestDriveGenerationStatesGuardsAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ready and duration-only background probe", func(t *testing.T) {
		app, release := newGenerationRequestApp(t)
		v := seedGenerationRequestVideo(t, app, "drive-id", "ready", "ready")
		if res, err := app.requestDriveGeneration(ctx, "drive-id"); err != nil || res.State != "ready" {
			t.Fatalf("ready result = %+v err=%v", res, err)
		}
		if counts, _ := app.cat.CountDueGeneration(ctx, "drive-id", true, time.Now()); counts.Any() {
			t.Fatalf("completed resources became due: %+v", counts)
		}
		if err := app.cat.UpdateVideoMeta(ctx, v.ID, catalog.VideoMetaPatch{DurationSecondsSet: true}); err != nil {
			t.Fatal(err)
		}
		app.generationRunner("drive-id").Stop()
		if res, err := app.requestDriveGeneration(ctx, "drive-id"); err != nil || res.State != "ready" {
			t.Fatalf("duration-only result = %+v err=%v", res, err)
		}
		release()
		waitGenerationIdle(t, app, "drive-id")
		if got, err := app.cat.GetVideo(ctx, v.ID); err != nil || got.DurationSeconds <= 0 {
			t.Fatalf("duration probe did not run: %+v err=%v", got, err)
		}
	})

	t.Run("retries only target drive failures survives cancel and resumes stopped runner", func(t *testing.T) {
		app, release := newGenerationRequestApp(t)
		seedGenerationDrive(t, app.cat, "other-drive")
		seedGenerationRequestVideo(t, app, "drive-id", "ready", "ready")
		seedGenerationRequestVideo(t, app, "drive-id", "failed", "failed")
		seedGenerationRequestVideo(t, app, "other-drive", "other-failed", "failed")
		app.generationRunner("drive-id").Stop()
		app.scanQueued = map[string]bool{"drive-id": true}

		reqCtx, cancelReq := context.WithCancel(ctx)
		res, err := app.requestDriveGeneration(reqCtx, "drive-id")
		cancelReq()
		if err != nil || res.State != "started" {
			t.Fatalf("request = %+v err=%v", res, err)
		}
		release()
		waitGenerationIdle(t, app, "drive-id")
		if got, _ := app.cat.GetVideo(ctx, "failed"); got.ThumbnailURL == "" || got.PreviewStatus != "ready" {
			t.Fatalf("retried video = %+v", got)
		}
		if other, _ := app.cat.GetVideo(ctx, "other-failed"); other.PreviewStatus != "failed" {
			t.Fatalf("other drive modified: %+v", other)
		}
	})

	t.Run("preview disabled switch", func(t *testing.T) {
		app, _ := newGenerationRequestApp(t)
		app.previewGate.Set(false)
		pendingTeaser := seedGenerationRequestVideo(t, app, "drive-id", "pending-teaser", "ready")
		_ = app.cat.UpdatePreviewForSource(ctx, pendingTeaser, "", "pending")
		if res, err := app.requestDriveGeneration(ctx, "drive-id"); err != nil || res.State != "ready" {
			t.Fatalf("pending teaser while disabled = %+v err=%v", res, err)
		}
		app2, _ := newGenerationRequestApp(t)
		app2.previewGate.Set(false)
		failedMedia := seedGenerationRequestVideo(t, app2, "drive-id", "failed-media", "ready")
		_ = app2.cat.MarkMediaFailedForSource(ctx, failedMedia)
		if res, err := app2.requestDriveGeneration(ctx, "drive-id"); err != nil || res.State != "started" {
			t.Fatalf("failed media while disabled = %+v err=%v", res, err)
		}
	})

	t.Run("rejects missing detached blocked and ineligible failures", func(t *testing.T) {
		app, _ := newGenerationRequestApp(t)
		if _, err := app.requestDriveGeneration(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("missing drive err = %v", err)
		}
		seedGenerationDrive(t, app.cat, "detached")
		if _, err := app.requestDriveGeneration(ctx, "detached"); err == nil {
			t.Fatal("detached drive succeeded")
		}
		now := time.Now()
		_ = app.cat.UpsertVideo(ctx, &catalog.Video{
			ID: "zero-size", DriveID: "drive-id", FileID: "z", FileName: "z.mp4", Title: "z", Size: 0,
			DurationSeconds: 30, ThumbnailURL: "/p/thumb/z", PreviewStatus: "ready", PreviewLocal: "z.mp4",
			FingerprintStatus: "failed", CreatedAt: now, PublishedAt: now,
		})
		markMediaDone(t, app.cat, "zero-size")
		if res, err := app.requestDriveGeneration(ctx, "drive-id"); err == nil || res.State == "ready" {
			t.Fatalf("ineligible failure accepted as ready: %+v err=%v", res, err)
		}

		seedGenerationRequestVideo(t, app, "drive-id", "failed", "failed")
		gate := app.driveOperationGate("drive-id")
		gate.mu.Lock()
		gate.beginBlockedLocked()
		gate.pending = true
		gate.mu.Unlock()
		if res, err := app.requestDriveGeneration(ctx, "drive-id"); err != nil || res.State != "busy" {
			t.Fatalf("blocked result = %+v err=%v", res, err)
		}
		if v, _ := app.cat.GetVideo(ctx, "failed"); v.FingerprintStatus != "failed" {
			t.Fatal("blocked request reset failed work")
		}
	})

	t.Run("concurrent requests deduplicate due work", func(t *testing.T) {
		app, _ := newGenerationRequestApp(t)
		seedGenerationRequestVideo(t, app, "drive-id", "pending", "pending")
		var wg sync.WaitGroup
		errs := make(chan error, 20)
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := app.requestDriveGeneration(ctx, "drive-id")
				if err == nil && res.State != "started" {
					err = errors.New(res.State)
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if counts, _ := app.cat.CountDueGeneration(ctx, "drive-id", true, time.Now()); counts.Media != 1 {
			t.Fatalf("due media = %d want 1", counts.Media)
		}
	})
}

func TestAppGenerationWiringEndToEnd(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cat, _ := openTestCatalog(t)
	seedGenerationDrive(t, cat, "drive-id")
	dataPath := filepath.Join(t.TempDir(), "scan.mp4")
	data := []byte("scan video content for fingerprint")
	if err := os.WriteFile(dataPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	drv := &serverScanFingerprintFakeDrive{
		serverFingerprintFakeDrive: serverFingerprintFakeDrive{path: dataPath},
		entries:                    []drives.Entry{{ID: "file-id", Name: "scan.mp4", Size: int64(len(data)), ParentID: "root"}},
	}
	reg := proxy.NewRegistry()
	reg.Set("drive-id", drv)
	app := &App{cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}}, cat: cat, registry: reg}

	const videoID = "fake-drive-id-file-id"
	var fpAtMedia string
	gen := &serverObservingMediaGenerator{onGenerate: func() {
		if got, err := cat.GetVideo(ctx, videoID); err == nil {
			fpAtMedia = got.FingerprintStatus
		}
	}}
	startPausedTestGeneration(t, ctx, app, drv, gen, gen)
	app.runScan(ctx, "drive-id")
	waitGenerationIdle(t, app, "drive-id")

	if got, err := cat.GetVideo(ctx, videoID); err != nil || got.FingerprintStatus != "ready" || got.PreviewStatus != "ready" || got.ThumbnailURL == "" || fpAtMedia != "ready" {
		t.Fatalf("scan->gen = %+v fpAtMedia=%q err=%v", got, fpAtMedia, err)
	}

	// Local upload wake generates teaser + thumbnail.
	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "local-upload-video", DriveID: "local-upload", FileID: "u.mp4", Title: "Uploaded", PreviewStatus: "pending",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	uGen := &serverFakeTeaserGenerator{}
	startPausedTestGeneration(t, ctx, app, &serverLocalUploadFakeDrive{}, uGen, uGen)
	app.wakeDriveGeneration("local-upload")
	waitGenerationIdle(t, app, "local-upload")
	if got, err := cat.GetVideo(ctx, "local-upload-video"); err != nil || got.PreviewStatus != "ready" || got.ThumbnailURL != "/p/thumb/local-upload-video" {
		t.Fatalf("local upload = %+v err=%v", got, err)
	}
}

func TestStopDriveTasksAndRetiredGenerationRunnerDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("stop cancels queued tasks pauses generation and survives deferred scan config", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		seedGenerationDrive(t, cat, "drive-id")
		now := time.Now()
		_ = cat.UpsertVideo(ctx, &catalog.Video{
			ID: "busy", DriveID: "drive-id", FileID: "busy", Title: "Busy", ThumbnailURL: "/p/thumb/busy",
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		})
		markMediaDone(t, cat, "busy")
		drv := &serverFakeDrive{}
		reg := proxy.NewRegistry()
		reg.Set("drive-id", drv)
		app := &App{
			cfg: &config.Config{}, cat: cat, registry: reg,
			scanQueued:   map[string]bool{"drive-id": true},
			scanProgress: map[string]driveScanProgress{"drive-id": {Scanned: 8, Added: 2}},
		}
		gen := &serverBlockingProbeGenerator{started: make(chan string, 8), release: make(chan struct{})}
		runner := startTestGeneration(t, ctx, app, drv, nil, gen)
		select {
		case <-gen.started:
		case <-time.After(2 * time.Second):
			t.Fatal("generation did not start")
		}
		taskCtx, taskDone, admitted := app.registerDriveTaskContext(ctx, "drive-id", 0)
		if !admitted {
			t.Fatal("task rejected")
		}
		lease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = lease.Authorize(api.DriveConfigUpdateScan)
		applied := make(chan struct{}, 1)
		if deferred, err := lease.Commit(api.DriveConfigUpdateScan, func() error { applied <- struct{}{}; return nil }); err != nil || !deferred {
			t.Fatalf("scan commit = %v/%v", deferred, err)
		}
		lease.Release()

		if !app.stopDriveTasks(ctx, "drive-id") || taskCtx.Err() == nil {
			t.Fatal("stopDriveTasks did not cancel task")
		}
		if app.scanQueued["drive-id"] || len(app.scanProgress) != 0 {
			t.Fatal("scan markers not cleared")
		}
		taskDone()
		waitGenerationIdle(t, app, "drive-id")
		select {
		case <-applied:
		case <-time.After(2 * time.Second):
			t.Fatal("deferred scan update did not apply")
		}
		if app.generationRunner("drive-id") != runner || !runner.Status().Paused || runner.Status().Counts.Durations != 1 || app.driveHasActiveWork("drive-id") {
			t.Fatalf("paused runner state = %+v", runner.Status())
		}
	})

	t.Run("runtime config update waits for active provider call and retires old runner", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		seedGenerationDrive(t, cat, "drive-id")
		now := time.Now()
		for _, id := range []string{"first", "second"} {
			_ = cat.UpsertVideo(ctx, &catalog.Video{ID: id, DriveID: "drive-id", FileID: id, Title: id, ThumbnailURL: "/p/thumb/" + id, PublishedAt: now, CreatedAt: now, UpdatedAt: now})
			markMediaDone(t, cat, id)
		}
		app := &App{cat: cat}
		gen := &serverBlockingProbeGenerator{started: make(chan string, 8), release: make(chan struct{})}
		runner := startTestGeneration(t, ctx, app, &serverFakeDrive{}, nil, gen)
		select {
		case <-gen.started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not start")
		}
		lease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = lease.Authorize(api.DriveConfigUpdateRuntime)
		applied := make(chan struct{}, 1)
		if deferred, err := lease.Commit(api.DriveConfigUpdateRuntime, func() error { applied <- struct{}{}; return nil }); err != nil || !deferred {
			t.Fatalf("commit = %v/%v", deferred, err)
		}
		lease.Release()
		close(gen.release)
		select {
		case <-applied:
		case <-time.After(3 * time.Second):
			t.Fatalf("runtime switch timed out (status %+v)", runner.Status())
		}
		_ = cat.DeferGeneration(ctx, "first", time.Time{})
		calls := len(gen.started)
		runner.Wake()
		time.Sleep(50 * time.Millisecond)
		if len(gen.started) != calls || app.driveHasActiveWork("drive-id") {
			t.Fatal("retired runner remained active")
		}
	})
}
