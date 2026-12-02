package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

// newGenerationRequestApp runs the drive's generation with fake generators
// while the test holds the only slot and the source reads, so requests leave
// their work due. The returned release lets the runner take it.
func newGenerationRequestApp(t *testing.T) (*App, func()) {
	t.Helper()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cat.Close() })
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

func seedGenerationRequestVideo(t *testing.T, app *App, id, state string) *catalog.Video {
	t.Helper()
	now := time.Now()
	v := &catalog.Video{ID: id, DriveID: "drive-id", FileID: id, FileName: id + ".mp4", Title: id, Size: 123,
		PreviewStatus: state, FingerprintStatus: state, DurationSeconds: 30, CreatedAt: now, PublishedAt: now}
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

func dueCounts(t *testing.T, app *App) catalog.GenerationCounts {
	t.Helper()
	counts, err := app.cat.CountDueGeneration(context.Background(), "drive-id", app.previewEnabled(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

func TestDriveGenerationRequestReportsReadyWithoutReopeningCompletedResources(t *testing.T) {
	app, _ := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "ready", "ready")
	result, err := app.requestDriveGeneration(context.Background(), "drive-id")
	if err != nil || result.State != "ready" || result.Message != "资源已全部就绪" {
		t.Fatalf("result = %+v, err=%v", result, err)
	}
	if counts := dueCounts(t, app); counts.Any() {
		t.Fatalf("completed resources became due: %+v", counts)
	}
}

func TestDriveGenerationRequestReportsReadyAndWakesBackgroundProbeWhenOnlyDurationIsMissing(t *testing.T) {
	ctx := context.Background()
	app, release := newGenerationRequestApp(t)
	video := seedGenerationRequestVideo(t, app, "duration-only", "ready")
	if err := app.cat.UpdateVideoMeta(ctx, video.ID, catalog.VideoMetaPatch{DurationSecondsSet: true}); err != nil {
		t.Fatal(err)
	}
	app.generationRunner(video.DriveID).Stop()

	result, err := app.requestDriveGeneration(ctx, video.DriveID)
	if err != nil || result.State != "ready" || result.Message != "资源已全部就绪" {
		t.Fatalf("missing duration result = %+v, %v; want ready", result, err)
	}
	if counts := dueCounts(t, app); counts.Thumbnails != 0 || counts.Media != 0 || counts.Fingerprints != 0 || counts.Durations != 1 {
		t.Fatalf("counts = %+v, want only the duration due", counts)
	}
	release()
	waitGenerationIdle(t, app, video.DriveID)
	if got, err := app.cat.GetVideo(ctx, video.ID); err != nil || got.DurationSeconds <= 0 {
		t.Fatalf("video = %+v, %v; want background duration probe after ready response", got, err)
	}
}

func TestDriveGenerationRequestRetriesEveryFailedKind(t *testing.T) {
	ctx := context.Background()
	app, _ := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "ready", "ready")
	seedGenerationRequestVideo(t, app, "failed", "failed")

	result, err := app.requestDriveGeneration(ctx, "drive-id")
	if err != nil || result.State != "started" || result.Message != "已触发资源生成" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	failed, err := app.cat.GetVideo(ctx, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if failed.PreviewStatus != "pending" || failed.FingerprintStatus != "pending" {
		t.Fatalf("reset states = preview:%s fingerprint:%s, want pending", failed.PreviewStatus, failed.FingerprintStatus)
	}
	stats, err := app.cat.CountDriveAssetStatsForDrive(ctx, "drive-id")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Thumbnails["drive-id"].Failed != 0 || stats.Teasers["drive-id"].Failed != 0 || stats.Fingerprints["drive-id"].Failed != 0 {
		t.Fatalf("remaining failures = %+v", stats)
	}
}

func TestDriveGenerationRequestHandlesDisabledPreviewSwitch(t *testing.T) {
	ctx := context.Background()

	t.Run("pending teaser alone reports ready", func(t *testing.T) {
		app, _ := newGenerationRequestApp(t)
		app.previewGate.Set(false)
		pendingTeaser := seedGenerationRequestVideo(t, app, "pending-teaser", "ready")
		if err := app.cat.UpdatePreviewForSource(ctx, pendingTeaser, "", "pending"); err != nil {
			t.Fatal(err)
		}
		result, err := app.requestDriveGeneration(ctx, "drive-id")
		if err != nil || result.State != "ready" || result.Message != "资源已全部就绪" {
			t.Fatalf("disabled pending teaser result = %+v, err = %v", result, err)
		}
	})

	t.Run("failed media retries for signatures and covers", func(t *testing.T) {
		app, _ := newGenerationRequestApp(t)
		app.previewGate.Set(false)
		failedMedia := seedGenerationRequestVideo(t, app, "failed-media", "ready")
		if err := app.cat.MarkMediaFailedForSource(ctx, failedMedia); err != nil {
			t.Fatal(err)
		}
		result, err := app.requestDriveGeneration(ctx, "drive-id")
		if err != nil || result.State != "started" || result.Message != "已触发资源生成" {
			t.Fatalf("disabled failed media result = %+v, err = %v", result, err)
		}
		if counts := dueCounts(t, app); counts.Media != 1 {
			t.Fatalf("media due = %d, want 1", counts.Media)
		}
	})
}

func TestDriveGenerationRequestAllowedWhileScanning(t *testing.T) {
	app, _ := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "failed", "failed")
	app.scanQueued = map[string]bool{"drive-id": true}
	result, err := app.requestDriveGeneration(context.Background(), "drive-id")
	if err != nil || result.State != "started" {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
}

func TestRepeatedDriveGenerationRequestsShareTheDueWork(t *testing.T) {
	app, _ := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "pending", "pending")
	var requests sync.WaitGroup
	failures := make(chan error, 20)
	for range 20 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			result, err := app.requestDriveGeneration(context.Background(), "drive-id")
			if err == nil && result.State != "started" {
				err = errors.New("request was not started: " + result.State)
			}
			failures <- err
		}()
	}
	requests.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if counts := dueCounts(t, app); counts.Media != 1 {
		t.Fatalf("media due = %d, want the one pending video", counts.Media)
	}
}

func TestDriveGenerationRequestRejectsMissingUnavailableAndBlockedDrives(t *testing.T) {
	app, _ := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "failed", "failed")
	ctx := context.Background()
	if _, err := app.requestDriveGeneration(ctx, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing drive error = %v", err)
	}
	seedGenerationDrive(t, app.cat, "detached")
	if _, err := app.requestDriveGeneration(ctx, "detached"); err == nil {
		t.Fatal("a drive without generation was acknowledged")
	}
	gate := app.driveOperationGate("drive-id")
	gate.mu.Lock()
	gate.beginBlockedLocked()
	gate.pending = true
	gate.mu.Unlock()
	result, err := app.requestDriveGeneration(ctx, "drive-id")
	if err != nil || result.State != "busy" {
		t.Fatalf("blocked result=%+v, err=%v", result, err)
	}
	video, _ := app.cat.GetVideo(ctx, "failed")
	if video.FingerprintStatus != "failed" {
		t.Fatal("blocked request reset failed work")
	}
}

func TestDriveGenerationRequestDoesNotCallIneligibleFailuresReady(t *testing.T) {
	ctx := context.Background()
	app, _ := newGenerationRequestApp(t)
	now := time.Now()
	invalid := &catalog.Video{
		ID: "invalid-size", DriveID: "drive-id", FileID: "invalid-size", FileName: "invalid-size.mp4",
		Title: "invalid-size", Size: 0, DurationSeconds: 30,
		ThumbnailURL: "/p/thumb/invalid-size", PreviewStatus: "ready", PreviewLocal: "invalid-size.mp4",
		FingerprintStatus: "failed", CreatedAt: now, PublishedAt: now,
	}
	if err := app.cat.UpsertVideo(ctx, invalid); err != nil {
		t.Fatal(err)
	}
	markMediaDone(t, app.cat, invalid.ID)
	result, err := app.requestDriveGeneration(ctx, "drive-id")
	if err == nil || result.State == "ready" || err.Error() != "资源尚未就绪，但当前没有可生成的项目" {
		t.Fatalf("ineligible failure was acknowledged as ready: %+v, %v", result, err)
	}
}

func TestAcceptedDriveGenerationSurvivesHTTPContextCancellation(t *testing.T) {
	app, release := newGenerationRequestApp(t)
	seedGenerationRequestVideo(t, app, "failed", "failed")
	reqCtx, cancelRequest := context.WithCancel(context.Background())
	result, err := app.requestDriveGeneration(reqCtx, "drive-id")
	cancelRequest()
	if err != nil || result.State != "started" {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
	release()
	waitGenerationIdle(t, app, "drive-id")
	if got, err := app.cat.GetVideo(context.Background(), "failed"); err != nil || got.ThumbnailURL == "" {
		t.Fatalf("video = %+v, %v; want the retried cover generated", got, err)
	}
}
