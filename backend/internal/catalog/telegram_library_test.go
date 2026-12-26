package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/schedule"
)

func finalizeTGTagged(t *testing.T, c *Catalog, id, kind string, manual []string, auto []TagAssignment) *Video {
	t.Helper()
	ctx := context.Background()
	if kind == "telegram" {
		enqueueTG(t, c, 1, id, id)
	} else if _, err := c.CreateRemoteUploadJob(ctx, id, "https://example.com/v.mp4", "example.com", "TG video", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.TransitionRemoteUploadJob(ctx, id, RemoteUploadQueued, RemoteUploadSaving); err != nil {
		t.Fatal(err)
	}
	v := &Video{ID: "video-" + id, DriveID: "local-upload", FileID: id + ".mp4", FileName: id + ".mp4", Title: "TG video", Size: 5, Ext: "mp4"}
	if err := c.FinalizeRemoteUpload(ctx, id, v, manual, auto); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestTelegramAlbumDirectoryFreezingAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tgfiles.db")
	cat := openTestCatalogAt(t, dbPath)

	first := TelegramLocalFile{FileID: "first.media", JobID: "first", Directory: "海边旅行-1234", GroupKey: "album"}
	if _, err := cat.ReserveTelegramLocalFile(ctx, first); err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()

	// Album directory freezes across reopen and retries, and abandoned files retain directory metadata.
	cat = openTestCatalogAt(t, dbPath)
	second, err := cat.ReserveTelegramLocalFile(ctx, TelegramLocalFile{FileID: "second.media", JobID: "second", Directory: "后到的说明-1234", GroupKey: "album"})
	if err != nil || second.Directory != first.Directory {
		t.Fatalf("album dir changed after reopen: %+v err=%v", second, err)
	}
	retry := first
	retry.Directory = "must-not-move"
	if got, err := cat.ReserveTelegramLocalFile(ctx, retry); err != nil || got != first {
		t.Fatalf("retry changed reserved location: %+v err=%v", got, err)
	}
	if files, err := cat.AbandonedTelegramLocalFiles(ctx); err != nil || len(files) != 2 || files[0].Directory != first.Directory {
		t.Fatalf("abandoned files = %+v err=%v", files, err)
	}

	// Concurrent reservations for the same GroupKey converge on a single album directory.
	conc, _ := openTestCatalog(t)
	results := make(chan TelegramLocalFile, 8)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := conc.ReserveTelegramLocalFile(ctx, TelegramLocalFile{
				FileID: fmt.Sprintf("%d.media", i), JobID: fmt.Sprint(i), Directory: fmt.Sprintf("说明-%d", i), GroupKey: "same-album",
			})
			if err != nil {
				t.Error(err)
				return
			}
			results <- f
		}()
	}
	wg.Wait()
	close(results)
	dir := ""
	for f := range results {
		if dir == "" {
			dir = f.Directory
		}
		if f.Directory != dir {
			t.Fatalf("concurrent reservations split album: %q vs %q", dir, f.Directory)
		}
	}
}

func TestTelegramLibraryAndDirectoryMigrations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tgmig.db")
	cat := openTestCatalogAt(t, dbPath)

	// Legacy root column drop preserves identity, and existing Telegram videos receive their actual directory on reopen.
	for i, dir := range []string{"", "海边旅行-a1b2"} {
		id := fmt.Sprintf("video-%d", i)
		if _, err := cat.ReserveTelegramLocalFile(ctx, TelegramLocalFile{FileID: id + ".media", JobID: id, Directory: dir}); err != nil {
			t.Fatal(err)
		}
		seedTestVideos(t, cat, &Video{ID: id, DriveID: TelegramLocalDriveID, FileID: id + ".media", FileName: id + ".mp4"})
	}
	execSQL(t, cat, `ALTER TABLE telegram_local_files ADD COLUMN root TEXT NOT NULL DEFAULT '/old/library'`)
	_ = cat.Close()

	cat = openTestCatalogAt(t, dbPath)
	if hasTableColumn(t, cat, "telegram_local_files", "root") {
		t.Fatal("retired telegram_local_files.root column remained")
	}
	for id, wantDir := range map[string]string{"video-0": TelegramLibraryRootID, "video-1": "海边旅行-a1b2"} {
		v := loadStoredVideo(t, cat, id)
		if v.ParentID != wantDir || v.DirName != wantDir {
			t.Fatalf("%s directory = %q/%q, want %q", id, v.ParentID, v.DirName, wantDir)
		}
	}
}

func TestTelegramSourceTagCoexistenceReclassificationAndRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Coexists with manual/auto content tags, never selectable, never leaks to HTTP imports, reclassifies user TG tag, and survives reopen/restore.
	path := filepath.Join(t.TempDir(), "tgtags.db")
	c := openTestCatalogAt(t, path)
	_, _ = c.TelegramPaused(ctx, 123)
	_, _ = c.EnsureTag(ctx, "content", "user")
	_, _ = c.CreateTagAndClassify(ctx, TelegramTagLabel, "user")
	beforeTG := mustTag(t, ctx, c, TelegramTagLabel)

	tgVideo := finalizeTGTagged(t, c, "tg-1", "telegram", []string{"content"}, nil)
	httpVideo := finalizeTGTagged(t, c, "http-1", "http", nil, nil)
	afterTG := mustTag(t, ctx, c, TelegramTagLabel)
	if afterTG.ID != beforeTG.ID || afterTG.Source != "generated" {
		t.Fatalf("existing TG tag not reclassified in place: %+v", afterTG)
	}
	if _, selectable, _ := c.LookupUserSelectableTagLabel(ctx, TelegramTagLabel); selectable {
		t.Fatal("TG source tag unexpectedly selectable")
	}
	if !slices.Contains(tgVideo.Tags, TelegramTagLabel) || !slices.Contains(tgVideo.Tags, "content") || slices.Contains(httpVideo.Tags, TelegramTagLabel) {
		t.Fatalf("tag assignment mismatch: tg=%v http=%v", tgVideo.Tags, httpVideo.Tags)
	}

	// Reopen preserves reclassified TG tag and manual lock.
	execSQL(t, c, `UPDATE tags SET source = 'user' WHERE id = `+fmt.Sprint(afterTG.ID))
	_ = c.Close()
	c = openTestCatalogAt(t, path)
	if migrated := mustTag(t, ctx, c, TelegramTagLabel); migrated.Source != "generated" {
		t.Fatalf("startup did not reclassify TG tag: %+v", migrated)
	}
	if err := c.ReconcileVideoTags(ctx); err != nil {
		t.Fatal(err)
	}
	if saved := loadStoredVideo(t, c, tgVideo.ID); !slices.Equal(saved.Tags, []string{TelegramTagLabel, "content"}) || !c.hasManualTags(ctx, tgVideo.ID) {
		t.Fatalf("reopen altered video tags or manual lock: %+v", saved)
	}

	// Deleting last TG video keeps TG tag definition; restore brings it back unless TG tag was explicitly deleted.
	for _, deleteTag := range []bool{false, true} {
		c2 := openTelegramCatalog(t)
		v := finalizeTGTagged(t, c2, "restore-tg", "telegram", nil, nil)
		tgTag := mustTag(t, ctx, c2, TelegramTagLabel)
		_ = c2.DeleteVideoWithTombstoneOptions(ctx, v.ID, DeleteVideoTombstoneOptions{})
		_ = c2.ReconcileVideoTags(ctx)
		if mustTag(t, ctx, c2, TelegramTagLabel).Count != 0 {
			t.Fatal("unreferenced TG tag lost or wrong count")
		}
		if deleteTag {
			_, _ = c2.DeleteTag(ctx, tgTag.ID)
		}
		_, err := c2.RestoreDeletedVideo(ctx, v.ID, func(string, string) (DeletedVideoSourceInfo, error) {
			return DeletedVideoSourceInfo{Size: v.Size}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if saved := loadStoredVideo(t, c2, v.ID); slices.Contains(saved.Tags, TelegramTagLabel) == deleteTag {
			t.Fatalf("deleteTag=%v: restored tags=%v", deleteTag, saved.Tags)
		}
	}
}

func TestTelegramImportStatsBoundariesAndPersonalTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Cross-sender stats survive history compaction, exclude HTTP jobs, and isolate personal bot tasks.
	c := openTelegramCatalog(t)
	_, loc, err := schedule.LoadTimezone("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, loc)
	_, _ = c.TelegramPaused(ctx, 456)
	for n, fx := range []struct {
		id, state string
		finished  time.Time
	}{
		{"queued", RemoteUploadQueued, time.Time{}},
		{"downloading", RemoteUploadDownloading, time.Time{}},
		{"today", RemoteUploadCompleted, now.Add(-time.Hour)},
		{"old", RemoteUploadCompleted, now.AddDate(0, 0, -60)},
		{"failed", RemoteUploadFailed, now},
	} {
		botID := int64(123)
		if n%2 == 1 {
			botID = 456
		}
		r := TelegramReceipt{BotID: botID, UpdateID: int64(n + 1), ChatID: 42, MessageID: int64(n + 1), SenderID: 42}
		src := &TelegramSource{BotID: botID, SenderID: 42, FileID: fx.id, UniqueID: fx.id, Size: 5}
		_ = c.AcceptTelegramUpdate(ctx, r, src, fx.id, fx.id, 100)
		fin := int64(0)
		if !fx.finished.IsZero() {
			fin = fx.finished.UnixMilli()
		}
		_, _ = c.db.Exec(`UPDATE remote_upload_jobs SET state=?, finished_at=?, created_at=? WHERE id=?`, fx.state, fin, now.AddDate(0, 0, -90).UnixMilli(), fx.id)
	}
	_, _ = c.db.Exec(`INSERT INTO remote_upload_jobs(id,source_kind,state,finished_at,created_at,updated_at) VALUES('http','http','completed',?,?,?)`, now.UnixMilli(), now.UnixMilli(), now.UnixMilli())

	want := TelegramImportStats{Active: 2, Queued: 1, TodayCompleted: 1, TodayFailed: 1, TotalCompleted: 2}
	if got, err := c.CountTelegramImports(ctx, now); err != nil || got != want {
		t.Fatalf("stats = %+v err=%v, want %+v", got, err, want)
	}
	if err := c.CompactTelegramHistory(ctx, now.AddDate(0, 0, -30)); err != nil {
		t.Fatal(err)
	}
	if got, err := c.CountTelegramImports(ctx, now); err != nil || got != want {
		t.Fatalf("stats after compaction = %+v err=%v", got, err)
	}
	if jobs, err := c.ListTelegramTasks(ctx, 123, 42, 0, 10); err != nil || len(jobs) != 3 {
		t.Fatalf("personal tasks for bot 123 = %+v err=%v", jobs, err)
	}

	// DST calendar-day boundaries (short 23h day and long 25h day in Europe/Berlin).
	for _, tc := range []struct{ name, tz, startUTC, endUTC string }{
		{"short day", "Europe/Berlin", "2026-03-28T23:00:00Z", "2026-03-29T22:00:00Z"},
		{"long day", "Europe/Berlin", "2026-10-24T22:00:00Z", "2026-10-25T23:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctz := openTelegramCatalog(t)
			_, tzLoc, err := schedule.LoadTimezone(tc.tz)
			if err != nil {
				t.Fatal(err)
			}
			start, _ := time.Parse(time.RFC3339, tc.startUTC)
			end, _ := time.Parse(time.RFC3339, tc.endUTC)
			for n, fin := range []time.Time{start.Add(-time.Millisecond), start, end.Add(-time.Millisecond), end} {
				_, _ = ctz.db.Exec(`INSERT INTO remote_upload_jobs(id,source_kind,state,finished_at,created_at,updated_at) VALUES(?,'telegram','completed',?,?,?)`,
					n, fin.UnixMilli(), start.Add(-time.Hour).UnixMilli(), fin.UnixMilli())
			}
			if got, err := ctz.CountTelegramImports(ctx, start.Add(12*time.Hour).In(tzLoc)); err != nil || got.TodayCompleted != 2 || got.TotalCompleted != 4 {
				t.Fatalf("%s stats = %+v err=%v", tc.name, got, err)
			}
		})
	}
}

func TestTelegramMigrationAndCleanupAtomicity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, mode := range []string{"success", "stale-source", "cleanup-write-failure"} {
		t.Run(mode, func(t *testing.T) {
			cat := openTelegramCatalog(t)
			v := &Video{ID: "video", DriveID: TelegramLocalDriveID, FileID: "video.media", FileName: "video.mp4", Title: "Orig", Size: 5}
			if _, err := cat.ReserveTelegramLocalFile(ctx, TelegramLocalFile{FileID: v.FileID, JobID: "missing-job"}); err != nil {
				t.Fatal(err)
			}
			seedTestVideos(t, cat, v)
			cleanup := TelegramUploadCleanup{VideoID: v.ID, SourceDriveID: v.DriveID, SourceFileID: v.FileID, Size: v.Size, ModTimeNS: 123, FileIdentity: "unix:1:2"}
			target := VideoDriveMigration{SourceDriveID: v.DriveID, SourceFileID: v.FileID, DriveID: "cloud", FileID: "remote", ParentID: "folder", FileName: "remote.mp4"}
			if mode == "stale-source" {
				cleanup.SourceFileID, target.SourceFileID = "stale.media", "stale.media"
			}
			if mode == "cleanup-write-failure" {
				execSQL(t, cat, `CREATE TRIGGER rej_cleanup BEFORE INSERT ON telegram_upload_cleanups BEGIN SELECT RAISE(FAIL, 'injected'); END`)
			}

			err := cat.MigrateTelegramVideoToDrive(ctx, v.ID, target, cleanup)
			if (mode == "success") != (err == nil) {
				t.Fatalf("mode=%s err=%v", mode, err)
			}
			if mode == "stale-source" && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("stale source err=%v, want sql.ErrNoRows", err)
			}
			saved := loadStoredVideo(t, cat, v.ID)
			jobs, _ := cat.ListTelegramUploadCleanups(ctx, "", 100)
			if mode == "success" {
				if saved.DriveID != "cloud" || saved.FileID != "remote" || len(jobs) != 1 || jobs[0] != cleanup {
					t.Fatalf("incomplete migration: video=%+v jobs=%+v", saved, jobs)
				}
				// Pending upload cleanup must not be treated as an abandoned import file.
				if abandoned, err := cat.AbandonedTelegramLocalFiles(ctx); err != nil || len(abandoned) != 0 {
					t.Fatalf("pending cleanup treated as abandoned: %+v err=%v", abandoned, err)
				}
			} else if saved.DriveID != v.DriveID || len(jobs) != 0 {
				t.Fatalf("partial commit survived: video=%+v jobs=%+v", saved, jobs)
			}
		})
	}
}
