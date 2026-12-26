package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/driveevents"
)

func TestUpsertDriveRootDefaultsAndSettingsPreservation(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)

	// RootID defaults by kind and ignores custom root for localstorage/scriptcrawler.
	for _, tc := range []struct {
		id, kind, inputRoot, wantRoot string
	}{
		{"p115-custom", "p115", "root-folder", "root-folder"},
		{"p115", "p115", "", "0"},
		{"pikpak", "pikpak", "", ""},
		{"guangyapan", "guangyapan", "", ""},
		{"onedrive", "onedrive", "", "root"},
		{"googledrive", "googledrive", "", "root"},
		{"webdav", "webdav", "", "/"},
		{"yun139", "yun139", "", "/"},
		{"localstorage", "localstorage", "manual-root", "/"},
		{"scriptcrawler", "scriptcrawler", "manual-root", "/"},
	} {
		if err := cat.UpsertDrive(ctx, &Drive{
			ID: tc.id, Kind: tc.kind, Name: tc.kind, RootID: tc.inputRoot, ScanRootID: "ignored",
		}); err != nil {
			t.Fatalf("upsert %s: %v", tc.id, err)
		}
		got, err := cat.GetDrive(ctx, tc.id)
		if err != nil || got.RootID != tc.wantRoot || got.ScanRootID != tc.wantRoot {
			t.Fatalf("%s root/scanRoot = %q/%q err=%v, want %q", tc.id, got.RootID, got.ScanRootID, err, tc.wantRoot)
		}
	}

	// UpsertDrivePreservingSkipDirIDs retains concurrent skip-dir updates.
	if err := cat.UpsertDrive(ctx, &Drive{ID: "skip-d", Kind: "p115", Name: "Old", RootID: "root", SkipDirIDs: []string{"old"}}); err != nil {
		t.Fatal(err)
	}
	if err := cat.SetDriveSkipDirIDs(ctx, "skip-d", []string{"latest"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertDrivePreservingSkipDirIDs(ctx, &Drive{ID: "skip-d", Kind: "p115", Name: "New", RootID: "root", SkipDirIDs: []string{"stale"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := cat.GetDrive(ctx, "skip-d"); got.Name != "New" || !slices.Equal(got.SkipDirIDs, []string{"latest"}) {
		t.Fatalf("preserving skip dirs got %+v", got)
	}

	// UpsertDriveWithOptions(PatchCredentials: true) keeps stored credentials on empty patch.
	if err := cat.UpsertDrive(ctx, &Drive{ID: "cred-d", Kind: "onedrive", Name: "Old", RootID: "root", Credentials: map[string]string{"refresh_token": "keep"}}); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertDriveWithOptions(ctx, &Drive{ID: "cred-d", Kind: "onedrive", Name: "New", RootID: "root", Credentials: map[string]string{}}, DriveUpsertOptions{PatchCredentials: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := cat.GetDrive(ctx, "cred-d"); got.Name != "New" || got.Credentials["refresh_token"] != "keep" {
		t.Fatalf("partial credential upsert got %+v", got)
	}
}

func TestPatchDriveCredentialsMergesAndGuardsIfMatch(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)

	// PatchDriveCredentials merges tokens without clobbering concurrent settings,
	// and UpsertDrivePatchingCredentials preserves latest runtime tokens.
	if err := cat.UpsertDrive(ctx, &Drive{
		ID: "pikpak-main", Kind: "pikpak", Name: "PikPak", Status: "ok", SkipDirIDs: []string{"old-skip"},
		Credentials: map[string]string{"username": "old-user", "password": "pw", "access_token": "old-a", "refresh_token": "old-r"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cat.SetDriveSkipDirIDs(ctx, "pikpak-main", []string{"keep-dir"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.PatchDriveCredentials(ctx, "pikpak-main", map[string]string{"access_token": "new-a", "refresh_token": "new-r"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertDrivePatchingCredentials(ctx, &Drive{
		ID: "pikpak-main", Kind: "pikpak", Name: "Renamed", Credentials: map[string]string{"username": "new-user"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := cat.GetDrive(ctx, "pikpak-main")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.Credentials["username"] != "new-user" || got.Credentials["password"] != "pw" ||
		got.Credentials["access_token"] != "new-a" || got.Credentials["refresh_token"] != "new-r" {
		t.Fatalf("patched credentials = %+v", got)
	}

	// PatchDriveCredentialsIfMatch rejects stale token or replaced provider kind.
	if err := cat.UpsertDrive(ctx, &Drive{ID: "od", Kind: "onedrive", Name: "OD", RootID: "root", Credentials: map[string]string{"refresh_token": "r1"}}); err != nil {
		t.Fatal(err)
	}
	if applied, err := cat.PatchDriveCredentialsIfMatch(ctx, "od", "onedrive", "refresh_token", "r1", map[string]string{"access_token": "a2", "refresh_token": "r2"}); err != nil || !applied {
		t.Fatalf("matching patch: applied=%v err=%v", applied, err)
	}
	if err := cat.PatchDriveCredentials(ctx, "od", map[string]string{"refresh_token": "admin-r"}); err != nil {
		t.Fatal(err)
	}
	if applied, err := cat.PatchDriveCredentialsIfMatch(ctx, "od", "onedrive", "refresh_token", "r2", map[string]string{"access_token": "stale"}); err != nil || applied {
		t.Fatalf("stale token patch: applied=%v err=%v", applied, err)
	}
	if err := cat.UpsertDrive(ctx, &Drive{ID: "od", Kind: "googledrive", Name: "OD", RootID: "root", Credentials: map[string]string{"refresh_token": "same"}}); err != nil {
		t.Fatal(err)
	}
	if applied, err := cat.PatchDriveCredentialsIfMatch(ctx, "od", "onedrive", "refresh_token", "same", map[string]string{"access_token": "wrong-kind"}); err != nil || applied {
		t.Fatalf("wrong kind patch: applied=%v err=%v", applied, err)
	}
}

func TestSetDriveRuntimeStatusTracksFailureRecoveryAndRejectsInvalid(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	drive := &Drive{
		ID: "drive", Kind: "p115", Name: "115", RootID: "root", Status: "ok",
		SkipDirIDs: []string{"keep"}, Credentials: map[string]string{"cookie": "keep-cookie"},
	}
	if err := cat.UpsertDrive(ctx, drive); err != nil {
		t.Fatal(err)
	}
	if err := cat.SetDriveRuntimeStatus(ctx, drive.ID, "pending", ""); err == nil {
		t.Fatal("invalid runtime status accepted")
	}
	if err := cat.SetDriveRuntimeStatus(ctx, drive.ID, "error", "user not login"); err != nil {
		t.Fatal(err)
	}
	// Stale config upsert must not overwrite runtime error status.
	drive.Name, drive.Status, drive.LastError = "Renamed 115", "disconnected", ""
	if err := cat.UpsertDrive(ctx, drive); err != nil {
		t.Fatal(err)
	}
	got, err := cat.GetDrive(ctx, drive.ID)
	if err != nil || got.Name != "Renamed 115" || got.Status != "error" || !strings.Contains(got.LastError, "not login") || got.Credentials["cookie"] != "keep-cookie" {
		t.Fatalf("unexpected drive after config upsert: %+v err=%v", got, err)
	}
	if err := cat.SetDriveRuntimeStatus(ctx, drive.ID, "ok", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := cat.GetDrive(ctx, drive.ID); got.Status != "ok" || got.LastError != "" {
		t.Fatalf("recovered drive = %+v", got)
	}
}

func TestDeleteDriveRemovesOwnedStateAndKeepsMigratedVideos(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	for _, d := range []*Drive{
		{ID: "crawler-source", Kind: "scriptcrawler", Name: "Crawler"},
		{ID: "cloud-target", Kind: "pikpak", Name: "PikPak"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	seedTestVideos(t, cat, &Video{ID: "scriptcrawler-crawler-source-item-1", DriveID: "cloud-target", FileID: "remote-file", Title: "Migrated"})
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-source", "item-1", "imported", "scriptcrawler-crawler-source-item-1", "sampled", 123); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.db.ExecContext(ctx, `INSERT INTO scans (drive_id, started_at) VALUES ('crawler-source', ?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.db.ExecContext(ctx, `INSERT INTO drive_scan_misses (drive_id, file_id, consecutive_misses, last_missing_at) VALUES ('crawler-source', 'missing', 1, ?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := cat.MarkDriveSkipCleanupLegacyDirDone(ctx, "crawler-source", "skip-dir"); err != nil {
		t.Fatal(err)
	}

	if err := cat.DeleteDrive(ctx, "crawler-source"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.GetDrive(ctx, "crawler-source"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted drive err=%v", err)
	}
	if _, err := cat.GetVideo(ctx, "scriptcrawler-crawler-source-item-1"); err != nil {
		t.Fatalf("migrated video removed: %v", err)
	}
	for table, query := range map[string]string{
		"crawler_seen_sources":           `SELECT COUNT(*) FROM crawler_seen_sources WHERE drive_id = ?`,
		"scans":                          `SELECT COUNT(*) FROM scans WHERE drive_id = ?`,
		"drive_scan_misses":              `SELECT COUNT(*) FROM drive_scan_misses WHERE drive_id = ?`,
		"drive_skip_cleanup_legacy_dirs": `SELECT COUNT(*) FROM drive_skip_cleanup_legacy_dirs WHERE drive_id = ?`,
	} {
		var n int
		if err := cat.db.QueryRowContext(ctx, query, "crawler-source").Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s count=%d err=%v, want 0", table, n, err)
		}
	}
}

func TestDriveChangesFollowCommittedWritesAndExcludeFailedWrites(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	if err := cat.UpsertDrive(ctx, &Drive{ID: "a", Kind: "quark"}); err != nil {
		t.Fatal(err)
	}
	sub := cat.DriveEvents().Subscribe("a")
	defer sub.Close()

	before := cat.DriveEvents().Version("a", driveevents.DriveMetadataChanged)
	if err := cat.SetDriveSkipDirIDs(ctx, "missing", []string{"x"}); err == nil {
		t.Fatal("missing write succeeded")
	}
	if cat.DriveEvents().Version("a", driveevents.DriveMetadataChanged) != before {
		t.Fatal("failed write bumped version")
	}
	if err := cat.SetDriveSkipDirIDs(ctx, "a", []string{"hidden"}); err != nil {
		t.Fatal(err)
	}
	<-sub.Wake
	if drive, err := cat.GetDrive(ctx, "a"); err != nil || !slices.Equal(drive.SkipDirIDs, []string{"hidden"}) {
		t.Fatal("notification preceded committed config")
	}
	sub.Take()

	seedTestVideos(t, cat, &Video{ID: "video", DriveID: "a", FileID: "file", Size: 10})
	<-sub.Wake
	if _, ok := sub.Take().Kinds[driveevents.MediaChanged]; !ok {
		t.Fatal("insert did not emit MediaChanged")
	}
	if stats, err := cat.CountDriveAssetStatsForDrive(ctx, "a"); err != nil || stats.Teasers["a"].Pending != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}

	before = cat.DriveEvents().Version("a", driveevents.MediaChanged)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := cat.UpdatePreviewForSource(canceled, loadStoredVideo(t, cat, "video"), "preview.mp4", "ready"); err == nil {
		t.Fatal("canceled write succeeded")
	}
	if cat.DriveEvents().Version("a", driveevents.MediaChanged) != before {
		t.Fatal("canceled write bumped media version")
	}
}

func TestDriveVisibilityStatsAndFileIDs(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	if err := cat.UpsertDrive(ctx, &Drive{ID: "active-drive", Kind: "pikpak", Name: "Active", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	seedTestVideos(t, cat,
		&Video{ID: "canonical", DriveID: "active-drive", FileID: "f1.mp4", Size: 100, PreviewStatus: "pending"},
		&Video{ID: "dup", DriveID: "active-drive", FileID: "f2.mp4", Size: 200, ThumbnailURL: "/p/thumb/dup", PreviewStatus: "ready"},
		&Video{ID: "orphan", DriveID: "deleted-drive", FileID: "orphan.mp4", Size: 100},
		&Video{ID: "empty-fid", DriveID: "active-drive", FileID: "placeholder"},
	)
	execSQL(t, cat, `UPDATE videos SET file_id = '' WHERE id = 'empty-fid'`)
	if _, err := cat.UpdateVideoFingerprintForSource(ctx, loadStoredVideo(t, cat, "dup"), "sha-dup", "ready", ""); err != nil {
		t.Fatal(err)
	}
	execSQL(t, cat, `UPDATE videos SET is_canonical = 0 WHERE id = 'dup'`)

	// Orphan drive videos are hidden when drives exist across list and readiness queries.
	items, total, err := cat.ListVideos(ctx, ListParams{Page: 1, PageSize: 10, Sort: "latest"})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "canonical" {
		t.Fatalf("visible items = %v total=%d err=%v, want canonical only", items, total, err)
	}
	if ready, pending, err := cat.ListVisibleVideoIDsByThumbnailReadiness(ctx); err != nil || len(ready) != 0 || !slices.Equal(pending, []string{"canonical"}) {
		t.Fatalf("readiness with orphan = ready=%v pending=%v err=%v, want pending=[canonical]", ready, pending, err)
	}
	if visIDs, err := cat.ListVisibleVideoIDs(ctx); err != nil || !slices.Equal(visIDs, []string{"canonical"}) {
		t.Fatalf("visible IDs with orphan = %v err=%v, want [canonical]", visIDs, err)
	}

	// Teaser/thumbnail stats scope to canonical rows; fingerprint stats include non-canonical.
	stats, err := cat.CountDriveAssetStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := stats.Teasers["active-drive"]; got.Ready != 0 || got.Pending != 1 {
		t.Fatalf("teasers = %+v", got)
	}
	if got := stats.Thumbnails["active-drive"]; got.Ready != 0 || got.Pending != 1 {
		t.Fatalf("thumbnails = %+v", got)
	}
	if got := stats.Fingerprints["active-drive"]; got.Ready != 1 || got.Pending != 1 {
		t.Fatalf("fingerprints = %+v", got)
	}

	// ListVideoFileIDsByDrive scopes to drive and skips empty file_id.
	fids, err := cat.ListVideoFileIDsByDrive(ctx, "active-drive")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(fids)
	if !slices.Equal(fids, []string{"f1.mp4", "f2.mp4"}) {
		t.Fatalf("fileIDs = %v, want [f1.mp4 f2.mp4]", fids)
	}
	if empty, err := cat.ListVideoFileIDsByDrive(ctx, "missing-drive"); err != nil || len(empty) != 0 {
		t.Fatalf("missing drive fileIDs = %v err=%v", empty, err)
	}
}
