package backup

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/uploadjob"
)

// Every table of a fully migrated catalog needs a backup policy, and every
// policy must describe a table that still exists.
func TestCatalogTablesMatchTheCatalogSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(path)
	must(t, err)
	must(t, cat.Close())
	db := openSQLite(t, path)
	tables, err := schemaTables(ctx, db, "main")
	must(t, err)
	must(t, requireRegisteredTables(tables))
	seen := make(map[string]struct{}, len(catalogTables))
	for _, table := range catalogTables {
		if _, duplicate := seen[table.name]; duplicate {
			t.Errorf("table %s is registered twice", table.name)
		}
		seen[table.name] = struct{}{}
		if _, exists := tables[table.name]; !exists {
			t.Errorf("registered table %s is not part of the catalog schema", table.name)
		}
		ownedByDrive := table.kind == driveRows || table.kind == driveState
		if ownedByDrive != (table.ownerColumn != "") {
			t.Errorf("table %s: owner column %q does not match its kind", table.name, table.ownerColumn)
		}
		if !table.archived() && (table.merge != nil || table.includedWhen != nil ||
			len(table.sanitize) != 0 || len(table.invariants) != 0 || len(table.videoRefs) != 0) {
			t.Errorf("table %s is never archived but declares archive rules", table.name)
		}
		if table.kind != secretRows && len(table.restoreReset) != 0 {
			t.Errorf("table %s resets target rows although it is not secret", table.name)
		}
	}
}

// Deployment-local tables never leave the source, while archives created
// before they were registered, which may still contain their rows, remain
// restorable.
func TestDeploymentLocalTablesAreNotArchivedButTolerated(t *testing.T) {
	env := newTestBackupEnv(t)
	ctx := context.Background()
	must(t, env.cat.UpsertDrive(ctx, &catalog.Drive{ID: "cloud", Kind: "pikpak"}))
	path := filepath.Join(t.TempDir(), "snapshot.db")
	must(t, env.cat.BackupTo(ctx, path))
	db := openSQLite(t, path)
	seed := func() {
		t.Helper()
		for _, stmt := range []string{
			`INSERT OR REPLACE INTO drive_scan_misses (drive_id, file_id, consecutive_misses, last_missing_at) VALUES ('cloud', 'file', 2, 1)`,
			`INSERT OR REPLACE INTO drive_skip_cleanup_legacy_dirs (drive_id, dir_id, completed_at) VALUES ('cloud', 'dir', 1)`,
			`INSERT OR REPLACE INTO duplicate_asset_cleanup_jobs (video_id, preview_local, attempts, last_error, created_at, updated_at) VALUES ('gone', 'gone/preview.mp4', 0, '', 1, 1)`,
		} {
			_, err := db.Exec(stmt)
			must(t, err)
		}
	}
	seed()
	selection := BackupSelection{CloudDrives: true}
	_, err := filterSnapshotDatabase(ctx, path, selection)
	must(t, err)
	for _, table := range []string{"drive_scan_misses", "drive_skip_cleanup_legacy_dirs", "duplicate_asset_cleanup_jobs"} {
		if n := queryInt(t, db, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Fatalf("%s rows after filtering = %d, want 0", table, n)
		}
	}
	seed()
	if err := validateArchiveDatabaseScope(ctx, path, Manifest{Selection: &selection}); err != nil {
		t.Fatalf("archive with deployment-local rows was rejected: %v", err)
	}
}

func TestSelectionFiltersCrawlerAndDuplicateScope(t *testing.T) {
	for _, all := range []bool{false, true} {
		selection, want := BackupSelection{CloudDrives: true}, 0
		if all {
			selection, want = FullBackupSelection(), 1
		}
		env := newTestBackupEnv(t)
		ctx := context.Background()
		seedDrive(t, env.cat, "crawler", "scriptcrawler", map[string]string{"script_path": "/unused.py"})
		must(t, env.cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler", "source", "duplicate", "remote-video", "", 1))
		must(t, env.cat.BindCrawlerDiscovery(ctx, "crawler", "alias", "source"))
		must(t, env.cat.CreateCrawlerTask(ctx, crawljob.Result{TaskID: "task", DriveID: "crawler", State: "completed", AcceptedAt: time.Now()}))
		must(t, env.cat.SaveCrawlerUploadResult(ctx, uploadjob.Result{TaskID: "upload", ParentTaskID: "task", DriveID: "crawler", State: "succeeded"}))
		seedBackupDuplicateRecord(t, env.cat, "source", 1)

		path := filepath.Join(t.TempDir(), "snapshot.db")
		must(t, env.cat.BackupTo(ctx, path))
		_, err := filterSnapshotDatabase(ctx, path, selection)
		must(t, err)
		db := openSQLite(t, path)
		for _, table := range []string{"crawler_discoveries", "crawler_tasks", "crawler_upload_tasks", "crawler_upload_results", "duplicate_records"} {
			if n := queryInt(t, db, `SELECT COUNT(*) FROM `+table); n != want {
				t.Fatalf("%s count=%d, want %d (all=%v)", table, n, want, all)
			}
		}
		must(t, validateArchiveDatabaseScope(ctx, path, Manifest{Selection: &selection}))
		if !all {
			_, err = db.Exec(`ATTACH DATABASE ? AS original; INSERT INTO duplicate_records SELECT * FROM original.duplicate_records`, env.cfg.Storage.DBPath)
			must(t, err)
			if validateArchiveDatabaseScope(ctx, path, Manifest{Selection: &selection}) == nil {
				t.Fatal("partial archive accepted cross-resource duplicate history")
			}
		}
	}
}
