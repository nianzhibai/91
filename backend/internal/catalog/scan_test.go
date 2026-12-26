package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/scanjob"
)

func TestEvaluateMissingDriveFilesModesAndCleanup(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat, &Video{ID: "drive-file", DriveID: "drive", FileID: "file", ParentID: "dir", AncestorDirIDs: []string{"root", "dir"}})

	// Invalid mode is rejected.
	if _, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, ScanPresenceScope{PresenceAuthoritative: true}, MissingFileCleanupMode(99)); err == nil {
		t.Fatal("invalid cleanup mode accepted")
	}

	// ConfirmTwice requires 2 consecutive eligible missing scans and resets when seen live.
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, ScanPresenceScope{PresenceAuthoritative: true}, MissingFileCleanupConfirmTwice); err != nil || len(c) != 0 {
		t.Fatalf("first miss = %v err=%v", c, err)
	}
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", makeSet("file"), ScanPresenceScope{PresenceAuthoritative: true}, MissingFileCleanupConfirmTwice); err != nil || len(c) != 0 {
		t.Fatalf("live reset = %v err=%v", c, err)
	}
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, ScanPresenceScope{EnumeratedDirIDs: makeSet("other")}, MissingFileCleanupConfirmTwice); err != nil || len(c) != 0 {
		t.Fatalf("unvisited dir = %v err=%v", c, err)
	}
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, ScanPresenceScope{EnumeratedDirIDs: makeSet("root", "dir")}, MissingFileCleanupConfirmTwice); err != nil || len(c) != 0 {
		t.Fatalf("first eligible miss = %v err=%v", c, err)
	}
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, ScanPresenceScope{EnumeratedDirIDs: makeSet("root", "dir")}, MissingFileCleanupConfirmTwice); err != nil || len(c) != 1 {
		t.Fatalf("second eligible miss = %v err=%v, want [file]", c, err)
	}

	// Immediate mode confirms without retaining drive_scan_misses marks and leaves catalog row intact.
	scope := ScanPresenceScope{EnumeratedDirIDs: makeSet("root", "dir"), PresenceAuthoritative: true}
	if c, err := cat.EvaluateMissingDriveFiles(ctx, "drive", nil, scope, MissingFileCleanupImmediate); err != nil || len(c) != 1 {
		t.Fatalf("immediate miss = %v err=%v", c, err)
	}
	var marks int
	if err := cat.db.QueryRow(`SELECT COUNT(*) FROM drive_scan_misses WHERE drive_id='drive' AND file_id='file'`).Scan(&marks); err != nil || marks != 0 {
		t.Fatalf("immediate marks = %d err=%v, want 0", marks, err)
	}
	if _, err := cat.GetVideo(ctx, "drive-file"); err != nil {
		t.Fatalf("evaluation deleted catalog row: %v", err)
	}

	// Deleting a video removes its drive_scan_misses row.
	_, _ = cat.EvaluateMissingDriveFiles(ctx, "drive", nil, scope, MissingFileCleanupConfirmTwice)
	if err := cat.DeleteVideo(ctx, "drive-file"); err != nil {
		t.Fatal(err)
	}
	if err := cat.db.QueryRow(`SELECT COUNT(*) FROM drive_scan_misses WHERE drive_id='drive' AND file_id='file'`).Scan(&marks); err != nil || marks != 0 {
		t.Fatalf("scan miss remained after delete: %d err=%v", marks, err)
	}
}

func TestMissingFileEligibilityUsesDirectoryClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		video scanPresenceVideo
		scope ScanPresenceScope
		want  bool
	}{
		{"below enumerated chain", scanPresenceVideo{ancestorDirIDs: []string{"root", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root", "parent")}, true},
		{"outside incomplete scan", scanPresenceVideo{ancestorDirIDs: []string{"outside", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root")}, false},
		{"outside authoritative scope", scanPresenceVideo{ancestorDirIDs: []string{"old-root", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("new-root"), PresenceAuthoritative: true}, true},
		{"unlocated protected during backfill", scanPresenceVideo{ancestorDirIDs: []string{"old-root", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("new-root"), PresenceAuthoritative: true, ProtectUnlocated: true}, false},
		{"failed subtree protected", scanPresenceVideo{ancestorDirIDs: []string{"root", "failed", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root"), FailedDirIDs: makeSet("failed"), PresenceAuthoritative: true}, false},
		{"excluded subtree left to policy", scanPresenceVideo{ancestorDirIDs: []string{"root", "excluded", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root"), ExcludedDirIDs: makeSet("excluded"), PresenceAuthoritative: true}, false},
		{"enumerated parent proves child removed", scanPresenceVideo{ancestorDirIDs: []string{"root", "removed", "parent"}}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root"), PresenceAuthoritative: true}, true},
		{"legacy parent authoritative fallback", scanPresenceVideo{parentID: "legacy-parent"}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root"), PresenceAuthoritative: true}, true},
		{"legacy parent protected on any failure", scanPresenceVideo{parentID: "legacy-parent"}, ScanPresenceScope{EnumeratedDirIDs: makeSet("root"), FailedDirIDs: makeSet("failed"), PresenceAuthoritative: true}, false},
		{"empty chain protected during backfill", scanPresenceVideo{}, ScanPresenceScope{PresenceAuthoritative: true, ProtectUnlocated: true}, false},
	}
	for _, tc := range tests {
		if got := missingFileEligible(tc.video, tc.scope); got != tc.want {
			t.Errorf("%s: eligible=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestScanCleanupAncestorsStateAndSchemaMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cleanup.db")
	cat := openTestCatalogAt(t, dbPath)
	_ = cat.UpsertDrive(ctx, &Drive{ID: "drive", Kind: "fake", Name: "Drive", RootID: "root"})
	seedTestVideos(t, cat,
		&Video{ID: "chained", DriveID: "drive", FileID: "c", ParentID: "/skip/deep", AncestorDirIDs: []string{"/", "/skip", "/skip/deep"}, Size: 1},
		&Video{ID: "legacy", DriveID: "drive", FileID: "l", ParentID: "/skip", Size: 2},
		&Video{ID: "other", DriveID: "drive", FileID: "o", ParentID: "/other", AncestorDirIDs: []string{"/", "/other"}, Size: 3},
	)

	// Stored chain + legacy parent fallback; empty chain patch clears legacy status.
	items, err := cat.ListVideosInAncestorDirs(ctx, "drive", []string{"/skip"})
	if err != nil || len(items) != 2 || items[0].ID != "chained" || items[1].ID != "legacy" {
		t.Fatalf("ancestor videos = %+v err=%v", items, err)
	}
	if hasLegacy, err := cat.DriveHasVideosWithoutAncestorDirIDs(ctx, "drive"); err != nil || !hasLegacy {
		t.Fatalf("hasLegacy = %v err=%v", hasLegacy, err)
	}
	_ = cat.UpdateVideoMeta(ctx, "legacy", VideoMetaPatch{AncestorDirIDs: []string{}, AncestorDirIDsSet: true})
	if items, _ = cat.ListVideosInAncestorDirs(ctx, "drive", []string{"/skip"}); len(items) != 1 || items[0].ID != "chained" {
		t.Fatalf("after empty chain patch = %+v", items)
	}
	if hasLegacy, _ := cat.DriveHasVideosWithoutAncestorDirIDs(ctx, "drive"); hasLegacy {
		t.Fatal("still reported legacy videos after empty chain patch")
	}

	// Skip cleanup state distinguishes never-run from initialized empty list + legacy done dirs.
	state, err := cat.GetDriveSkipCleanupState(ctx, "drive")
	if err != nil || state.Initialized || len(state.LegacyDoneDirIDs) != 0 {
		t.Fatalf("initial state = %+v err=%v", state, err)
	}
	_ = cat.SetDriveSkipCleanupDirIDs(ctx, "drive", nil)
	_ = cat.MarkDriveSkipCleanupLegacyDirDone(ctx, "drive", "skip-dir")
	if state, err = cat.GetDriveSkipCleanupState(ctx, "drive"); err != nil || !state.Initialized || len(state.DirIDs) != 0 || !slices.Equal(state.LegacyDoneDirIDs, []string{"skip-dir"}) {
		t.Fatalf("updated state = %+v err=%v", state, err)
	}

	// Schema migration upgrades catalog missing ancestor_dir_ids / skip_cleanup_dir_ids.
	_ = cat.Close()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`ALTER TABLE videos DROP COLUMN ancestor_dir_ids`, `ALTER TABLE drives DROP COLUMN skip_cleanup_dir_ids`, `DROP TABLE drive_skip_cleanup_legacy_dirs`} {
		if _, err := raw.Exec(stmt); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
	}
	_ = raw.Close()
	reopened := openTestCatalogAt(t, dbPath)
	if v := loadStoredVideo(t, reopened, "legacy"); v.AncestorDirIDs != nil || v.ParentID != "/skip" {
		t.Fatalf("migrated video ancestry = %+v", v)
	}
	if st, err := reopened.GetDriveSkipCleanupState(ctx, "drive"); err != nil || st.Initialized {
		t.Fatalf("migrated cleanup state = %+v err=%v", st, err)
	}
}

func TestInsertScannedVideoCoordinatesConcurrentCatalogs(t *testing.T) {
	t.Parallel()
	for _, match := range []string{"hash", "file name and size", "distinct"} {
		t.Run(match, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "catalog.db")
			catalogs := []*Catalog{openTestCatalogAt(t, path), openTestCatalogAt(t, path)}
			const scans = 8
			type admission struct {
				inserted bool
				err      error
			}
			start := make(chan struct{})
			finished := make(chan admission, scans)
			for i := range scans {
				go func() {
					<-start
					v := &Video{ID: fmt.Sprintf("v-%d", i), DriveID: fmt.Sprintf("d-%d", i), FileID: "file", FileName: "shared.mp4", Title: "Shared", Size: 123}
					switch match {
					case "hash":
						v.FileName = fmt.Sprintf("copy-%d.mp4", i)
						v.ContentHash = "shared-hash"
						if i%2 == 0 {
							v.ContentHash = " SHARED-HASH "
						}
					case "distinct":
						v.Size += int64(i)
					}
					ins, err := catalogs[i%len(catalogs)].InsertScannedVideo(ctx, v, makeSet("file"))
					finished <- admission{ins, err}
				}()
			}
			close(start)
			inserted := 0
			for range scans {
				got := <-finished
				if got.err != nil {
					t.Errorf("admit scan: %v", got.err)
				}
				if got.inserted {
					inserted++
				}
			}
			want := scans
			if match == "hash" {
				want = 1
			}
			var stored int
			if err := catalogs[0].db.QueryRow(`SELECT COUNT(*) FROM videos`).Scan(&stored); err != nil || inserted != want || stored != want {
				t.Fatalf("inserted=%d stored=%d err=%v, want %d", inserted, stored, err, want)
			}
		})
	}
}

func TestScannedVideoDuplicatePolicyPreservesLiveAndExistingSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		seed     []*Video
		seen     map[string]struct{}
		hash     string
		wantID   string
		inserted bool
	}{
		{"stale same-drive permits replacement", []*Video{{ID: "old", DriveID: "drive", FileID: "old"}}, makeSet("new"), "shared-hash", "", true},
		{"live same-drive prevents dup", []*Video{{ID: "old", DriveID: "drive", FileID: "old"}}, makeSet("new", "old"), "shared-hash", "old", false},
		{"live after stale prevents dup", []*Video{{ID: "a-stale", DriveID: "drive", FileID: "old"}, {ID: "b-live", DriveID: "drive", FileID: "live"}}, makeSet("new", "live"), "shared-hash", "b-live", false},
		{"other drive ignores local seen", []*Video{{ID: "other", DriveID: "other-drive", FileID: "other"}}, makeSet("new"), "shared-hash", "other", false},
		{"name+size without hash always admitted", []*Video{{ID: "old", DriveID: "drive", FileID: "old"}}, makeSet("new", "old"), "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			for _, s := range tc.seed {
				v := *s
				v.FileName, v.Size, v.ContentHash = "shared.mp4", 123, tc.hash
				seedTestVideos(t, cat, &v)
			}
			incoming := &Video{ID: "new", DriveID: "drive", FileID: "new", FileName: "shared.mp4", Size: 123, ContentHash: tc.hash}
			if tc.hash != "" {
				incoming.FileName = "renamed.mp4"
			}
			dup, err := cat.FindScannedVideoDuplicate(ctx, incoming, tc.seen)
			if err != nil || (tc.wantID == "" && dup != nil) || (tc.wantID != "" && (dup == nil || dup.ID != tc.wantID)) {
				t.Fatalf("dup=%+v err=%v, want %q", dup, err, tc.wantID)
			}
			if ins, err := cat.InsertScannedVideo(ctx, incoming, tc.seen); err != nil || ins != tc.inserted {
				t.Fatalf("inserted=%t err=%v, want %t", ins, err, tc.inserted)
			}
		})
	}

	// Never overwrites existing source (same or different video ID) and ignores hidden duplicate partners.
	cat, _ := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "existing", DriveID: "drive", FileID: "file", Title: "Curated", ThumbnailURL: "/p/thumb/existing", Views: 42, Size: 123},
		&Video{ID: "hidden", DriveID: "other", FileID: "h-old", FileName: "a.mp4", ContentHash: "h1", Size: 10, Hidden: true},
	)
	for _, incomingID := range []string{"existing", "different-id"} {
		if ins, err := cat.InsertScannedVideo(ctx, &Video{ID: incomingID, DriveID: "drive", FileID: "file", Title: "Overwrite"}, nil); err != nil || ins {
			t.Fatalf("existing source overwritten (%s): ins=%v err=%v", incomingID, ins, err)
		}
	}
	if stored := loadStoredVideo(t, cat, "existing"); stored.Title != "Curated" || stored.Views != 42 {
		t.Fatalf("existing row mutated: %+v", stored)
	}
	if ins, err := cat.InsertScannedVideo(ctx, &Video{ID: "new-vis", DriveID: "drive", FileID: "new-vis", FileName: "a.mp4", ContentHash: "h1", Size: 10}, nil); err != nil || !ins {
		t.Fatalf("hidden partner blocked admission: ins=%v err=%v", ins, err)
	}
	ver := cat.DriveEvents().Version("drive", driveevents.MediaChanged)
	if ins, err := cat.InsertScannedVideo(ctx, &Video{ID: "copy", DriveID: "third", FileID: "copy", FileName: "b.mp4", ContentHash: "H1", Size: 10}, nil); err != nil || ins {
		t.Fatalf("visible hash match admitted: ins=%v err=%v", ins, err)
	}
	if cat.DriveEvents().Version("drive", driveevents.MediaChanged) != ver {
		t.Fatal("audit-only skip bumped MediaChanged version")
	}
}

func TestInsertScannedVideoRollsBackFailedAdmission(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	cat.db.SetMaxOpenConns(1)
	execSQL(t, cat, `CREATE TRIGGER reject_scan_insert AFTER INSERT ON videos
WHEN NEW.id = 'rejected' BEGIN SELECT RAISE(ABORT, 'test insert failure'); END`)
	v := &Video{ID: "rejected", DriveID: "drive-a", FileID: "file", FileName: "shared.mp4", Size: 123}
	if ins, err := cat.InsertScannedVideo(ctx, v, nil); err == nil || ins {
		t.Fatalf("failed insert accepted: ins=%t err=%v", ins, err)
	}
	v.ID, v.DriveID = "accepted", "drive-b"
	if ins, err := cat.InsertScannedVideo(ctx, v, nil); err != nil || !ins {
		t.Fatalf("subsequent scan failed after rollback: ins=%t err=%v", ins, err)
	}
}

func TestScanResultsSurviveReopenAndBelongToTheirDrive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat := openTestCatalogAt(t, path)
	_ = cat.UpsertDrive(ctx, &Drive{ID: "drive", Kind: "fake", Name: "Drive"})
	now := time.Now()
	for _, state := range []scanjob.State{scanjob.Failed, scanjob.Succeeded} {
		if err := cat.SaveScanResult(ctx, scanjob.Result{DriveID: "drive", State: state, StartedAt: now, FinishedAt: now, AddedCount: 3, CleanedCount: 2}); err != nil {
			t.Fatal(err)
		}
	}
	_ = cat.Close()

	cat = openTestCatalogAt(t, path)
	if results, err := cat.LatestScanResults(ctx); err != nil || len(results) != 1 || results["drive"].State != scanjob.Succeeded || results["drive"].AddedCount != 3 {
		t.Fatalf("results = %+v err=%v", results, err)
	}
	if err := cat.DeleteDrive(ctx, "drive"); err != nil {
		t.Fatal(err)
	}
	_ = cat.SaveScanResult(ctx, scanjob.Result{DriveID: "drive", State: scanjob.Canceled})
	if results, err := cat.LatestScanResults(ctx); err != nil || len(results) != 0 {
		t.Fatalf("results recreated after drive delete = %+v err=%v", results, err)
	}
}
