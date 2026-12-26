package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func sampleMediaSignature() *mediasig.Signature {
	return &mediasig.Signature{Duration: 90 * time.Second, Frames: []mediasig.Frame{
		{At: 13500 * time.Millisecond, Window: 0, Hash: 0x0123_4567_89ab_cdef, Informative: true},
		{At: 14 * time.Second, Window: 0, Hash: 0xfedc_ba98_7654_3210},
	}}
}

func needsDurationStep(s GenerationSteps) bool    { return s.Duration }
func needsMediaStep(s GenerationSteps) bool       { return s.Media }
func needsThumbnailStep(s GenerationSteps) bool   { return s.Thumbnail }
func needsFingerprintStep(s GenerationSteps) bool { return s.Fingerprint }

func TestGenerationWorkSelectionSplitsLanesAndRespectsPreviewsToggle(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.Now().Add(-time.Hour)
	for i, id := range []string{
		"settled", "fingerprint", "unknown-size", "media", "thumbnail",
		"failed-thumb", "duration-only", "unsampled-media", "duplicate", "hidden", "teaser-only",
	} {
		seedSettled(t, cat, id, "drive", base.Add(time.Duration(i)*time.Minute))
	}
	seedSettled(t, cat, "other-drive", "other", base)
	execSQL(t, cat,
		`UPDATE videos SET sampled_sha256 = '', fingerprint_status = 'pending' WHERE id IN ('fingerprint', 'unknown-size', 'unsampled-media', 'duplicate', 'hidden', 'other-drive')`,
		`UPDATE videos SET size_bytes = 0 WHERE id = 'unknown-size'`,
		`UPDATE videos SET media_status = 'pending' WHERE id IN ('media', 'unsampled-media', 'duplicate', 'hidden', 'other-drive')`,
		`UPDATE videos SET thumbnail_url = '', thumbnail_status = 'pending' WHERE id IN ('thumbnail', 'duplicate')`,
		`UPDATE videos SET thumbnail_url = '', thumbnail_status = 'failed', duration_seconds = 0 WHERE id = 'failed-thumb'`,
		`UPDATE videos SET duration_seconds = 0 WHERE id IN ('duration-only', 'duplicate')`,
		`UPDATE videos SET preview_status = 'pending' WHERE id = 'teaser-only'`,
		`UPDATE videos SET is_canonical = 0 WHERE id = 'duplicate'`,
		`UPDATE videos SET hidden = 1 WHERE id = 'hidden'`,
	)

	// Per-video GenerationWork selection across visibility, canonical, and unknown-size boundaries.
	for id, want := range map[string]GenerationSteps{
		"settled":         {},
		"fingerprint":     {Fingerprint: true},
		"unknown-size":    {},
		"media":           {Media: true},
		"thumbnail":       {Thumbnail: true},
		"failed-thumb":    {Duration: true},
		"duration-only":   {Duration: true},
		"unsampled-media": {Fingerprint: true, Media: true},
		"duplicate":       {Fingerprint: true},
		"hidden":          {},
	} {
		if _, steps, err := cat.GenerationWork(ctx, id, true); err != nil || steps != want {
			t.Fatalf("%s steps = %+v err=%v, want %+v", id, steps, err, want)
		}
	}

	// Fingerprint lane includes non-canonical duplicates; asset lane excludes unsampled media and respects previews toggle.
	fps, err := cat.ListDueFingerprints(ctx, "drive", time.Now(), 20)
	if err != nil || !slices.Equal(fps, []string{"fingerprint", "unsampled-media", "duplicate"}) {
		t.Fatalf("due fingerprints = %v err=%v", fps, err)
	}
	assetsOff, err := cat.ListDueAssets(ctx, "drive", false, time.Now(), 20)
	if err != nil || slices.Contains(assetsOff, "teaser-only") || slices.Contains(assetsOff, "unsampled-media") {
		t.Fatalf("due assets (previews off) = %v err=%v", assetsOff, err)
	}
	assetsOn, err := cat.ListDueAssets(ctx, "drive", true, time.Now(), 20)
	if err != nil || !slices.Contains(assetsOn, "teaser-only") {
		t.Fatalf("due assets (previews on) = %v err=%v", assetsOn, err)
	}

	// Thumbnail step excludes duration-only work; duration step selects pending + failed-thumb; Cover count deduplicates both.
	if thumbs := dueStepIDs(t, cat, "drive", true, needsThumbnailStep); !slices.Equal(thumbs, []string{"thumbnail"}) {
		t.Fatalf("thumbnail step = %v, want [thumbnail]", thumbs)
	}
	if durs := dueStepIDs(t, cat, "drive", true, needsDurationStep); !slices.Equal(durs, []string{"failed-thumb", "duration-only"}) {
		t.Fatalf("duration step = %v, want [failed-thumb duration-only]", durs)
	}
	// Make thumbnail also lack duration to verify CountDueGeneration counts each cover once.
	execSQL(t, cat, `UPDATE videos SET duration_seconds = 0 WHERE id = 'thumbnail'`)
	counts, err := cat.CountDueGeneration(ctx, "drive", true, time.Now())
	if err != nil || counts.Thumbnails != 1 || counts.Durations != 3 || counts.Covers != 3 {
		t.Fatalf("counts = %+v err=%v", counts, err)
	}
}

func TestGenerationWorkMediaStepMatchesMediaWants(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	created := time.Now()
	cases := []struct {
		name     string
		video    Video
		previews bool
		want     MediaWants
	}{
		{"new with previews", Video{DurationSeconds: 90, PreviewStatus: "pending", MediaStatus: "pending"}, true, MediaWants{Teaser: true, Signature: true}},
		{"new without previews", Video{DurationSeconds: 90, PreviewStatus: "pending", MediaStatus: "pending"}, false, MediaWants{Signature: true}},
		{"short with previews", Video{DurationSeconds: 5, PreviewStatus: "pending", MediaStatus: "pending"}, true, MediaWants{Teaser: true}},
		{"short without previews", Video{DurationSeconds: 5, PreviewStatus: "pending", MediaStatus: "pending"}, false, MediaWants{}},
		{"renewal keeps teaser fresh", Video{DurationSeconds: 90, PreviewStatus: "ready", PreviewLocal: "a.mp4", MediaStatus: "pending"}, true, MediaWants{Teaser: true, Signature: true}},
		{"teaser enabled later", Video{DurationSeconds: 90, PreviewStatus: "pending", MediaStatus: "ready"}, true, MediaWants{Teaser: true}},
		{"settled", Video{DurationSeconds: 90, PreviewStatus: "ready", PreviewLocal: "a.mp4", MediaStatus: "ready"}, true, MediaWants{}},
		{"failed", Video{DurationSeconds: 90, PreviewStatus: "failed", MediaStatus: "failed"}, true, MediaWants{}},
		{"stale without promotion", Video{DurationSeconds: 90, PreviewStatus: "ready", PreviewLocal: "a.mp4", MediaStatus: "stale"}, true, MediaWants{}},
		{"hidden", Video{Hidden: true, DurationSeconds: 90, PreviewStatus: "pending", MediaStatus: "pending"}, true, MediaWants{}},
	}
	for i, tc := range cases {
		if got := tc.video.MediaWants(tc.previews); got != tc.want {
			t.Errorf("%s: MediaWants = %+v, want %+v", tc.name, got, tc.want)
		}
		id := "mw-" + string(rune('a'+i))
		seedSettled(t, cat, id, "drive", created)
		if _, err := cat.db.Exec(`UPDATE videos SET media_status=?, preview_status=?, preview_local=?, duration_seconds=?, hidden=? WHERE id=?`,
			tc.video.MediaStatus, tc.video.PreviewStatus, tc.video.PreviewLocal, tc.video.DurationSeconds, tc.video.Hidden, id); err != nil {
			t.Fatal(err)
		}
		if v, steps, err := cat.GenerationWork(ctx, id, tc.previews); err != nil || steps.Media != v.MediaWants(tc.previews).Any() {
			t.Fatalf("%s: GenerationWork.Media=%v vs MediaWants=%v err=%v", tc.name, steps.Media, v.MediaWants(tc.previews).Any(), err)
		}
	}
}

func TestDeferGenerationAndLiftPreviewDeferrals(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	seedSettled(t, cat, "video", "drive", now)
	seedSettled(t, cat, "teaser", "drive", now)
	execSQL(t, cat,
		`UPDATE videos SET duration_seconds = 0, media_status = 'failed' WHERE id = 'video'`,
		`UPDATE videos SET preview_status = 'pending' WHERE id = 'teaser'`,
	)
	isDue := func(at time.Time, id string) bool {
		return slices.Contains(listDueWork(t, cat, "drive", true, at), id)
	}

	// Defer holds until deadline and is lifted by ResetFailedGeneration, RequestMediaRenewal, PromoteStaleMedia, or source change.
	_ = cat.DeferGeneration(ctx, "video", now.Add(time.Hour))
	if isDue(now, "video") || !isDue(now.Add(2*time.Hour), "video") {
		t.Fatal("deferral did not hold until deadline")
	}
	_, _ = cat.ResetFailedGeneration(ctx, "drive")
	if !isDue(now, "video") {
		t.Fatal("ResetFailedGeneration did not lift deferral")
	}
	_ = cat.DeferGeneration(ctx, "video", now.Add(time.Hour))
	_ = cat.RequestMediaRenewal(ctx, []string{"video"})
	if !isDue(now, "video") {
		t.Fatal("RequestMediaRenewal did not lift deferral")
	}
	_ = cat.DeferGeneration(ctx, "video", now.Add(time.Hour))
	execSQL(t, cat, `UPDATE videos SET media_status = 'stale' WHERE id = 'video'`)
	if promoted, err := cat.PromoteStaleMedia(ctx, 10); err != nil || len(promoted) != 1 || !isDue(now, "video") {
		t.Fatalf("PromoteStaleMedia did not lift deferral: promoted=%d err=%v", len(promoted), err)
	}
	for _, patch := range []VideoMetaPatch{
		{VerifyContent: true, SourceModTime: "t2"},
		{ResetContent: true, Size: 2000},
	} {
		_ = cat.DeferGeneration(ctx, "video", now.Add(time.Hour))
		_ = cat.UpdateVideoMeta(ctx, "video", patch)
		if !isDue(now, "video") {
			t.Fatalf("patch %+v did not lift deferral", patch)
		}
	}

	// LiftPreviewDeferrals lifts only preview-pending videos and leaves other deferred work alone.
	execSQL(t, cat, `UPDATE videos SET preview_status = 'ready', media_status = 'ready' WHERE id = 'video'`)
	_ = cat.DeferGeneration(ctx, "video", now.Add(time.Hour))
	_ = cat.DeferGeneration(ctx, "teaser", now.Add(time.Hour))
	if lifted, err := cat.LiftPreviewDeferrals(ctx); err != nil || lifted != 1 {
		t.Fatalf("LiftPreviewDeferrals = %d err=%v, want 1", lifted, err)
	}
	if ids := listDueWork(t, cat, "drive", true, now); !slices.Equal(ids, []string{"teaser"}) {
		t.Fatalf("due after LiftPreviewDeferrals = %v, want [teaser]", ids)
	}
}

func TestResetFailedGenerationSelectsEligibleWorkAndRollsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	seedFailed := func(t *testing.T, cat *Catalog, id, driveID string) {
		seedTestVideos(t, cat, &Video{ID: id, DriveID: driveID, FileID: id, Size: 123, PreviewStatus: "failed", FingerprintStatus: "failed", FingerprintError: "old err"})
		execSQL(t, cat, `UPDATE videos SET thumbnail_status = 'failed', thumbnail_failures = 3 WHERE id = '`+id+`'`)
	}

	cat, _ := openTestCatalog(t)
	for _, id := range []string{"failed", "ready", "hidden", "disabled", "duplicate", "probe", "unknown-size"} {
		seedFailed(t, cat, id, "drive")
	}
	seedFailed(t, cat, "other", "other-drive")
	execSQL(t, cat,
		`UPDATE videos SET thumbnail_status='ready', preview_status='ready', fingerprint_status='ready', thumbnail_url='/p/thumb/ready', thumbnail_updated_at=123, preview_local='/r.mp4', preview_updated_at=456, sampled_sha256='s2:r', duration_seconds=30 WHERE id='ready'`,
		`UPDATE videos SET hidden = 1 WHERE id = 'hidden'`,
		`UPDATE videos SET thumbnail_status='skipped', preview_status='disabled', sampled_sha256='s2:e' WHERE id='disabled'`,
		`UPDATE videos SET thumbnail_url='/p/thumb/probe', thumbnail_updated_at=789, thumbnail_status='ready' WHERE id='probe'`,
		`UPDATE videos SET size_bytes = 0 WHERE id = 'unknown-size'`,
		`UPDATE videos SET is_canonical = 0 WHERE id = 'duplicate'`,
	)

	counts, err := cat.ResetFailedGeneration(ctx, "drive")
	if err != nil || counts != (GenerationRetryCounts{Thumbnails: 2, Previews: 3, Fingerprints: 3}) {
		t.Fatalf("counts = %+v err=%v", counts, err)
	}
	for id, want := range map[string][3]string{
		"failed":       {"pending", "pending", "pending"},
		"ready":        {"ready", "ready", "ready"},
		"hidden":       {"failed", "failed", "failed"},
		"other":        {"failed", "failed", "failed"},
		"disabled":     {"skipped", "disabled", "failed"},
		"duplicate":    {"failed", "failed", "pending"},
		"probe":        {"ready", "pending", "pending"},
		"unknown-size": {"pending", "pending", "failed"},
	} {
		var got [3]string
		_ = cat.db.QueryRow(`SELECT thumbnail_status, preview_status, fingerprint_status FROM videos WHERE id=?`, id).Scan(&got[0], &got[1], &got[2])
		if got != want {
			t.Fatalf("%s states = %v, want %v", id, got, want)
		}
	}
	if loadStoredVideo(t, cat, "failed").FingerprintError != "" || loadStoredVideo(t, cat, "probe").ThumbnailUpdatedAt.UnixMilli() != 789 {
		t.Fatal("reset failed to clear error or altered existing probe thumbnail")
	}

	// Rollback on DB error and context cancellation.
	for _, canceled := range []bool{false, true} {
		c, _ := openTestCatalog(t)
		seedFailed(t, c, "failed", "drive")
		rctx, cancel := context.WithCancel(ctx)
		if canceled {
			cancel()
		} else {
			defer cancel()
			execSQL(t, c, `CREATE TRIGGER rej_retry BEFORE UPDATE OF preview_status ON videos BEGIN SELECT RAISE(ABORT, 'fail'); END`)
		}
		if got, err := c.ResetFailedGeneration(rctx, "drive"); err == nil || got != (GenerationRetryCounts{}) || (canceled && !errors.Is(err, context.Canceled)) {
			t.Fatalf("rollback (canceled=%v): counts=%+v err=%v", canceled, got, err)
		}
		var unchanged int
		if err := c.db.QueryRow(`SELECT COUNT(*) FROM videos WHERE id='failed' AND thumbnail_status='failed' AND thumbnail_failures=3 AND preview_status='failed' AND fingerprint_status='failed'`).Scan(&unchanged); err != nil || unchanged != 1 {
			t.Fatalf("failed reset partially mutated row: %d err=%v", unchanged, err)
		}
	}
}

func TestMediaJobLifecycleAndOutdatedSignatures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "media.db")
	cat := openTestCatalogAt(t, path)
	seedTestVideos(t, cat,
		&Video{ID: "signed", Size: 100, DurationSeconds: 90},
		&Video{ID: "failing", Size: 100, DurationSeconds: 90},
		&Video{ID: "short", Size: 100, DurationSeconds: 5},
		&Video{ID: "old-sig", Size: 100, DurationSeconds: 90},
	)
	ids := dueStepIDs(t, cat, "drive", false, needsMediaStep)
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"failing", "old-sig", "signed"}) {
		t.Fatalf("due media without previews = %v", ids)
	}

	signed := loadStoredVideo(t, cat, "signed")
	_ = cat.CompleteMediaForSource(ctx, signed, sampleMediaSignature())
	_ = cat.MarkMediaFailedForSource(ctx, loadStoredVideo(t, cat, "failing"))
	_ = cat.CompleteMediaForSource(ctx, loadStoredVideo(t, cat, "short"), nil)
	execSQL(t, cat, `UPDATE videos SET content_signature = x'00ff', media_status = 'ready' WHERE id = 'old-sig'`)

	// Valid signature loads cleanly; outdated binary format is ignored.
	loaded, err := cat.LoadVideoSignatures(ctx, []string{"signed", "failing", "short", "old-sig", "unknown"})
	if err != nil || len(loaded) != 1 || loaded["signed"].Frames[0] != sampleMediaSignature().Frames[0] {
		t.Fatalf("loaded signatures = %+v err=%v", loaded, err)
	}
	// Stale source write is rejected.
	stale := *signed
	stale.Size = 99
	if err := cat.CompleteMediaForSource(ctx, &stale, sampleMediaSignature()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale CompleteMediaForSource err = %v, want sql.ErrNoRows", err)
	}
	// Outdated signatures become stale on reopen, while tiny videos stay ready.
	_ = cat.Close()
	reopened := openTestCatalogAt(t, path)
	if loadStoredVideo(t, reopened, "old-sig").MediaStatus != "stale" || loadStoredVideo(t, reopened, "short").MediaStatus != "ready" {
		t.Fatalf("reopen media statuses: old-sig=%q short=%q", loadStoredVideo(t, reopened, "old-sig").MediaStatus, loadStoredVideo(t, reopened, "short").MediaStatus)
	}
	// ResetContent invalidates stored signature.
	_ = reopened.UpdateVideoMeta(ctx, "signed", VideoMetaPatch{ResetContent: true, Size: 200})
	if loaded, _ := reopened.LoadVideoSignatures(ctx, []string{"signed"}); len(loaded) != 0 {
		t.Fatalf("signature survived content reset: %+v", loaded)
	}
}

func TestStaleMediaPromotionBatchAndPartialPriority(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "first", Size: 100, DurationSeconds: 90},
		&Video{ID: "second", Size: 100, DurationSeconds: 90},
		&Video{ID: "partial", Size: 100, DurationSeconds: 90},
	)
	execSQL(t, cat, `UPDATE videos SET media_status = 'stale', created_at = CASE id WHEN 'first' THEN 1 WHEN 'second' THEN 2 ELSE 3 END`)
	if ids := dueStepIDs(t, cat, "drive", false, needsMediaStep); len(ids) != 0 {
		t.Fatalf("stale videos listed as due: %v", ids)
	}
	// Partial signature reread takes priority over older stale videos.
	if err := cat.CompletePartialMediaForSource(ctx, loadStoredVideo(t, cat, "partial"), sampleMediaSignature()); err != nil {
		t.Fatal(err)
	}
	promoted, err := cat.PromoteStaleMedia(ctx, 2)
	if err != nil || len(promoted) != 2 || promoted[0].ID != "partial" || promoted[1].ID != "first" || promoted[0].MediaStatus != "pending" {
		t.Fatalf("promoted = %+v err=%v, want [partial first]", promoted, err)
	}
	if ids := dueStepIDs(t, cat, "drive", false, needsMediaStep); !reflect.DeepEqual(ids, []string{"first", "partial"}) && !reflect.DeepEqual(ids, []string{"partial", "first"}) {
		t.Fatalf("due after promote = %v", ids)
	}
}
