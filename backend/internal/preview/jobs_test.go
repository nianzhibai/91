package preview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/tasklimit"
)

func TestThumbnailJobUpdatesThumbnailAndDurationWithoutChangingPreviewStatus(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-worker-video")

	gen := &fakeThumbGenerator{probeDuration: 42}
	drv := &previewFakeDrive{}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want generated thumb URL", got.ThumbnailURL)
	}
	if got.PreviewStatus != "pending" {
		t.Fatalf("preview status = %q, want pending", got.PreviewStatus)
	}
	if got.DurationSeconds != 42 {
		t.Fatalf("duration = %d, want probed duration", got.DurationSeconds)
	}
	if gen.thumbnailVideoID != video.ID {
		t.Fatalf("thumbnail video id = %q, want %q", gen.thumbnailVideoID, video.ID)
	}
	if gen.thumbnailDuration != 42 {
		t.Fatalf("thumbnail duration = %.1f, want probed duration", gen.thumbnailDuration)
	}
	if gen.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1 for thumbnail generation", gen.probeCalls)
	}
	if drv.streamFileID != video.FileID {
		t.Fatalf("stream file id = %q, want %q", drv.streamFileID, video.FileID)
	}
}

func TestThumbnailJobLeavesExistingCoverDurationToProbe(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-worker-existing-thumbnail")
	video.ThumbnailURL = "/p/thumb/" + video.ID
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeThumbGenerator{probeDuration: 19}
	drv := &previewFakeDrive{}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)
	if gen.probeCalls != 0 {
		t.Fatal("ordinary cover work probed existing thumbnail duration")
	}
	worker.ProbeDuration(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.DurationSeconds != 19 {
		t.Fatalf("duration = %d, want probed duration", got.DurationSeconds)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want unchanged existing thumbnail", got.ThumbnailURL)
	}
	ready, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "ready", 0)
	if err != nil {
		t.Fatalf("list ready thumbnails: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != video.ID {
		t.Fatalf("ready thumbnails = %#v, want only %s", ready, video.ID)
	}
	if gen.probeCalls != 1 {
		t.Fatalf("probe calls = %d, want 1", gen.probeCalls)
	}
	if gen.thumbnailVideoID != "" {
		t.Fatalf("thumbnail generation video id = %q, want no regeneration", gen.thumbnailVideoID)
	}
}

func TestThumbnailJobGeneratesThumbnailForCrawlerLikeVideoID(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "scriptcrawler-crawler-main-source001")

	gen := &fakeThumbGenerator{probeDuration: 42}
	drv := &previewFakeDrive{kind: "pikpak"}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want generated thumb URL", got.ThumbnailURL)
	}
	ready, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "ready", 0)
	if err != nil {
		t.Fatalf("list ready thumbnails: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != video.ID {
		t.Fatalf("ready thumbnails = %#v, want only %s", ready, video.ID)
	}
	if gen.probeCalls != 1 || gen.generateCalls != 1 {
		t.Fatalf("generator calls probe=%d generate=%d, want one thumbnail generation", gen.probeCalls, gen.generateCalls)
	}
}

func TestDurationBackfillFailurePreservesReadyThumbnail(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-worker-existing-thumbnail-probe-fails")
	video.ThumbnailURL = "/p/thumb/" + video.ID
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeThumbGenerator{probeErr: errors.New("invalid data found when processing input")}
	drv := &previewFakeDrive{}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.ProbeDuration(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want unchanged existing thumbnail", got.ThumbnailURL)
	}
	if got.DurationSeconds != 0 {
		t.Fatalf("duration = %d, want still unknown", got.DurationSeconds)
	}
	ready, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "ready", 0)
	if err != nil {
		t.Fatalf("list ready thumbnails: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != video.ID {
		t.Fatalf("ready thumbnails = %#v, want only %s", ready, video.ID)
	}
	worker.Run(ctx, video)
	if gen.probeCalls != 1 {
		t.Fatalf("ordinary cover work repeated duration probe %d times", gen.probeCalls)
	}
	counts, err := cat.CountDueGeneration(ctx, video.DriveID, true, time.Now())
	if err != nil {
		t.Fatalf("count due generation: %v", err)
	}
	if counts.Thumbnails != 0 {
		t.Fatalf("missing thumbnails = %d, want 0 for an existing cover", counts.Thumbnails)
	}
}

func TestThumbnailJobUsesOriginalVideoWhenLocalPreviewExists(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-worker-original-with-local-preview")
	localPreview := filepath.Join(t.TempDir(), "preview.mp4")
	if err := os.WriteFile(localPreview, []byte("preview"), 0o644); err != nil {
		t.Fatalf("write local preview: %v", err)
	}
	video.PreviewLocal = localPreview
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeThumbGenerator{probeDuration: 42}
	drv := &previewFakeDrive{}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want generated thumb URL", got.ThumbnailURL)
	}
	if gen.thumbnailURL != "https://video.example/clip.mp4" {
		t.Fatalf("thumbnail source = %q, want original video stream", gen.thumbnailURL)
	}
	if gen.thumbnailDuration != 42 {
		t.Fatalf("thumbnail duration = %.1f, want original video duration", gen.thumbnailDuration)
	}
	if gen.probeCalls != 1 || drv.streamCalls != 1 {
		t.Fatalf("remote work probe=%d stream=%d, want original-source probe and generation", gen.probeCalls, drv.streamCalls)
	}
}

func TestMediaJobGeneratesTeaserWithoutReplacingExistingThumbnail(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-worker-video")
	video.ThumbnailURL = "https://thumbnail.example/original.jpg"
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeTeaserGenerator{}
	drv := &previewFakeDrive{}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "https://thumbnail.example/original.jpg" {
		t.Fatalf("thumbnail = %q, want existing thumbnail unchanged", got.ThumbnailURL)
	}
	if got.PreviewStatus != "ready" {
		t.Fatalf("preview status = %q, want ready", got.PreviewStatus)
	}
	if got.PreviewLocal != video.ID+".mp4" {
		t.Fatalf("preview local = %q, want portable teaser filename", got.PreviewLocal)
	}
}

func TestMediaJobStoresTeaserSignature(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "signed-preview-video")
	signature := &mediasig.Signature{Duration: time.Minute, Frames: []mediasig.Frame{
		{At: 12 * time.Second, Hash: 0x1234, Informative: true},
	}}
	worker := NewMediaJob(&fakeTeaserGenerator{signature: signature}, cat, &previewFakeDrive{})

	worker.Run(ctx, video)

	stored, err := cat.LoadVideoSignatures(ctx, []string{video.ID})
	if err != nil {
		t.Fatalf("load signatures: %v", err)
	}
	if got := stored[video.ID]; got == nil || got.Duration != time.Minute || len(got.Frames) != 1 || got.Frames[0] != signature.Frames[0] {
		t.Fatalf("stored signature = %+v, want the teaser signature", got)
	}
}

func TestMediaJobLeavesThumbnailPendingWhenSegmentsGiveNone(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "media-without-thumbnail")
	worker := NewMediaJob(&fakeTeaserGenerator{}, cat, &previewFakeDrive{})

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PreviewStatus != "ready" || got.PreviewLocal == "" || got.ThumbnailURL != "" {
		t.Fatalf("preview status=%q local=%q thumbnail=%q, want the teaser and the cover left to its step",
			got.PreviewStatus, got.PreviewLocal, got.ThumbnailURL)
	}
}

func TestMediaJobSavesThumbnailFromItsSegments(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "media-with-thumbnail")
	thumbnail := filepath.Join(t.TempDir(), "thumb.jpg")
	if err := os.WriteFile(thumbnail, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	gen := &fakeTeaserGenerator{thumbnailPath: thumbnail}
	worker := NewMediaJob(gen, cat, &previewFakeDrive{})

	worker.Run(ctx, video)

	if len(gen.requests) != 1 || !gen.requests[0].Thumbnail {
		t.Fatalf("requests = %+v, want the missing thumbnail requested", gen.requests)
	}
	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID || got.ThumbnailSource != catalog.ThumbnailGenerated || got.PreviewStatus != "ready" {
		t.Fatalf("thumbnail = %q (%q) preview = %q, want both from one job", got.ThumbnailURL, got.ThumbnailSource, got.PreviewStatus)
	}
}

func TestMediaJobSettlesForVideosTooShortToSign(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "short-clip")
	video.DurationSeconds = int(mediasig.MinDuration/time.Second) - 1
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatal(err)
	}
	gen := &fakeTeaserGenerator{}
	worker := NewMediaJob(gen, cat, &previewFakeDrive{})
	stored, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	if wants := stored.MediaWants(true); !wants.Teaser || wants.Signature {
		t.Fatalf("wants = %+v, want only the teaser", wants)
	}

	worker.Run(ctx, stored)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PreviewStatus != "ready" || got.MediaStatus != "ready" {
		t.Fatalf("preview = %q media = %q, want both settled", got.PreviewStatus, got.MediaStatus)
	}
	if counts, err := cat.CountDueGeneration(ctx, video.DriveID, true, time.Now()); err != nil || counts.Media != 0 {
		t.Fatalf("due = %+v err = %v, want the finished job not due again", counts, err)
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want one", gen.generateCalls)
	}
}

func TestMediaRenewalReplacesOnlyGeneratedThumbnails(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		source  string
		url     string
		renewed bool
	}{
		{catalog.ThumbnailGenerated, "/p/thumb/", true},
		{catalog.ThumbnailProvided, "/p/thumb/", false},
		{catalog.ThumbnailCustom, "https://covers.example/a.jpg", false},
	} {
		cat, video := seedPreviewTestVideo(t, "renewal-"+tc.source)
		url := tc.url
		if url == "/p/thumb/" {
			url += video.ID
		}
		video.ThumbnailURL, video.ThumbnailSource = url, tc.source
		if err := cat.UpsertVideo(ctx, video); err != nil {
			t.Fatal(err)
		}
		if err := cat.RequestMediaRenewal(ctx, []string{video.ID}); err != nil {
			t.Fatal(err)
		}
		before, err := cat.GetVideo(ctx, video.ID)
		if err != nil {
			t.Fatal(err)
		}
		thumbnail := filepath.Join(t.TempDir(), "thumb.jpg")
		if err := os.WriteFile(thumbnail, []byte("jpeg"), 0o644); err != nil {
			t.Fatal(err)
		}
		gen := &fakeTeaserGenerator{thumbnailPath: thumbnail}
		NewMediaJob(gen, cat, &previewFakeDrive{}).Run(ctx, before)

		if len(gen.requests) != 1 || gen.requests[0].Thumbnail != tc.renewed {
			t.Fatalf("%s: requests = %+v, want thumbnail requested = %v", tc.source, gen.requests, tc.renewed)
		}
		after, err := cat.GetVideo(ctx, video.ID)
		if err != nil {
			t.Fatal(err)
		}
		renewed := after.ThumbnailUpdatedAt.After(before.ThumbnailUpdatedAt)
		if after.ThumbnailURL != url || after.ThumbnailSource != tc.source || renewed != tc.renewed {
			t.Fatalf("%s: cover = %q/%q renewed=%v, want %q kept, renewed=%v", tc.source, after.ThumbnailURL, after.ThumbnailSource, renewed, url, tc.renewed)
		}
	}
}

func TestMediaJobRemovesPreviousLocalTeaserAfterNewTeaserIsReady(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-cleanup-video")
	oldPath := filepath.Join(t.TempDir(), "old-teaser.mp4")
	if err := os.WriteFile(oldPath, []byte("old teaser"), 0o644); err != nil {
		t.Fatalf("write old teaser: %v", err)
	}
	video.PreviewLocal = filepath.Base(oldPath)
	video.PreviewStatus = "ready"
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeTeaserGenerator{
		localPath: filepath.Join(filepath.Dir(oldPath), "new-teaser.mp4"),
	}
	drv := &previewFakeDrive{}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old teaser still exists or stat failed with unexpected error: %v", err)
	}
	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewLocal != filepath.Base(gen.localPath) {
		t.Fatalf("preview local = %q, want %q", got.PreviewLocal, filepath.Base(gen.localPath))
	}
}

// seedReadyStableTeaser stores a ready teaser at the stable path the worker's
// MoveToLocal overwrites, then returns a stale snapshot of the row.
func seedReadyStableTeaser(t *testing.T, id string) (*catalog.Catalog, *catalog.Video, string) {
	t.Helper()
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, id)
	localPath := filepath.Join(t.TempDir(), id+".mp4")
	if err := os.WriteFile(localPath, []byte("teaser"), 0o644); err != nil {
		t.Fatal(err)
	}
	video.Size = 100
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpdatePreviewForSource(ctx, video, filepath.Base(localPath), "ready"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	return cat, snapshot, localPath
}

func TestMediaJobKeepsReferencedTeaserWhenStaleWriteIsRejected(t *testing.T) {
	ctx := context.Background()
	cat, snapshot, localPath := seedReadyStableTeaser(t, "stale-same-bytes")
	// A scan fills in a missing provider hash: same bytes, same teaser reference.
	if err := cat.UpdateVideoMeta(ctx, snapshot.ID, catalog.VideoMetaPatch{ContentHash: "abc"}); err != nil {
		t.Fatal(err)
	}

	NewMediaJob(&fakeTeaserGenerator{localPath: localPath}, cat, &previewFakeDrive{}).Run(ctx, snapshot)

	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("referenced teaser removed after rejected write: %v", err)
	}
	got, err := cat.GetVideo(ctx, snapshot.ID)
	if err != nil || got.PreviewLocal != filepath.Base(localPath) || got.PreviewStatus != "ready" {
		t.Fatalf("row after rejected write = %+v, %v", got, err)
	}
}

func TestMediaJobRemovesUnreferencedTeaserWhenStaleWriteIsRejected(t *testing.T) {
	ctx := context.Background()
	cat, snapshot, localPath := seedReadyStableTeaser(t, "stale-new-bytes")
	// The file was replaced in place: the reset clears the teaser reference.
	if err := cat.UpdateVideoMeta(ctx, snapshot.ID, catalog.VideoMetaPatch{ResetContent: true, Size: 200}); err != nil {
		t.Fatal(err)
	}

	NewMediaJob(&fakeTeaserGenerator{localPath: localPath}, cat, &previewFakeDrive{}).Run(ctx, snapshot)

	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("teaser for replaced bytes still exists: %v", err)
	}
	got, err := cat.GetVideo(ctx, snapshot.ID)
	if err != nil || got.PreviewLocal != "" || got.PreviewStatus != "pending" {
		t.Fatalf("row after rejected write = %+v, %v", got, err)
	}
}

func TestMediaJobNeverCallsDriveUploadOrEnsureDir(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-local-only-video")
	localPath := filepath.Join(t.TempDir(), "local-only-teaser.mp4")
	gen := &fakeTeaserGenerator{localPath: localPath}
	drv := &previewFakeDrive{}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewStatus != "ready" {
		t.Fatalf("preview status = %q, want ready", got.PreviewStatus)
	}
	if got.PreviewLocal != filepath.Base(localPath) {
		t.Fatalf("preview local = %q, want %q", got.PreviewLocal, filepath.Base(localPath))
	}
	if got.PreviewFileID != "" {
		t.Fatalf("preview file id = %q, want empty for local-only teaser", got.PreviewFileID)
	}
	if drv.ensureDirCalls != 0 {
		t.Fatalf("ensure dir calls = %d, want 0 (teaser/cover must not write back to drive)", drv.ensureDirCalls)
	}
	if drv.uploadCalls != 0 {
		t.Fatalf("upload calls = %d, want 0 (teaser/cover must not write back to drive)", drv.uploadCalls)
	}
}

func TestMediaJobGeneratesTeaserForLargeVideo(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-large-video")
	video.Size = 6 * 1024 * 1024 * 1024
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeTeaserGenerator{}
	drv := &previewFakeDrive{}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewStatus != "ready" {
		t.Fatalf("preview status = %q, want ready", got.PreviewStatus)
	}
	if drv.streamCalls != 1 {
		t.Fatalf("stream calls = %d, want 1", drv.streamCalls)
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want 1", gen.generateCalls)
	}
}

func TestMediaJobDiscardsImplausibleStoredDuration(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-implausible-duration")
	video.Size = 24_184_736
	video.DurationSeconds = 2_481_536
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeTeaserGenerator{}
	worker := NewMediaJob(gen, cat, &previewFakeDrive{})
	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.DurationSeconds != 0 {
		t.Fatalf("duration = %d, want corrupt metadata cleared", got.DurationSeconds)
	}
	if gen.generatedDuration != 0 {
		t.Fatalf("generation duration = %.1f, want unknown-duration safe plan", gen.generatedDuration)
	}
}

func TestMediaJobRateLimitLeavesCurrentPendingAndSkipsNextVideo(t *testing.T) {
	ctx := context.Background()
	cat, first := seedPreviewTestVideo(t, "preview-rate-limit-1")
	second := *first
	second.ID = "preview-rate-limit-2"
	second.FileID = "file-id-2"
	if err := cat.UpsertVideo(ctx, &second); err != nil {
		t.Fatalf("seed second video: %v", err)
	}

	gen := &fakeTeaserGenerator{
		generateErr: &drives.RateLimitError{
			Provider:   "onedrive",
			RetryAfter: 2 * time.Hour,
			Err:        errors.New("429 Too Many Requests"),
		},
	}
	drv := &previewFakeDrive{}
	worker := NewMediaJob(gen, cat, drv)

	before := time.Now()
	worker.Run(ctx, first)
	gotFirst, err := cat.GetVideo(ctx, first.ID)
	if err != nil {
		t.Fatalf("get first video: %v", err)
	}
	if gotFirst.PreviewStatus != "pending" {
		t.Fatalf("first preview status = %q, want pending after rate limit", gotFirst.PreviewStatus)
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want 1", gen.generateCalls)
	}
	assertCooldownAround(t, cooldownUntil(worker.Cooldown), before, 2*time.Hour)

	gen.generateErr = nil
	worker.Run(ctx, &second)
	gotSecond, err := cat.GetVideo(ctx, second.ID)
	if err != nil {
		t.Fatalf("get second video: %v", err)
	}
	if gotSecond.PreviewStatus != "pending" {
		t.Fatalf("second preview status = %q, want pending while drive is cooling down", gotSecond.PreviewStatus)
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want second video skipped during cooldown", gen.generateCalls)
	}
}

func TestMediaJobKeepsRecoverableFailurePendingUntilCooldownEnds(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-rate-limit-retry")
	gen := &fakeTeaserGenerator{generateErrs: []error{
		&drives.RateLimitError{
			Provider:   "p115",
			RetryAfter: 20 * time.Millisecond,
			Err:        errors.New("429 Too Many Requests"),
		},
		nil,
	}}
	worker := NewMediaJob(gen, cat, &previewFakeDrive{kind: "p115"})

	if got := worker.Run(ctx, video); got != generation.StepPaused {
		t.Fatalf("recoverable preview failure outcome = %v, want paused", got)
	}
	if got := worker.Run(ctx, video); got != generation.StepPaused || gen.generateCalls != 1 {
		t.Fatalf("job read the drive during its cooldown: outcome=%v calls=%d", got, gen.generateCalls)
	}
	time.Sleep(30 * time.Millisecond)
	current, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := worker.Run(ctx, current); got != generation.StepSettled {
		t.Fatalf("retry after the cooldown outcome = %v, want settled", got)
	}
	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewStatus != "ready" || gen.generateCalls != 2 {
		t.Fatalf("preview status = %q after %d calls, want ready after one retry", got.PreviewStatus, gen.generateCalls)
	}
}

func TestThumbnailJobRateLimitHonorsRetryAfter(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-rate-limit")

	gen := &fakeThumbGenerator{
		generateErr: &drives.RateLimitError{
			Provider:   "media source",
			RetryAfter: 2 * time.Hour,
			Err:        errors.New("429 Too Many Requests"),
		},
	}
	drv := &previewFakeDrive{}
	worker := NewThumbnailJob(gen, cat, drv)

	before := time.Now()
	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "" {
		t.Fatalf("thumbnail = %q, want unchanged after rate limit", got.ThumbnailURL)
	}
	assertCooldownAround(t, cooldownUntil(worker.Cooldown), before, 2*time.Hour)
}

func TestThumbnailJobProviderErrorsRespectThumbnailRetryLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cat, video := seedPreviewTestVideo(t, "thumb-provider-retry-limit")
	gen := &fakeThumbGenerator{
		probeDuration: 42,
		generateErr:   errors.New("Server returned 503 Service Unavailable"),
	}
	worker := NewThumbnailJob(gen, cat, &previewFakeDrive{kind: "pikpak"})
	worker.RateLimitCooldown = time.Millisecond
	for attempt := 1; attempt <= defaultThumbTransientMediaMaxFailures; attempt++ {
		time.Sleep(2 * time.Millisecond)
		want := generation.StepSettled
		if attempt < defaultThumbTransientMediaMaxFailures {
			want = generation.StepPaused
		}
		if got := worker.Run(ctx, video); got != want {
			t.Fatalf("attempt %d outcome = %v, want %v", attempt, got, want)
		}
	}
	if gen.generateCalls != defaultThumbTransientMediaMaxFailures {
		t.Fatal("thumbnail retry limit was not enforced")
	}
	failed, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "failed", 100)
	if err != nil || len(failed) != 1 {
		t.Fatalf("exhausted thumbnail did not fail: %v, %v", failed, err)
	}
}

func TestP115WAFStreamRateLimitKeepsPreviewPending(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-p115-waf-405")
	drv := &previewFakeDrive{
		kind: "p115",
		streamErr: &drives.RateLimitError{
			Provider:   "p115",
			RetryAfter: time.Hour,
			Err:        errors.New(`<!doctypehtml><html><title>405</title><p>blocked</p>`),
		},
	}
	worker := NewMediaJob(&fakeTeaserGenerator{}, cat, drv)

	worker.Run(ctx, video)
	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewStatus != "pending" {
		t.Fatalf("preview status = %q, want pending", got.PreviewStatus)
	}
	if cooldownUntil(worker.Cooldown).IsZero() {
		t.Fatal("preview worker should enter cooldown")
	}
}

func TestP115WAFStreamRateLimitKeepsThumbnailPending(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-p115-waf-405")
	drv := &previewFakeDrive{
		kind: "p115",
		streamErr: &drives.RateLimitError{
			Provider:   "p115",
			RetryAfter: time.Hour,
			Err:        errors.New(`<!doctypehtml><html><title>405</title><p>blocked</p>`),
		},
	}
	worker := NewThumbnailJob(&fakeThumbGenerator{}, cat, drv)

	outcome := worker.Run(ctx, video)
	pending, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "pending", 0)
	if err != nil {
		t.Fatalf("list pending thumbnails: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != video.ID {
		t.Fatalf("pending thumbnails = %#v, want only %s", pending, video.ID)
	}
	if outcome != generation.StepPaused {
		t.Fatalf("outcome = %v, want paused after cooldown", outcome)
	}
	if cooldownUntil(worker.Cooldown).IsZero() {
		t.Fatal("thumbnail worker should enter cooldown")
	}
}

func TestThumbnailJobP115MessageOnlyErrorFailsWithoutCooldown(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-p115-message-only")

	gen := &fakeThumbGenerator{
		generateErr: errors.New("ffmpeg thumb: exit status 183, stderr: partial file Cannot determine format of input 0:0 after EOF"),
	}
	drv := &previewFakeDrive{kind: "p115"}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	failed, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "failed", 0)
	if err != nil {
		t.Fatalf("list failed thumbnails: %v", err)
	}
	if len(failed) != 1 || failed[0].ID != video.ID {
		t.Fatalf("failed thumbnails = %#v, want only %s", failed, video.ID)
	}
	if !cooldownUntil(worker.Cooldown).IsZero() {
		t.Fatalf("cooldown until = %s, want no cooldown for message-only media error", cooldownUntil(worker.Cooldown))
	}
	if gen.generateCalls != 2 || drv.streamCalls != 2 {
		t.Fatalf("calls generate=%d stream=%d, want one failure-driven link refresh before the terminal failure", gen.generateCalls, drv.streamCalls)
	}
}

func TestThumbnailJobSettlesP115MessageOnlyError(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-p115-no-requeue")

	gen := &fakeThumbGenerator{
		generateErr: errors.New("ffmpeg thumb: partial file Cannot determine format of input 0:0 after EOF"),
	}
	drv := &previewFakeDrive{kind: "p115"}
	worker := NewThumbnailJob(gen, cat, drv)

	if got := worker.Run(ctx, video); got == generation.StepPaused {
		t.Fatal("message-only failure stayed pending")
	}

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "" {
		t.Fatalf("thumbnail = %q, want empty after message-only failure", got.ThumbnailURL)
	}
	failed, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "failed", 0)
	if err != nil {
		t.Fatalf("list failed thumbnails: %v", err)
	}
	if len(failed) != 1 || failed[0].ID != video.ID {
		t.Fatalf("failed thumbnails = %#v, want only %s", failed, video.ID)
	}
}

func TestThumbnailJobPikPakMoovAtomErrorFailsWithoutCooldown(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-pikpak-missing-moov")

	mediaErr := errors.New("ffprobe: exit status 1, stderr: moov atom not found Invalid data found when processing input")
	gen := &fakeThumbGenerator{
		probeErr:    mediaErr,
		generateErr: mediaErr,
	}
	drv := &previewFakeDrive{kind: "pikpak"}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	failed, err := cat.ListVideosByThumbnailStatus(ctx, video.DriveID, "failed", 0)
	if err != nil {
		t.Fatalf("list failed thumbnails: %v", err)
	}
	if len(failed) != 1 || failed[0].ID != video.ID {
		t.Fatalf("failed thumbnails = %#v, want only %s", failed, video.ID)
	}
	if !cooldownUntil(worker.Cooldown).IsZero() {
		t.Fatalf("cooldown until = %s, want no cooldown for invalid PikPak MP4", cooldownUntil(worker.Cooldown))
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want 1", gen.generateCalls)
	}
}

func TestMediaJobP115ForbiddenFailsOnlyThisVideo(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-p115-transient")

	gen := &fakeTeaserGenerator{
		generateErr: errors.New("ffmpeg: exit status 1, stderr: Server returned 403 Forbidden"),
	}
	drv := &previewFakeDrive{kind: "p115"}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.PreviewStatus != "failed" {
		t.Fatalf("preview status = %q, want failed after rejected original source", got.PreviewStatus)
	}
	if !cooldownUntil(worker.Cooldown).IsZero() {
		t.Fatal("one rejected file must not cool down the drive")
	}
	if gen.generateCalls != 1 {
		t.Fatalf("generate calls = %d, want 1", gen.generateCalls)
	}
}

func TestP123TransientErrorsShouldCooldown(t *testing.T) {
	drv := &previewFakeDrive{kind: "p123"}
	for _, err := range []error{
		errors.New("Server returned 403 Forbidden"),
		errors.New("http 503 service unavailable"),
	} {
		if !driveErrorShouldCooldown(drv, err) {
			t.Fatalf("driveErrorShouldCooldown(%v) = false, want true", err)
		}
	}
	if driveErrorShouldCooldown(drv, errors.New("请求太频繁")) {
		t.Fatal("message-only throttling text should not trigger p123 cooldown")
	}
	if driveErrorShouldCooldown(drv, errors.New("invalid credential")) {
		t.Fatal("invalid credential should not trigger p123 cooldown")
	}
}

func TestWopanTransientErrorsShouldCooldown(t *testing.T) {
	drv := &previewFakeDrive{kind: "wopan"}
	for _, err := range []error{
		errors.New("ffmpeg: Server returned 403 Forbidden"),
		errors.New("wopan download url: request failed with status: 429 Too Many Requests"),
		errors.New("http 503 service unavailable"),
	} {
		if !driveErrorShouldCooldown(drv, err) {
			t.Fatalf("driveErrorShouldCooldown(%v) = false, want true", err)
		}
	}
	if driveErrorShouldCooldown(drv, errors.New("操作频繁，请稍后重试")) {
		t.Fatal("message-only throttling text should not trigger wopan cooldown")
	}
	if driveErrorShouldCooldown(drv, errors.New("invalid access token")) {
		t.Fatal("invalid access token should not trigger wopan cooldown")
	}
}

func TestGuangYaPanTransientErrorsShouldCooldown(t *testing.T) {
	drv := &previewFakeDrive{kind: "guangyapan"}
	for _, err := range []error{
		errors.New("ffmpeg: Server returned 403 Forbidden"),
		errors.New("guangyapan api rate limited: status=429 msg=操作频繁，请稍后重试"),
		errors.New("http 503 service unavailable"),
	} {
		if !driveErrorShouldCooldown(drv, err) {
			t.Fatalf("driveErrorShouldCooldown(%v) = false, want true", err)
		}
	}
	if driveErrorShouldCooldown(drv, errors.New("操作频繁，请稍后重试")) {
		t.Fatal("message-only throttling text should not trigger guangyapan cooldown")
	}
	if driveErrorShouldCooldown(drv, errors.New("invalid access token")) {
		t.Fatal("invalid access token should not trigger guangyapan cooldown")
	}
}

func TestGoogleDriveMediaErrorsShouldCooldown(t *testing.T) {
	drv := &previewFakeDrive{kind: "googledrive"}
	for _, err := range []error{
		errors.New("ffmpeg: Server returned 403 Forbidden"),
		errors.New("http 503 service unavailable"),
	} {
		if !driveErrorShouldCooldown(drv, err) {
			t.Fatalf("driveErrorShouldCooldown(%v) = false, want true", err)
		}
	}
	for _, err := range []error{
		errors.New("google drive api error: usageLimits userRateLimitExceeded"),
		errors.New("downloadQuotaExceeded: The download quota for this file has been exceeded"),
		errors.New("sharingRateLimitExceeded"),
	} {
		if driveErrorShouldCooldown(drv, err) {
			t.Fatalf("message-only google drive error %v should not trigger cooldown", err)
		}
	}
	if driveErrorShouldCooldown(drv, errors.New("invalid credentials")) {
		t.Fatal("invalid credentials should not trigger googledrive cooldown")
	}
}

func TestThumbnailJobPrefersGenerationStream(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-generation-stream")
	gen := &fakeThumbGenerator{}
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	if gen.thumbnailURL != "https://hls.example/initial.m3u8" {
		t.Fatalf("thumbnail source = %q", gen.thumbnailURL)
	}
	if drv.streamCalls != 0 {
		t.Fatalf("original stream calls = %d, want 0", drv.streamCalls)
	}
	if len(drv.generationRefreshes) != 1 || drv.generationRefreshes[0] {
		t.Fatalf("generation refresh flags = %#v", drv.generationRefreshes)
	}
}

func TestThumbnailJobFallsBackToOriginalAfterGenerationDecodeError(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-generation-fallback")
	gen := &fakeThumbGenerator{generateErrs: []error{errors.New("invalid HLS data"), nil}}
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	if len(gen.thumbnailURLs) != 2 || gen.thumbnailURLs[0] != "https://hls.example/initial.m3u8" || gen.thumbnailURLs[1] != "https://video.example/clip.mp4" {
		t.Fatalf("thumbnail sources = %#v", gen.thumbnailURLs)
	}
	if drv.streamCalls != 1 {
		t.Fatalf("original stream calls = %d, want 1", drv.streamCalls)
	}
}

func TestThumbnailJobRefreshesRejectedGenerationStreamOnce(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-generation-refresh")
	forbidden := &drives.RateLimitError{
		Provider: "p115",
		Err:      errors.New("ffmpeg thumb: Server returned 403 Forbidden"),
	}
	gen := &fakeThumbGenerator{generateErrs: []error{forbidden, nil}}
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	if len(gen.thumbnailURLs) != 2 || gen.thumbnailURLs[1] != "https://hls.example/refreshed.m3u8" {
		t.Fatalf("thumbnail sources = %#v", gen.thumbnailURLs)
	}
	if len(drv.generationRefreshes) != 2 || drv.generationRefreshes[0] || !drv.generationRefreshes[1] {
		t.Fatalf("generation refresh flags = %#v", drv.generationRefreshes)
	}
	if drv.streamCalls != 0 {
		t.Fatalf("original stream calls = %d, want 0", drv.streamCalls)
	}
}

func TestThumbnailJobRefreshesP115OriginalOnlyAfterReadFailure(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "thumb-original-on-demand-refresh")
	gen := &fakeThumbGenerator{generateErrs: []error{
		errors.New("ffmpeg thumb: partial file after EOF"),
		nil,
	}}
	drv := &previewFakeDrive{kind: "p115"}
	worker := NewThumbnailJob(gen, cat, drv)

	worker.Run(ctx, video)

	if drv.streamCalls != 2 {
		t.Fatalf("stream calls = %d, want initial resolution plus one failure-driven refresh", drv.streamCalls)
	}
	if gen.generateCalls != 2 {
		t.Fatalf("generate calls = %d, want one retry with the refreshed link", gen.generateCalls)
	}
	got, err := cat.GetVideo(ctx, video.ID)
	if err != nil {
		t.Fatalf("get video: %v", err)
	}
	if got.ThumbnailURL != "/p/thumb/"+video.ID {
		t.Fatalf("thumbnail = %q, want recovered local thumbnail", got.ThumbnailURL)
	}
}

func TestMediaJobPrefersGenerationStreamWithoutOriginalRefreshes(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-generation-stream")
	gen := &fakeTeaserGenerator{}
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	if len(gen.generatedURLs) != 1 || gen.generatedURLs[0] != "https://hls.example/initial.m3u8" {
		t.Fatalf("preview sources = %#v", gen.generatedURLs)
	}
	if drv.streamCalls != 0 {
		t.Fatalf("original stream calls = %d, want none for a healthy generation stream", drv.streamCalls)
	}
}

func TestMediaJobFallsBackWhenGenerationStreamUnavailable(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-generation-unavailable")
	gen := &fakeTeaserGenerator{}
	drv := &generationPreviewDrive{
		previewFakeDrive: &previewFakeDrive{kind: "p115"},
		generationErrs:   []error{drives.ErrGenerationStreamUnavailable},
	}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	if len(gen.generatedURLs) != 1 || gen.generatedURLs[0] != "https://video.example/clip.mp4" {
		t.Fatalf("preview sources = %#v", gen.generatedURLs)
	}
	if drv.streamCalls != 1 {
		t.Fatalf("original stream calls = %d, want one on the healthy fallback path", drv.streamCalls)
	}
}

func assertCooldownAround(t *testing.T, until time.Time, before time.Time, want time.Duration) {
	t.Helper()
	if until.IsZero() {
		t.Fatal("cooldown is zero, want active cooldown")
	}
	min := before.Add(want - time.Second)
	max := time.Now().Add(want + time.Second)
	if until.Before(min) || until.After(max) {
		t.Fatalf("cooldown until = %s, want around %s from now", until.Format(time.RFC3339Nano), want)
	}
}

func TestMediaJobReusesP115LinkAcrossTeaserInputs(t *testing.T) {
	ctx := context.Background()
	cat, video := seedPreviewTestVideo(t, "preview-p115-refresh")
	video.DurationSeconds = 81
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("update video: %v", err)
	}

	gen := &fakeTeaserGenerator{}
	drv := &previewFakeDrive{kind: "p115"}
	worker := NewMediaJob(gen, cat, drv)

	worker.Run(ctx, video)

	if drv.streamCalls != 1 {
		t.Fatalf("stream calls = %d, want one task-scoped original link", drv.streamCalls)
	}
}

func seedPreviewTestVideo(t *testing.T, id string) (*catalog.Catalog, *catalog.Video) {
	t.Helper()
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() {
		if err := cat.Close(); err != nil {
			t.Fatalf("close catalog: %v", err)
		}
	})

	video := &catalog.Video{
		ID:            id,
		DriveID:       "drive-id",
		FileID:        "file-id",
		Title:         "Clip",
		PreviewStatus: "pending",
		PublishedAt:   time.Now(),
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	stored, err := cat.GetVideo(ctx, id)
	if err != nil {
		t.Fatalf("load seeded video: %v", err)
	}
	return cat, stored
}

type fakeThumbGenerator struct {
	thumbnailVideoID  string
	thumbnailDuration float64
	thumbnailURL      string
	probeCalls        int
	generateCalls     int
	probeDuration     float64
	probeErr          error
	generateErr       error
	generateErrs      []error
	thumbnailURLs     []string
}

func (g *fakeThumbGenerator) Probe(context.Context, *drives.StreamLink) (float64, error) {
	g.probeCalls++
	if g.probeErr != nil {
		return 0, g.probeErr
	}
	return g.probeDuration, nil
}

func (g *fakeThumbGenerator) GenerateThumbnail(_ context.Context, link *drives.StreamLink, videoID string, duration float64) (string, error) {
	g.generateCalls++
	g.thumbnailVideoID = videoID
	g.thumbnailDuration = duration
	if link != nil {
		g.thumbnailURL = link.URL
		g.thumbnailURLs = append(g.thumbnailURLs, link.URL)
	}
	if len(g.generateErrs) > 0 {
		err := g.generateErrs[0]
		g.generateErrs = g.generateErrs[1:]
		if err != nil {
			return "", err
		}
	}
	if g.generateErr != nil {
		return "", g.generateErr
	}
	return "/tmp/" + videoID + ".jpg", nil
}

type fakeTeaserGenerator struct {
	localPath         string
	generateErr       error
	generateCalls     int
	generateErrs      []error
	generatedURLs     []string
	generatedDuration float64
	signature         *mediasig.Signature
	partialSignature  bool
	thumbnailPath     string
	requests          []MediaRequest
}

func (g *fakeTeaserGenerator) Probe(context.Context, *drives.StreamLink) (float64, error) {
	return 0, nil
}

func (g *fakeTeaserGenerator) Generate(_ context.Context, link *drives.StreamLink, duration float64, request MediaRequest) (Media, error) {
	g.generateCalls++
	g.requests = append(g.requests, request)
	g.generatedDuration = duration
	if link != nil {
		g.generatedURLs = append(g.generatedURLs, link.URL)
	}
	if len(g.generateErrs) > 0 {
		err := g.generateErrs[0]
		g.generateErrs = g.generateErrs[1:]
		if err != nil {
			return Media{}, err
		}
	}
	if g.generateErr != nil {
		return Media{}, g.generateErr
	}
	media := Media{Signature: g.signature, SignatureComplete: g.signature != nil && !g.partialSignature}
	if request.Teaser {
		media.TeaserPath = "/tmp/source-teaser.mp4"
	}
	if request.Thumbnail && g.thumbnailPath != "" {
		media.ThumbnailPath = g.thumbnailPath
	}
	return media, nil
}

func (g *fakeTeaserGenerator) GenerateWithLinkRefresh(ctx context.Context, first *drives.StreamLink, duration float64, request MediaRequest, _ func(context.Context) (*drives.StreamLink, error)) (Media, error) {
	return g.Generate(ctx, first, duration, request)
}

func (g *fakeTeaserGenerator) MoveThumbnailToLocal(path string, videoID string) (string, error) {
	return path, nil
}

func (g *fakeTeaserGenerator) MoveToLocal(_ string, videoID string) (string, error) {
	if g.localPath != "" {
		return g.localPath, nil
	}
	return "/tmp/" + videoID + ".mp4", nil
}

type previewFakeDrive struct {
	kind           string
	streamFileID   string
	streamCalls    int
	streamErr      error
	ensureDirCalls int
	uploadCalls    int
}

type generationPreviewDrive struct {
	*previewFakeDrive
	generationErrs      []error
	generationRefreshes []bool
	preferOriginal      bool
}

func (d *generationPreviewDrive) PreferOriginalForGeneration() bool {
	return d.preferOriginal
}

func (d *generationPreviewDrive) GenerationSource(_ context.Context, _ string, forceRefresh bool) (*drives.GenerationSource, error) {
	d.generationRefreshes = append(d.generationRefreshes, forceRefresh)
	if len(d.generationErrs) > 0 {
		err := d.generationErrs[0]
		d.generationErrs = d.generationErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	name := "initial"
	if forceRefresh {
		name = "refreshed"
	}
	return &drives.GenerationSource{Protocol: "file", Link: &drives.StreamLink{URL: "https://hls.example/" + name + ".m3u8"}, RefreshStatuses: []int{403}}, nil
}

func (d *previewFakeDrive) Kind() string {
	if d.kind != "" {
		return d.kind
	}
	return "fake"
}
func (d *previewFakeDrive) ID() string { return "drive-id" }
func (d *previewFakeDrive) Init(context.Context) error {
	return nil
}
func (d *previewFakeDrive) List(context.Context, string) ([]drives.Entry, error) {
	return nil, nil
}
func (d *previewFakeDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *previewFakeDrive) StreamURL(_ context.Context, fileID string) (*drives.StreamLink, error) {
	d.streamCalls++
	d.streamFileID = fileID
	if d.streamErr != nil {
		return nil, d.streamErr
	}
	return &drives.StreamLink{URL: "https://video.example/clip.mp4"}, nil
}
func (d *previewFakeDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	d.uploadCalls++
	return "", drives.ErrNotSupported
}
func (d *previewFakeDrive) EnsureDir(context.Context, string) (string, error) {
	d.ensureDirCalls++
	return "", drives.ErrNotSupported
}
func (d *previewFakeDrive) RootID() string { return "root" }

func TestRejectedRefreshedHLSFallsBackToOriginal(t *testing.T) {
	for _, kind := range []string{"thumbnail", "preview"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			cat, v := seedPreviewTestVideo(t, "hls-rejected-"+kind)
			rejected := errors.New("Server returned 403 Forbidden")
			drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
			var sources []string
			if kind == "thumbnail" {
				gen := &fakeThumbGenerator{generateErrs: []error{rejected, rejected, nil}}
				w := NewThumbnailJob(gen, cat, drv)
				w.Run(ctx, v)
				sources = gen.thumbnailURLs
				if !cooldownUntil(w.Cooldown).IsZero() {
					t.Fatal("HLS failure cooled down healthy original")
				}
			} else {
				gen := &fakeTeaserGenerator{generateErrs: []error{rejected, rejected, nil}}
				w := NewMediaJob(gen, cat, drv)
				w.Run(ctx, v)
				sources = gen.generatedURLs
				if !cooldownUntil(w.Cooldown).IsZero() {
					t.Fatal("HLS failure cooled down healthy original")
				}
			}
			if len(sources) != 3 || sources[2] != "https://video.example/clip.mp4" || drv.streamCalls != 1 {
				t.Fatalf("sources=%v direct=%d", sources, drv.streamCalls)
			}
		})
	}
}

func TestHLS429DoesNotFallBackAndMultiplyRequests(t *testing.T) {
	ctx := context.Background()
	cat, v := seedPreviewTestVideo(t, "hls-limited")
	err := &drives.RateLimitError{Provider: "p115", Err: errors.New("HTTP status=429")}
	drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}}
	gen := &fakeTeaserGenerator{generateErr: err}
	worker := NewMediaJob(gen, cat, drv)
	if got := worker.Run(ctx, v); got != generation.StepPaused || drv.streamCalls != 0 {
		t.Fatalf("explicit limit should pause instead of requesting original: outcome=%v streamCalls=%d", got, drv.streamCalls)
	}
}

func TestOriginalFirstJobsSkipHLSOnSuccessAndFallbackOnFailure(t *testing.T) {
	t.Run("media-direct-success-never-calls-hls", func(t *testing.T) {
		ctx := context.Background()
		cat, v := seedPreviewTestVideo(t, "orig-first-media-ok")
		drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true}
		gen := &fakeTeaserGenerator{}
		worker := NewMediaJob(gen, cat, drv)
		if got := worker.Run(ctx, v); got != generation.StepSettled {
			t.Fatalf("outcome=%v, want settled", got)
		}
		if drv.streamCalls != 1 || len(drv.generationRefreshes) != 0 || len(gen.generatedURLs) != 1 || gen.generatedURLs[0] != "https://video.example/clip.mp4" {
			t.Fatalf("streamCalls=%d hls=%v urls=%v", drv.streamCalls, drv.generationRefreshes, gen.generatedURLs)
		}
	})

	t.Run("media-direct-timeout-falls-back-to-hls", func(t *testing.T) {
		ctx := context.Background()
		cat, v := seedPreviewTestVideo(t, "orig-first-media-fallback")
		drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true}
		budgetErr := fmt.Errorf("only generated 0/4 teaser segments: teaser segment budget exhausted: %w", context.DeadlineExceeded)
		gen := &fakeTeaserGenerator{generateErrs: []error{budgetErr, nil}}
		worker := NewMediaJob(gen, cat, drv)
		if got := worker.Run(ctx, v); got != generation.StepSettled {
			t.Fatalf("outcome=%v, want settled", got)
		}
		if !cooldownUntil(worker.Cooldown).IsZero() {
			t.Fatal("HLS rescue should not trigger cooldown")
		}
		if drv.streamCalls != 1 || len(drv.generationRefreshes) != 1 || len(gen.generatedURLs) != 2 ||
			gen.generatedURLs[0] != "https://video.example/clip.mp4" || gen.generatedURLs[1] != "https://hls.example/initial.m3u8" {
			t.Fatalf("streamCalls=%d hls=%v urls=%v", drv.streamCalls, drv.generationRefreshes, gen.generatedURLs)
		}
	})

	t.Run("thumbnail-direct-failure-falls-back-to-hls", func(t *testing.T) {
		ctx := context.Background()
		cat, v := seedPreviewTestVideo(t, "orig-first-thumb-fallback")
		drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true}
		gen := &fakeThumbGenerator{probeDuration: 42, generateErrs: []error{errors.New("decode failed"), nil}}
		worker := NewThumbnailJob(gen, cat, drv)
		if got := worker.Run(ctx, v); got != generation.StepSettled {
			t.Fatalf("outcome=%v, want settled", got)
		}
		if drv.streamCalls != 1 || len(drv.generationRefreshes) != 1 || len(gen.thumbnailURLs) != 2 ||
			gen.thumbnailURLs[0] != "https://video.example/clip.mp4" || gen.thumbnailURLs[1] != "https://hls.example/initial.m3u8" {
			t.Fatalf("streamCalls=%d hls=%v urls=%v", drv.streamCalls, drv.generationRefreshes, gen.thumbnailURLs)
		}
	})

	t.Run("media-direct-405-pauses-without-hls", func(t *testing.T) {
		ctx := context.Background()
		cat, v := seedPreviewTestVideo(t, "orig-first-media-405")
		drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true}
		gen := &fakeTeaserGenerator{generateErr: errors.New("Server returned 405 Method Not Allowed")}
		worker := NewMediaJob(gen, cat, drv)
		if got := worker.Run(ctx, v); got != generation.StepPaused {
			t.Fatalf("outcome=%v, want paused", got)
		}
		if len(drv.generationRefreshes) != 0 || cooldownUntil(worker.Cooldown).IsZero() {
			t.Fatalf("hls=%v cooldown=%v", drv.generationRefreshes, cooldownUntil(worker.Cooldown))
		}
	})
}

func cooldownUntil(cooldown *tasklimit.Cooldown) time.Time {
	until, _ := cooldown.Until(time.Now())
	return until
}
