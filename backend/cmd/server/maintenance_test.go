package main

import (
	"context"
	"database/sql"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/preview"
)

func contentSignature(durationSeconds int, seed int64, noise int) *mediasig.Signature {
	sig := &mediasig.Signature{Duration: time.Duration(durationSeconds) * time.Second}
	for window, span := range preview.TeaserSourceWindows(float64(durationSeconds)) {
		for i := range 6 {
			at := span.Start + time.Duration(i)*mediasig.SampleInterval
			hash := rand.New(rand.NewSource(seed*1_000_003 + int64(at/time.Second))).Uint64()
			rng := rand.New(rand.NewSource(seed + int64(at)))
			for _, bit := range rng.Perm(64)[:noise] {
				hash ^= 1 << uint(bit)
			}
			sig.Frames = append(sig.Frames, mediasig.Frame{At: at, Window: window, Hash: hash, Informative: true})
		}
	}
	return sig
}

type signedVideo struct {
	video     *catalog.Video
	signature *mediasig.Signature
}

func seedSignedVideos(t *testing.T, cat *catalog.Catalog, localDir string, seeds []signedVideo) {
	t.Helper()
	ctx := context.Background()
	for _, s := range seeds {
		v := s.video
		v.PreviewLocal = filepath.Join(localDir, v.ID+".mp4")
		v.PreviewStatus = "ready"
		v.ThumbnailURL = "/p/thumb/" + v.ID
		writeTestFile(t, v.PreviewLocal, "teaser")
		writeTestFile(t, filepath.Join(localDir, "thumbs", v.ID+".jpg"), "thumb")
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatal(err)
		}
		if s.signature != nil {
			stored, _ := cat.GetVideo(ctx, v.ID)
			if err := cat.CompleteMediaForSource(ctx, stored, s.signature); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCleanupDuplicateVideoAssetsMergesExactAndSignatureChannels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("cross-channel exact and signature merge while previews disabled", func(t *testing.T) {
		localDir := t.TempDir()
		cat, _ := openTestCatalog(t)
		now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
		videos := []*catalog.Video{
			{ID: "exact-loser", DriveID: "a", FileID: "a", Title: "A", Size: 100, DurationSeconds: 300, PublishedAt: now, CreatedAt: now},
			{ID: "exact-winner", DriveID: "b", FileID: "b", Title: "B", Size: 100, DurationSeconds: 300, PublishedAt: now, CreatedAt: now.Add(time.Second)},
			{ID: "sig-winner", DriveID: "c", FileID: "c", Title: "C", Size: 300, DurationSeconds: 300, PublishedAt: now, CreatedAt: now.Add(2 * time.Second)},
			{ID: "other", DriveID: "d", FileID: "d", Title: "D", Size: 250, DurationSeconds: 300, PublishedAt: now, CreatedAt: now.Add(3 * time.Second)},
			{ID: "short-a", DriveID: "d", FileID: "sa", Title: "same", Size: 400, DurationSeconds: 5, PublishedAt: now, CreatedAt: now.Add(4 * time.Second)},
			{ID: "short-b", DriveID: "d", FileID: "sb", Title: "same", Size: 300, DurationSeconds: 5, PublishedAt: now, CreatedAt: now.Add(5 * time.Second)},
			{ID: "cover-a", DriveID: "d", FileID: "ca", Title: "同标题", Size: 100, DurationSeconds: 300, PublishedAt: now, CreatedAt: now.Add(6 * time.Second)},
			{ID: "cover-b", DriveID: "d", FileID: "cb", Title: "同标题", Size: 200, DurationSeconds: 300, PublishedAt: now, CreatedAt: now.Add(7 * time.Second)},
		}
		seedSignedVideos(t, cat, localDir, []signedVideo{
			{videos[0], contentSignature(300, 91, 4)},
			{videos[1], contentSignature(300, 91, 0)},
			{videos[2], contentSignature(300, 91, 0)},
			{videos[3], contentSignature(300, 2, 0)},
			{videos[4], contentSignature(5, 91, 0)},
			{videos[5], contentSignature(5, 91, 0)},
			{videos[6], nil},
			{videos[7], nil},
		})
		for i := range 3 {
			stored, _ := cat.GetVideo(ctx, videos[i].ID)
			fp := "s2:distinct"
			if i < 2 {
				fp = "s2:same-exact"
			}
			if _, err := cat.UpdateVideoFingerprintForSource(ctx, stored, fp, "ready", ""); err != nil {
				t.Fatal(err)
			}
		}

		app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat}
		app.previewGate.Set(false)
		if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
			t.Fatal(err)
		}
		for _, gone := range []string{"exact-loser", "exact-winner"} {
			if _, err := cat.GetVideo(ctx, gone); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s lookup = %v", gone, err)
			}
			if deleted, _ := cat.IsVideoDeleted(ctx, gone); deleted {
				t.Fatalf("%s entered blacklist", gone)
			}
			assertPathExists(t, filepath.Join(localDir, gone+".mp4"), false)
			assertPathExists(t, filepath.Join(localDir, "thumbs", gone+".jpg"), false)
		}
		for _, kept := range []string{"sig-winner", "other", "short-a", "short-b", "cover-a", "cover-b"} {
			if _, err := cat.GetVideo(ctx, kept); err != nil {
				t.Fatalf("%s missing: %v", kept, err)
			}
		}
		assertPathExists(t, filepath.Join(localDir, "sig-winner.mp4"), true)
		if list, err := cat.ListMergedVideos(ctx, catalog.MergedVideoFilter{CanonicalVideoID: "sig-winner"}); err != nil || list.Total != 2 {
			t.Fatalf("merged = %+v err=%v", list, err)
		}
		if jobs, err := cat.ListDuplicateAssetCleanupJobs(ctx, 10); err != nil || len(jobs) != 0 {
			t.Fatalf("jobs = %+v err=%v", jobs, err)
		}
	})

	t.Run("waits for current s2 fingerprints before merging", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		for i, id := range []string{"complete", "truncated"} {
			at := now.Add(time.Duration(i) * time.Second)
			_ = cat.UpsertVideo(ctx, &catalog.Video{
				ID: id, DriveID: "drive", FileID: id, FileName: id + ".mp4", Title: id,
				Size: 1000, SampledSHA256: "legacy", FingerprintStatus: "pending", PublishedAt: at, CreatedAt: at, UpdatedAt: at,
			})
		}
		app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: t.TempDir()}}, cat: cat}
		if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"complete", "truncated"} {
			if _, err := cat.GetVideo(ctx, id); err != nil {
				t.Fatalf("%s merged on legacy fingerprint: %v", id, err)
			}
		}
		for _, id := range []string{"complete", "truncated"} {
			stored, _ := cat.GetVideo(ctx, id)
			_, _ = cat.UpdateVideoFingerprintForSource(ctx, stored, "s2:same", "ready", "")
		}
		if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
			t.Fatal(err)
		}
		if merged, err := cat.GetMergedVideo(ctx, "truncated"); err != nil || merged.CanonicalVideoID != "complete" {
			t.Fatalf("merge = %+v err=%v", merged, err)
		}
	})
}

func TestCleanupDuplicateVideoAssetsPublishesAndRespectsDismissedReviews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	localDir := t.TempDir()
	cat, _ := openTestCatalog(t)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	partial := contentSignature(600, 1, 0)
	other := contentSignature(600, 2, 0)
	for i := range partial.Frames {
		if partial.Frames[i].Window >= 2 {
			partial.Frames[i] = other.Frames[i]
		}
	}
	seedSignedVideos(t, cat, localDir, []signedVideo{
		{&catalog.Video{ID: "video-a", DriveID: "115", FileID: "a", Title: "a", Size: 200, DurationSeconds: 600, PublishedAt: now, CreatedAt: now}, contentSignature(600, 1, 0)},
		{&catalog.Video{ID: "video-b", DriveID: "115", FileID: "b", Title: "b", Size: 100, DurationSeconds: 600, PublishedAt: now, CreatedAt: now.Add(time.Second)}, partial},
	})
	app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat}
	if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
		t.Fatal(err)
	}
	if reviews, err := cat.ListDuplicateReviews(ctx, 1, 10); err != nil || reviews.Total != 1 || reviews.Items[0].Left.ID != "video-a" || reviews.Items[0].Right.ID != "video-b" {
		t.Fatalf("reviews = %+v err=%v", reviews, err)
	}
	if err := cat.DismissDuplicateReview(ctx, "video-a", "video-b"); err != nil {
		t.Fatal(err)
	}
	if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
		t.Fatal(err)
	}
	if reviews, _ := cat.ListDuplicateReviews(ctx, 1, 10); reviews.Total != 0 {
		t.Fatalf("dismissed review returned: %+v", reviews)
	}
	for _, id := range []string{"video-a", "video-b"} {
		if _, err := cat.GetVideo(ctx, id); err != nil {
			t.Fatalf("%s missing: %v", id, err)
		}
	}
}

func TestNormalizeLegacyThumbnailFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("converts png marks migration skips second pass and does not reconcile assets", func(t *testing.T) {
		previewDir := filepath.Join(t.TempDir(), "previews")
		thumbPath := filepath.Join(previewDir, "thumbs", "legacy.jpg")
		if err := os.MkdirAll(filepath.Dir(thumbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(thumbPath)
		if err != nil {
			t.Fatal(err)
		}
		frame := image.NewRGBA(image.Rect(0, 0, 16, 16))
		frame.SetRGBA(0, 0, color.RGBA{R: 20, G: 140, B: 220, A: 255})
		if err := png.Encode(f, frame); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		cat, _ := openTestCatalog(t)
		now := time.Now()
		_ = cat.UpsertVideo(ctx, &catalog.Video{
			ID: "missing-assets", DriveID: "d", FileID: "f", Title: "Missing",
			ThumbnailURL: "/p/thumb/missing-assets", PreviewLocal: filepath.Join(previewDir, "missing.mp4"), PreviewStatus: "ready",
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		})
		app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
		app.runStartupThumbnailNormalization(ctx)

		norm, err := os.Open(thumbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, decErr := jpeg.Decode(norm)
		_ = norm.Close()
		if decErr != nil {
			t.Fatalf("normalized file is not JPEG: %v", decErr)
		}
		if marker, err := cat.GetSetting(ctx, thumbnailJPEGNormalizationSetting, ""); err != nil || marker != "1" {
			t.Fatalf("marker = %q err=%v", marker, err)
		}
		// Startup normalization must not touch missing generated assets.
		if v, _ := cat.GetVideo(ctx, "missing-assets"); v.ThumbnailURL == "" || v.PreviewStatus != "ready" {
			t.Fatalf("startup normalization reconciled assets: %+v", v)
		}
		writeTestFile(t, thumbPath, "skipped-by-marker")
		if second, err := app.normalizeLegacyThumbnailFiles(ctx); err != nil || second.Scanned != 0 {
			t.Fatalf("second pass = %+v err=%v", second, err)
		}
	})

	t.Run("failure does not set marker", func(t *testing.T) {
		previewDir := filepath.Join(t.TempDir(), "previews")
		writeTestFile(t, filepath.Join(previewDir, "thumbs", "invalid.jpg"), "not-an-image")
		cat, _ := openTestCatalog(t)
		app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
		if stats, err := app.normalizeLegacyThumbnailFiles(ctx); err == nil || stats.Failed != 1 {
			t.Fatalf("stats=%+v err=%v", stats, err)
		}
		if marker, err := cat.GetSetting(ctx, thumbnailJPEGNormalizationSetting, ""); err != nil || marker != "" {
			t.Fatalf("marker set on failure: %q err=%v", marker, err)
		}
	})
}

func TestReconcileLocalGeneratedAssets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	previewDir := filepath.Join(root, "previews")
	presentPreview := filepath.Join(previewDir, "present.mp4")
	zeroPreview := filepath.Join(previewDir, "zero.mp4")
	writeTestFile(t, filepath.Join(previewDir, "thumbs", "present.jpg"), "jpeg")
	writeTestFile(t, presentPreview, "preview")
	writeTestFile(t, zeroPreview, "")

	cat, _ := openTestCatalog(t)
	seedGenerationDrive(t, cat, "drive-id")
	now := time.Now()
	for _, v := range []*catalog.Video{
		{ID: "present", DriveID: "drive-id", FileID: "p", ThumbnailURL: "/p/thumb/present", PreviewLocal: presentPreview, PreviewStatus: "ready"},
		{ID: "missing-both", DriveID: "drive-id", FileID: "m", DurationSeconds: 30, ThumbnailURL: "/p/thumb/missing-both", PreviewLocal: filepath.Join(previewDir, "missing.mp4"), PreviewStatus: "ready"},
		{ID: "zero-preview", DriveID: "drive-id", FileID: "z", ThumbnailURL: "https://example.test/remote.jpg", PreviewLocal: zeroPreview, PreviewStatus: "ready"},
		{ID: "outside-preview", DriveID: "drive-id", FileID: "o", PreviewLocal: filepath.Join(root, "outside.mp4"), PreviewStatus: "ready"},
		{ID: "already-pending", DriveID: "drive-id", FileID: "ap", PreviewStatus: "pending"},
	} {
		v.Title, v.PublishedAt, v.CreatedAt, v.UpdatedAt = v.ID, now, now, now
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatal(err)
		}
		markMediaDone(t, cat, v.ID)
	}

	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
	release, err := app.generationLimiter().Acquire(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	gen := &serverFakeTeaserGenerator{}
	runner := startPausedTestGeneration(t, runCtx, app, &serverFakeDrive{}, gen, gen)

	resets, err := app.reconcileLocalGeneratedAssets(ctx)
	if err != nil || resets != 4 {
		t.Fatalf("resets = %d err=%v, want 4 (1 thumb + 3 invalid previews)", resets, err)
	}
	if runner.Status().Paused {
		t.Fatal("reconciliation did not wake paused runner")
	}
	if v, _ := cat.GetVideo(ctx, "present"); v.ThumbnailURL != "/p/thumb/present" || v.PreviewStatus != "ready" {
		t.Fatalf("present altered: %+v", v)
	}
	if v, _ := cat.GetVideo(ctx, "zero-preview"); v.ThumbnailURL != "https://example.test/remote.jpg" || v.PreviewStatus != "pending" {
		t.Fatalf("zero-preview = %+v", v)
	}
	for _, id := range []string{"missing-both", "outside-preview"} {
		if v, _ := cat.GetVideo(ctx, id); v.PreviewStatus != "pending" || v.PreviewLocal != "" {
			t.Fatalf("%s not reset: %+v", id, v)
		}
	}
	if v, _ := cat.GetVideo(ctx, "missing-both"); v.ThumbnailURL != "" {
		t.Fatalf("missing thumb not reset: %+v", v)
	}
	if second, err := app.reconcileLocalGeneratedAssets(ctx); err != nil || second != 0 {
		t.Fatalf("second reconciliation = %d err=%v", second, err)
	}
}

func TestRunTagRetagRefreshesAndCleansStaleAutoTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	now := time.Now()
	_ = cat.UpsertVideo(ctx, &catalog.Video{
		ID: "retag-video", DriveID: "drive", FileID: "f", FileName: "retag.mp4",
		Title: "matching-keyword clip", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	})
	_, _ = cat.EnsureTag(ctx, "matching-keyword", "user")
	_, _ = cat.EnsureTag(ctx, "stale-label", "user")
	_, _ = cat.AddVideoTagAssignments(ctx, "retag-video", []catalog.TagAssignment{{Label: "stale-label", Source: "auto", Evidence: "old"}})

	app := &App{cat: cat, cfg: &config.Config{}}
	if !app.beginTagJob("retag") {
		t.Fatal("beginTagJob rejected")
	}
	app.runTagRetag(ctx)

	if st := app.tagJobStatus(); st.State != "completed" || st.Running || st.Processed != 1 {
		t.Fatalf("status = %+v", st)
	}
	if v, err := cat.GetVideo(ctx, "retag-video"); err != nil || len(v.Tags) != 1 || v.Tags[0] != "matching-keyword" {
		t.Fatalf("tags = %+v err=%v", v, err)
	}
	tags, _ := cat.ListTags(ctx)
	found := false
	for _, tag := range tags {
		if tag.Label == "stale-label" {
			found = true
		}
	}
	if !found {
		t.Fatal("user tag definition stale-label was removed")
	}
}

func TestTelegramSourceCleanupRunsWithoutUploadTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	cfgPath := filepath.Join(root, "config.yaml")
	writeTestFile(t, cfgPath, "telegram:\n  enabled: false\n  upload_drive_id: \"\"\n")
	manager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	v := &catalog.Video{ID: "video", DriveID: "local-upload", FileID: "already-deleted.mp4", Title: "video", Size: 5}
	_ = cat.UpsertVideo(ctx, v)
	if err := cat.MigrateTelegramVideoToDrive(ctx, v.ID, catalog.VideoDriveMigration{
		SourceDriveID: v.DriveID, SourceFileID: v.FileID, DriveID: "cloud", FileID: "remote",
	}, catalog.TelegramUploadCleanup{
		VideoID: v.ID, SourceDriveID: v.DriveID, SourceFileID: v.FileID, Size: 5, ModTimeNS: 123, FileIdentity: "gone",
	}); err != nil {
		t.Fatal(err)
	}
	app := &App{cat: cat, configManager: manager, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: filepath.Join(root, "previews")}}}
	if err := app.runTelegramUploadMigration(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs, err := cat.ListTelegramUploadCleanups(ctx, "", 100); err != nil || len(jobs) != 0 {
		t.Fatalf("cleanup depended on upload target: %+v err=%v", jobs, err)
	}
}
