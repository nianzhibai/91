package catalog

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestResetMissingLocalThumbnailsAndPreviewsGuardVersions(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	seedTestVideos(t, cat,
		&Video{ID: "local", ThumbnailURL: "/p/thumb/local", PreviewLocal: "/previews/local.mp4", PreviewStatus: "ready", PublishedAt: now},
		&Video{ID: "remote", ThumbnailURL: "https://example.test/remote.jpg", PublishedAt: now},
		&Video{ID: "refreshed", ThumbnailURL: "/p/thumb/refreshed", PreviewLocal: "/previews/old.mp4", PreviewStatus: "ready", PublishedAt: now},
	)

	// Thumbnails: stale snapshot is skipped after concurrent refresh; missing local is reset, deferral lifted, and failure counter cleared.
	_, _ = cat.IncrementThumbnailFailuresForSource(ctx, loadStoredVideo(t, cat, "local"))
	thumbRefs, err := cat.ListCanonicalLocalThumbnailReferences(ctx)
	if err != nil || len(thumbRefs) != 2 {
		t.Fatalf("thumb refs = %+v err=%v", thumbRefs, err)
	}
	_ = cat.UpdateVideoMeta(ctx, "refreshed", VideoMetaPatch{ThumbnailURL: "/p/thumb/refreshed"})
	_ = cat.DeferGeneration(ctx, "local", now.Add(time.Hour))
	thumbRefs = append(thumbRefs, thumbRefs[0]) // duplicate ref must be deduplicated
	if reset, err := cat.ResetMissingLocalThumbnails(ctx, thumbRefs); err != nil || reset != 1 {
		t.Fatalf("ResetMissingLocalThumbnails = %d err=%v, want 1", reset, err)
	}
	if v := loadStoredVideo(t, cat, "local"); v.ThumbnailURL != "" || !v.ThumbnailUpdatedAt.IsZero() {
		t.Fatalf("local thumb not cleared: %+v", v)
	}
	if failures, err := cat.IncrementThumbnailFailuresForSource(ctx, loadStoredVideo(t, cat, "local")); err != nil || failures != 1 {
		t.Fatalf("reset failure baseline = %d err=%v, want 1", failures, err)
	}
	if loadStoredVideo(t, cat, "remote").ThumbnailURL != "https://example.test/remote.jpg" || loadStoredVideo(t, cat, "refreshed").ThumbnailURL != "/p/thumb/refreshed" {
		t.Fatal("remote or refreshed thumbnail was unexpectedly reset")
	}

	// Previews: guards exact ready path/version, lifts deferral on missing preview, keeps refreshed preview.
	prevRefs, err := cat.ListReadyLocalPreviewReferences(ctx)
	if err != nil || len(prevRefs) != 2 {
		t.Fatalf("preview refs = %+v err=%v", prevRefs, err)
	}
	_ = cat.UpdatePreviewForSource(ctx, loadStoredVideo(t, cat, "refreshed"), "/previews/new.mp4", "ready")
	_ = cat.DeferGeneration(ctx, "local", now.Add(time.Hour))
	prevRefs = append(prevRefs, prevRefs[0])
	if reset, err := cat.ResetMissingLocalPreviews(ctx, prevRefs); err != nil || reset != 1 {
		t.Fatalf("ResetMissingLocalPreviews = %d err=%v, want 1", reset, err)
	}
	if v := loadStoredVideo(t, cat, "local"); v.PreviewStatus != "pending" || v.PreviewLocal != "" || !v.PreviewUpdatedAt.IsZero() {
		t.Fatalf("local preview not reset: %+v", v)
	}
	if v := loadStoredVideo(t, cat, "refreshed"); v.PreviewStatus != "ready" || v.PreviewLocal != "/previews/new.mp4" {
		t.Fatalf("refreshed preview altered: %+v", v)
	}
	if due, err := cat.ListDueAssets(ctx, "drive", true, now, 10); err != nil || len(due) == 0 || due[0] != "local" {
		t.Fatalf("due assets after reset = %v err=%v", due, err)
	}
}

func TestAssetRevisionsChangeOnlyWithOwnAsset(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	rev := time.UnixMilli(1_778_863_000_123)
	seedTestVideos(t, cat, &Video{
		ID: "v1", ThumbnailURL: "/p/thumb/v1", PreviewLocal: "/tmp/v1.mp4",
		PreviewStatus: "ready", PreviewUpdatedAt: rev,
	})
	initial := loadStoredVideo(t, cat, "v1")
	if initial.ThumbnailUpdatedAt.IsZero() || !initial.PreviewUpdatedAt.Equal(rev) {
		t.Fatalf("initial revisions: thumb=%v preview=%v", initial.ThumbnailUpdatedAt, initial.PreviewUpdatedAt)
	}

	// Views and likes must not bump thumbnail or preview revisions.
	uid, _ := cat.CreateUser(ctx, "viewer", "hash", "user")
	_, _ = cat.IncrementView(ctx, "v1")
	_, _ = cat.SetUserReaction(ctx, uid, "v1", VideoReactionLike)
	afterMeta := loadStoredVideo(t, cat, "v1")
	if !afterMeta.ThumbnailUpdatedAt.Equal(initial.ThumbnailUpdatedAt) || !afterMeta.PreviewUpdatedAt.Equal(rev) {
		t.Fatalf("metadata update bumped asset revisions: thumb=%v preview=%v", afterMeta.ThumbnailUpdatedAt, afterMeta.PreviewUpdatedAt)
	}

	// Updating thumbnail bumps only thumbnail revision; updating/clearing preview bumps/clears preview revision.
	_ = cat.UpdateVideoMeta(ctx, "v1", VideoMetaPatch{ThumbnailURL: "/p/thumb/v1"})
	if !loadStoredVideo(t, cat, "v1").ThumbnailUpdatedAt.After(initial.ThumbnailUpdatedAt) {
		t.Fatal("thumbnail revision did not advance")
	}
	_ = cat.UpdatePreviewForSource(ctx, loadStoredVideo(t, cat, "v1"), "/tmp/v1-v2.mp4", "ready")
	if !loadStoredVideo(t, cat, "v1").PreviewUpdatedAt.After(rev) {
		t.Fatal("preview revision did not advance")
	}
	_ = cat.ClearGeneratedAssets(ctx, "v1", true, false)
	if !loadStoredVideo(t, cat, "v1").PreviewUpdatedAt.IsZero() {
		t.Fatal("cleared preview revision not zeroed")
	}
}

func TestGeneratedThumbnailNeverReplacesAnotherOwnersCover(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "bare", Size: 100, DurationSeconds: 90},
		&Video{ID: "custom", Size: 100, DurationSeconds: 90, ThumbnailURL: "https://covers.example/c.jpg", ThumbnailSource: ThumbnailCustom},
	)
	bare := loadStoredVideo(t, cat, "bare")
	if !bare.GeneratesThumbnail() {
		t.Fatal("bare video must allow generated thumbnail")
	}
	if err := cat.SaveGeneratedThumbnailForSource(ctx, bare); err != nil {
		t.Fatal(err)
	}
	saved := loadStoredVideo(t, cat, "bare")
	if saved.ThumbnailURL != "/p/thumb/bare" || saved.ThumbnailSource != ThumbnailGenerated || saved.ThumbnailUpdatedAt.IsZero() {
		t.Fatalf("saved generated cover = %+v", saved)
	}
	if err := cat.SaveGeneratedThumbnailForSource(ctx, saved); err != nil {
		t.Fatal(err)
	}
	if !loadStoredVideo(t, cat, "bare").ThumbnailUpdatedAt.After(saved.ThumbnailUpdatedAt) {
		t.Fatal("renewed cover did not advance revision")
	}

	// Stale generation job cannot overwrite custom cover.
	stale := loadStoredVideo(t, cat, "custom")
	stale.ThumbnailURL, stale.ThumbnailSource = "", ""
	if err := cat.SaveGeneratedThumbnailForSource(ctx, stale); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("overwrite custom cover err=%v, want sql.ErrNoRows", err)
	}
	if kept := loadStoredVideo(t, cat, "custom"); kept.ThumbnailURL != "https://covers.example/c.jpg" || kept.ThumbnailSource != ThumbnailCustom {
		t.Fatalf("custom cover overwritten: %+v", kept)
	}
	// ResetContent clears custom cover and owner.
	_ = cat.UpdateVideoMeta(ctx, "custom", VideoMetaPatch{ResetContent: true, Size: 200})
	if reset := loadStoredVideo(t, cat, "custom"); reset.ThumbnailURL != "" || reset.ThumbnailSource != "" {
		t.Fatalf("reset cover = %q/%q", reset.ThumbnailURL, reset.ThumbnailSource)
	}
}

func TestReadyPreviewRecoversFailedAndPendingThumbnails(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "failed-thumb", PreviewStatus: "pending"},
		&Video{ID: "retrying-thumb", PreviewStatus: "pending"},
		&Video{ID: "preview-disabled", PreviewStatus: "disabled"},
		&Video{ID: "preview-skipped", PreviewStatus: "skipped", PreviewLocal: "/old.mp4", PreviewFileID: "old-f"},
		&Video{ID: "preview-ready", PreviewStatus: "ready", PreviewLocal: "/ready.mp4", PreviewFileID: "ready-f"},
	)

	// Ready preview requeues failed thumbnail and resets pending thumbnail retry budget.
	_ = cat.UpdateVideoMeta(ctx, "failed-thumb", VideoMetaPatch{ThumbnailStatus: "failed"})
	_, _ = cat.IncrementThumbnailFailuresForSource(ctx, loadStoredVideo(t, cat, "retrying-thumb"))
	_, _ = cat.IncrementThumbnailFailuresForSource(ctx, loadStoredVideo(t, cat, "retrying-thumb"))
	_ = cat.UpdatePreviewForSource(ctx, loadStoredVideo(t, cat, "failed-thumb"), "/tmp/p1.mp4", "ready")
	_ = cat.UpdatePreviewForSource(ctx, loadStoredVideo(t, cat, "retrying-thumb"), "/tmp/p2.mp4", "ready")

	var status string
	_ = cat.db.QueryRow(`SELECT thumbnail_status FROM videos WHERE id='failed-thumb'`).Scan(&status)
	if status != "pending" {
		t.Fatalf("failed-thumb status after ready preview = %q, want pending", status)
	}
	if failures, err := cat.IncrementThumbnailFailuresForSource(ctx, loadStoredVideo(t, cat, "retrying-thumb")); err != nil || failures != 1 {
		t.Fatalf("refreshed retry count = %d err=%v, want 1", failures, err)
	}

	// requeueInactivePreviews resets disabled/skipped previews while leaving ready untouched.
	if err := cat.requeueInactivePreviews(ctx); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, cat, "preview-disabled"); v.PreviewStatus != "pending" {
		t.Fatalf("disabled preview = %+v", v)
	}
	if v := loadStoredVideo(t, cat, "preview-skipped"); v.PreviewStatus != "pending" || v.PreviewLocal != "" || v.PreviewFileID != "" {
		t.Fatalf("skipped preview = %+v", v)
	}
	if v := loadStoredVideo(t, cat, "preview-ready"); v.PreviewStatus != "ready" || v.PreviewLocal != "/ready.mp4" {
		t.Fatalf("ready preview altered: %+v", v)
	}
}

func TestThumbnailStatusSyncsAcrossUpsertMetaAndOneDriveClear(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	readStatus := func(id string) string {
		var s string
		if err := cat.db.QueryRow(`SELECT thumbnail_status FROM videos WHERE id=?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// UpsertVideo syncs status on insert and ON CONFLICT URL addition, without clearing status on empty URL.
	seedTestVideos(t, cat,
		&Video{ID: "with-url", ThumbnailURL: "/p/thumb/with-url"},
		&Video{ID: "no-url"},
		&Video{ID: "od-vid", DriveID: "OneDrive", ThumbnailURL: "https://westus21-mediap.svc.ms/transform/thumbnail?provider=spo&tempauth=expired"},
	)
	if readStatus("with-url") != "ready" || readStatus("no-url") != "pending" || readStatus("od-vid") != "ready" {
		t.Fatalf("initial statuses = %s/%s/%s", readStatus("with-url"), readStatus("no-url"), readStatus("od-vid"))
	}
	seedTestVideos(t, cat, &Video{ID: "no-url", ThumbnailURL: "https://drive.example/thumb.jpg"})
	if readStatus("no-url") != "ready" {
		t.Fatalf("ON CONFLICT add URL status = %q, want ready", readStatus("no-url"))
	}
	seedTestVideos(t, cat, &Video{ID: "no-url", ThumbnailURL: ""})
	if readStatus("no-url") != "ready" {
		t.Fatalf("ON CONFLICT empty URL changed status to %q", readStatus("no-url"))
	}

	// UpdateVideoMeta infers ready when URL set, but respects explicit status override.
	seedTestVideos(t, cat, &Video{ID: "meta-v"})
	_ = cat.UpdateVideoMeta(ctx, "meta-v", VideoMetaPatch{ThumbnailURL: "/p/thumb/meta-v"})
	if readStatus("meta-v") != "ready" {
		t.Fatalf("meta URL-only status = %q, want ready", readStatus("meta-v"))
	}
	_ = cat.UpdateVideoMeta(ctx, "meta-v", VideoMetaPatch{ThumbnailURL: "/p/thumb/other", ThumbnailStatus: "failed"})
	if readStatus("meta-v") != "failed" {
		t.Fatalf("explicit meta status = %q, want failed", readStatus("meta-v"))
	}

	// clearVolatileOneDriveThumbnails clears URL and resets status to pending.
	if err := cat.clearVolatileOneDriveThumbnails(ctx); err != nil {
		t.Fatal(err)
	}
	if loadStoredVideo(t, cat, "od-vid").ThumbnailURL != "" || readStatus("od-vid") != "pending" {
		t.Fatalf("OneDrive clear left url=%q status=%q", loadStoredVideo(t, cat, "od-vid").ThumbnailURL, readStatus("od-vid"))
	}
}
