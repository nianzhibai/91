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
)

func openTelegramCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, ctx := openTestCatalog(t)
	if _, err := c.TelegramPaused(ctx, 123); err != nil {
		t.Fatal(err)
	}
	return c
}

func enqueueTG(t *testing.T, c *Catalog, n int64, unique, id string) {
	t.Helper()
	src := &TelegramSource{BotID: 123, SenderID: 42, FileID: "file-" + unique, UniqueID: unique, Size: 5}
	if err := c.AcceptTelegramUpdate(context.Background(), TelegramReceipt{BotID: 123, UpdateID: n, ChatID: 42, MessageID: n, SenderID: 42}, src, id, "video", 100); err != nil {
		t.Fatal(err)
	}
}

func tgAlbumUpdate(id int64) TelegramMediaGroupUpdate {
	return TelegramMediaGroupUpdate{BotID: 123, ChatID: 42, MessageID: id, UpdateID: id, MediaGroupID: "album", Payload: fmt.Sprintf(`{"update_id":%d}`, id)}
}

func tgAlbumImports(group TelegramMediaGroup) []TelegramImport {
	out := make([]TelegramImport, 0, len(group.Updates))
	for _, u := range group.Updates {
		out = append(out, TelegramImport{
			Receipt: TelegramReceipt{BotID: u.BotID, ChatID: u.ChatID, MessageID: u.MessageID, UpdateID: u.UpdateID, SenderID: 42},
			Source:  &TelegramSource{BotID: u.BotID, SenderID: 42, FileID: fmt.Sprint("file-", u.MessageID), UniqueID: fmt.Sprint("unique-", u.MessageID), Size: 5},
			ID:      fmt.Sprint("job-", u.MessageID), Title: fmt.Sprint("相册 - ", u.MessageID),
		})
	}
	return out
}

func tgLinkedImports() []TelegramImport {
	return []TelegramImport{
		{Source: &TelegramSource{BotID: 123, SenderID: 42, FileID: "file-1", UniqueID: "unique-1", Size: 5}, ID: "linked-1", Title: "媒体组 - 1"},
		{Source: &TelegramSource{BotID: 123, SenderID: 42, FileID: "file-2", UniqueID: "unique-2", Size: 5}, ID: "linked-2", Title: "媒体组 - 2"},
	}
}

func tgPendingAlbum(t *testing.T, c *Catalog) TelegramMediaGroup {
	t.Helper()
	groups, err := c.PendingTelegramMediaGroups(context.Background(), 123, time.Now().Add(time.Hour))
	if err != nil || len(groups) != 1 {
		t.Fatalf("groups=%v err=%v", groups, err)
	}
	return groups[0]
}

func completeTGJob(t *testing.T, c *Catalog, msgID int64, id string) {
	t.Helper()
	ctx := context.Background()
	enqueueTG(t, c, msgID, id, id)
	if err := c.TransitionRemoteUploadJob(ctx, id, RemoteUploadQueued, RemoteUploadSaving); err != nil {
		t.Fatal(err)
	}
	v := &Video{ID: "video-" + id, DriveID: "local-upload", FileID: id + ".mp4", FileName: id + ".mp4", Title: "已保存", Ext: "mp4", Size: 5}
	if err := c.FinalizeRemoteUpload(ctx, id, v, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestTelegramProgressSchedulingRetryAndDelayCancellation(t *testing.T) {
	t.Parallel()
	c := openTelegramCatalog(t)
	ctx := context.Background()

	// Progress cooldown, fresh-receipt priority, backoff on terminal failure, and one-shot final delivery.
	enqueueTG(t, c, 1, "progress", "job")
	receipts, _ := c.PendingTelegramReceipts(ctx, 123)
	r := receipts[0]
	_ = c.SaveTelegramNotification(ctx, r, 51, "progress:first", 0)
	if ready, _ := c.PendingTelegramReceipts(ctx, 123); len(ready) != 0 {
		t.Fatalf("cooldown ignored: %v", ready)
	}
	execSQL(t, c, `UPDATE telegram_receipts SET next_attempt=1 WHERE update_id=1`)
	enqueueTG(t, c, 2, "new", "new-job")
	if receipts, _ = c.PendingTelegramReceipts(ctx, 123); len(receipts) != 2 || receipts[0].UpdateID != 2 || receipts[1].ReplyID != 51 {
		t.Fatalf("receipt scheduling = %+v", receipts)
	}
	_ = c.SaveTelegramNotification(ctx, r, 0, "", time.Minute)
	_ = c.FailRemoteUploadJob(ctx, "job", "failed")
	if receipts, _ = c.PendingTelegramReceipts(ctx, 123); len(receipts) != 1 || receipts[0].UpdateID != 2 {
		t.Fatalf("terminal bypassed backoff: %+v", receipts)
	}
	execSQL(t, c, `UPDATE telegram_receipts SET next_attempt=1 WHERE update_id=1`)
	_ = c.SaveTelegramNotification(ctx, r, 51, RemoteUploadFailed, 0)
	execSQL(t, c, `UPDATE telegram_receipts SET next_attempt=1 WHERE update_id=1`)
	if receipts, _ = c.PendingTelegramReceipts(ctx, 123); len(receipts) != 1 {
		t.Fatalf("final notice repeated: %+v", receipts)
	}

	// Retry rejects superseded forward and wrong bot ID, succeeds for active bot on latest job.
	c2 := openTelegramCatalog(t)
	enqueueTG(t, c2, 1, "a", "old")
	_, _ = c2.CancelRemoteUploadJob(ctx, "old")
	enqueueTG(t, c2, 2, "a", "new")
	if err := c2.RetryTelegramImport(ctx, "old", 123); err == nil {
		t.Fatal("old retry superseded newer forward")
	}
	_, _ = c2.CancelRemoteUploadJob(ctx, "new")
	if err := c2.RetryTelegramImport(ctx, "new", 456); err == nil {
		t.Fatal("wrong bot retried task")
	}
	if err := c2.RetryTelegramImport(ctx, "new", 123); err != nil {
		t.Fatal(err)
	}
	if j, _ := c2.GetRemoteUploadJob(ctx, "new"); j.State != "queued" || j.CancelRequested {
		t.Fatalf("retried job = %+v", j)
	}

	// Delayed Telegram job does not block HTTP import, and cancellation beats delay.
	c3 := openTelegramCatalog(t)
	enqueueTG(t, c3, 1, "a", "tg")
	if _, err := c3.ClaimNextImportJob(ctx, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("disabled TG claimed: %v", err)
	}
	_, _ = c3.ClaimNextImportJob(ctx, true)
	_ = c3.DelayImport(ctx, "tg", "network", time.Hour, true)
	_, _ = c3.CreateRemoteUploadJob(ctx, "http", "https://example.com/v.mp4", "example", "video", nil)
	if j, err := c3.ClaimNextImportJob(ctx, true); err != nil || j.ID != "http" {
		t.Fatalf("HTTP blocked by delayed TG: %+v err=%v", j, err)
	}
	_, _ = c3.CancelRemoteUploadJob(ctx, "tg")
	if err := c3.DelayImport(ctx, "tg", "network", time.Hour, true); !errors.Is(err, ErrRemoteUploadCanceled) {
		t.Fatalf("canceled job revived: %v", err)
	}
}

func TestTelegramAdmissionAtomicityConcurrencyAndCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Failed task insert rolls back receipt and file claim atomically.
	c := openTelegramCatalog(t)
	enqueueTG(t, c, 1, "a", "job")
	dupSrc := &TelegramSource{BotID: 123, SenderID: 42, FileID: "file-b", UniqueID: "b"}
	if err := c.AcceptTelegramUpdate(ctx, TelegramReceipt{BotID: 123, UpdateID: 2, ChatID: 42, MessageID: 2, SenderID: 42}, dupSrc, "job", "dup pk", 100); err == nil {
		t.Fatal("expected duplicate PK failure")
	}
	if _, err := c.LatestTelegramFileID(ctx, *dupSrc); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("partial file claim survived: %v", err)
	}

	// Restore gate applies to new bot identity until resumed.
	execSQL(t, c, `INSERT INTO telegram_connections(bot_id, needs_reconnect) VALUES(0, 1)`)
	if paused, err := c.TelegramPaused(ctx, 456); err != nil || !paused {
		t.Fatalf("new bot not paused: %v %v", paused, err)
	}
	_ = c.ResumeTelegram(ctx, 456)
	if paused, _ := c.TelegramPaused(ctx, 456); paused {
		t.Fatal("resume failed")
	}

	// Compaction strips expired source payloads while preserving update deduplication.
	_, _ = c.CancelRemoteUploadJob(ctx, "job")
	old := time.Now().Add(-40 * 24 * time.Hour).UnixMilli()
	_, _ = c.db.Exec(`UPDATE remote_upload_jobs SET finished_at=?; UPDATE telegram_receipts SET created_at=?`, old, old)
	if err := c.CompactTelegramHistory(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if j, _ := c.GetRemoteUploadJob(ctx, "job"); j.SourcePayload != "" {
		t.Fatalf("source payload survived compaction: %+v", j)
	}
	enqueueTG(t, c, 1, "a", "redelivery")
	if jobs, _ := c.ListImportJobs(ctx, "telegram", "", 0, 30); len(jobs) != 1 || c.TelegramNotificationFailures(ctx, 123) != 0 {
		t.Fatalf("compaction broke idempotency or failure count: jobs=%d", len(jobs))
	}

	// Concurrent forwards of the same UniqueID produce exactly one import job.
	c2 := openTelegramCatalog(t)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := int64(1); i <= 10; i++ {
		wg.Add(1)
		go func(i int64) {
			defer wg.Done()
			errs <- c2.AcceptTelegramUpdate(ctx, TelegramReceipt{BotID: 123, UpdateID: i, ChatID: 42, MessageID: i, SenderID: 42},
				&TelegramSource{BotID: 123, SenderID: 42, FileID: "file", UniqueID: "same"}, fmt.Sprint("job-", i), "video", 100)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if jobs, err := c2.ListImportJobs(ctx, "telegram", "", 0, 30); err != nil || len(jobs) != 1 {
		t.Fatalf("concurrent forwards created %d jobs err=%v, want 1", len(jobs), err)
	}
}

func TestTelegramReceiptsMigrateExistingMessages(t *testing.T) {
	t.Parallel()
	c := openTelegramCatalog(t)
	ctx := context.Background()
	enqueueTG(t, c, 1, "old-file", "old-job")
	execSQL(t, c,
		`ALTER TABLE telegram_receipts DROP COLUMN job_ids`,
		`ALTER TABLE telegram_receipts DROP COLUMN duplicate_job_ids`,
	)
	if err := MigrateImportDatabase(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	receipts, err := c.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 1 || receipts[0].JobID != "old-job" || len(receipts[0].JobIDs) != 0 || len(receipts[0].DuplicateJobIDs) != 0 {
		t.Fatalf("migrated receipt = %+v, err=%v", receipts, err)
	}
}

func TestTelegramDuplicateReceiptsAndGroupDeduplication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tgdup.db")
	c := openTestCatalogAt(t, path)
	completeTGJob(t, c, 1, "saved")
	enqueueTG(t, c, 2, "saved", "unused-dup")
	enqueueTG(t, c, 3, "pending", "pending")
	enqueueTG(t, c, 4, "pending", "unused-pending")
	_ = c.Close()

	// Duplicate receipt uses admission-time completion status, survives reopen, and allows re-import after invalidation.
	c = openTestCatalogAt(t, path)
	receipts, err := c.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 4 {
		t.Fatalf("receipts = %+v err=%v", receipts, err)
	}
	for _, r := range receipts {
		var want []string
		if r.MessageID == 2 {
			want = []string{"saved"}
		}
		if !slices.Equal(r.DuplicateJobIDs, want) {
			t.Fatalf("msg %d DuplicateJobIDs=%v, want %v", r.MessageID, r.DuplicateJobIDs, want)
		}
		if r.MessageID == 2 {
			_ = c.SaveTelegramNotification(ctx, r, 55, RemoteUploadCompleted, 0)
		}
	}
	if jobs, _ := c.ListImportJobs(ctx, "telegram", "", 0, 30); len(jobs) != 2 {
		t.Fatalf("duplicate created extra job: %d", len(jobs))
	}
	_ = c.InvalidateMissingTelegramVideo(ctx, 123, "saved")
	enqueueTG(t, c, 5, "saved", "replacement")
	receipts, _ = c.PendingTelegramReceipts(ctx, 123)
	found := false
	for _, r := range receipts {
		if r.MessageID == 5 {
			found = true
			if r.JobID != "replacement" || len(r.DuplicateJobIDs) != 0 {
				t.Fatalf("invalidated video skipped: %+v", r)
			}
		}
	}
	if !found {
		t.Fatal("missing replacement receipt")
	}

	// Shared group deduplication works identically across link and forwarded media groups.
	for _, kind := range []string{"link", "forward"} {
		t.Run(kind, func(t *testing.T) {
			cg := openTelegramCatalog(t)
			completeTGJob(t, cg, 1, "saved-a")
			inputs := tgLinkedImports()
			var group TelegramMediaGroup
			if kind == "forward" {
				_ = cg.StageTelegramMediaGroupUpdate(ctx, tgAlbumUpdate(10))
				_ = cg.StageTelegramMediaGroupUpdate(ctx, tgAlbumUpdate(11))
				group = tgPendingAlbum(t, cg)
				inputs = tgAlbumImports(group)
			}
			inputs[0].Source.UniqueID = "saved-a"
			if kind == "link" {
				if err := cg.AcceptTelegramMediaLink(ctx, TelegramReceipt{BotID: 123, ChatID: 42, SenderID: 42, MessageID: 10, UpdateID: 10}, inputs, 100); err != nil {
					t.Fatal(err)
				}
			} else if ok, err := cg.AcceptTelegramMediaGroup(ctx, group, inputs, 100); err != nil || !ok {
				t.Fatalf("forward group = %v err=%v", ok, err)
			}
			recs, _ := cg.PendingTelegramReceipts(ctx, 123)
			matched := false
			for _, r := range recs {
				if r.MessageID == 10 {
					matched = true
					if len(r.JobIDs) != 2 || !slices.Equal(r.DuplicateJobIDs, []string{"saved-a"}) {
						t.Fatalf("group duplicate metadata = %+v", r)
					}
				}
			}
			if !matched {
				t.Fatal("missing group receipt")
			}
		})
	}
}

func TestTelegramMediaGroupOrderingPersistenceAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Arrival order wins over opaque negative update IDs when taking limited queue capacity.
	c := openTelegramCatalog(t)
	for _, id := range []int64{100, 101, 200, 201, 50, 51} {
		u := tgAlbumUpdate(id)
		u.UpdateID, u.MediaGroupID = -id, fmt.Sprint(id/100)
		_ = c.StageTelegramMediaGroupUpdate(ctx, u)
	}
	execSQL(t, c, `UPDATE telegram_media_group_updates SET received_at=CASE WHEN message_id<100 THEN 20 ELSE 10 END`)
	groups, err := c.PendingTelegramMediaGroups(ctx, 123, time.UnixMilli(30))
	if err != nil || len(groups) != 3 || groups[0].ID != "1" || groups[1].ID != "2" || groups[2].ID != "0" {
		t.Fatalf("group order = %+v err=%v", groups, err)
	}
	for _, g := range groups {
		if ok, err := c.AcceptTelegramMediaGroup(ctx, g, tgAlbumImports(g), 2); err != nil || !ok {
			t.Fatalf("accept group %s: %v %v", g.ID, ok, err)
		}
	}
	if jobs, _ := c.ListImportJobs(ctx, "telegram", "", 0, 30); len(jobs) != 2 {
		t.Fatalf("queue cap violated: %+v", jobs)
	}

	// Media group inbox survives reopen, ignores replayed update payloads, and isolates bot/chat identity.
	path := filepath.Join(t.TempDir(), "mg.db")
	c2 := openTestCatalogAt(t, path)
	_, _ = c2.TelegramPaused(ctx, 123)
	_, _ = c2.TelegramPaused(ctx, 456)
	for _, u := range []TelegramMediaGroupUpdate{
		tgAlbumUpdate(1), tgAlbumUpdate(2),
		{BotID: 123, ChatID: 43, UpdateID: 3, MessageID: 1, MediaGroupID: "album", Payload: "other-chat"},
		{BotID: 456, ChatID: 42, UpdateID: 1, MessageID: 1, MediaGroupID: "album", Payload: "other-bot"},
	} {
		_ = c2.StageTelegramMediaGroupUpdate(ctx, u)
	}
	_ = c2.Close()

	c2 = openTestCatalogAt(t, path)
	execSQL(t, c2, `UPDATE telegram_media_group_updates SET received_at=1`)
	dup := tgAlbumUpdate(1)
	dup.Payload = "must not overwrite"
	_ = c2.StageTelegramMediaGroupUpdate(ctx, dup)

	g123, err := c2.PendingTelegramMediaGroups(ctx, 123, time.UnixMilli(2))
	if err != nil || len(g123) != 2 || len(g123[0].Updates) != 2 || g123[0].Updates[0].Payload != tgAlbumUpdate(1).Payload {
		t.Fatalf("bot 123 groups = %+v err=%v", g123, err)
	}
	if g456, err := c2.PendingTelegramMediaGroups(ctx, 456, time.UnixMilli(2)); err != nil || len(g456) != 1 || len(g456[0].Updates) != 1 {
		t.Fatalf("bot 456 groups = %+v err=%v", g456, err)
	}
}

func TestTelegramMediaGroupAdmissionAtomicityAndLateMembers(t *testing.T) {
	t.Parallel()
	c := openTelegramCatalog(t)
	ctx := context.Background()

	// Late arriving member invalidates stale snapshot until re-read.
	_ = c.StageTelegramMediaGroupUpdate(ctx, tgAlbumUpdate(1))
	staleSnap := tgPendingAlbum(t, c)
	_ = c.StageTelegramMediaGroupUpdate(ctx, tgAlbumUpdate(2))
	if ok, err := c.AcceptTelegramMediaGroup(ctx, staleSnap, tgAlbumImports(staleSnap), 100); err != nil || ok {
		t.Fatalf("stale snapshot admitted: %v %v", ok, err)
	}

	// Mid-album insertion failure rolls back all jobs/receipts/files and keeps buffered updates.
	group := tgPendingAlbum(t, c)
	badImports := tgAlbumImports(group)
	badImports[1].ID = badImports[0].ID
	if ok, err := c.AcceptTelegramMediaGroup(ctx, group, badImports, 100); err == nil || ok {
		t.Fatal("expected rollback on duplicate task ID")
	}
	for _, tbl := range []string{"remote_upload_jobs", "telegram_receipts", "telegram_files"} {
		var n int
		if err := c.db.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("partial album left in %s: %d", tbl, n)
		}
	}

	// Clean admission commits atomically, creates 1 group receipt, and ignores re-admission / re-staging.
	if ok, err := c.AcceptTelegramMediaGroup(ctx, group, tgAlbumImports(group), 100); err != nil || !ok {
		t.Fatalf("clean album admission = %v err=%v", ok, err)
	}
	if recs, _ := c.PendingTelegramReceipts(ctx, 123); len(recs) != 1 || !slices.Equal(recs[0].JobIDs, []string{"job-1", "job-2"}) {
		t.Fatalf("group receipt = %+v", recs)
	}
	if ok, err := c.AcceptTelegramMediaGroup(ctx, group, tgAlbumImports(group), 100); err != nil || ok {
		t.Fatalf("duplicate album admission = %v err=%v", ok, err)
	}
	_ = c.StageTelegramMediaGroupUpdate(ctx, tgAlbumUpdate(1))
	if pending, _ := c.PendingTelegramMediaGroups(ctx, 123, time.Now().Add(time.Hour)); len(pending) != 0 {
		t.Fatalf("completed update re-staged: %+v", pending)
	}
}

func TestTelegramLinkedAlbumAdmissionTrackingAndRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Atomic failure, queue-full rejection, and deduplicated link submission.
	for _, mode := range []string{"accepted", "queue full", "duplicate ID"} {
		t.Run(mode, func(t *testing.T) {
			c := openTelegramCatalog(t)
			inputs := tgLinkedImports()
			r := TelegramReceipt{BotID: 123, ChatID: 42, SenderID: 42, MessageID: 7, UpdateID: -7}
			limit := 100
			if mode == "queue full" {
				limit = 1
			}
			if mode == "duplicate ID" {
				inputs[1].ID = inputs[0].ID
			}
			err := c.AcceptTelegramMediaLink(ctx, r, inputs, limit)
			if (mode == "duplicate ID") != (err != nil) {
				t.Fatalf("mode=%s err=%v", mode, err)
			}
			if mode == "accepted" {
				r.MessageID, r.UpdateID = 8, -8
				inputs[0].ID, inputs[1].ID = "retry-1", "retry-2"
				if err := c.AcceptTelegramMediaLink(ctx, r, inputs, limit); err != nil {
					t.Fatal(err)
				}
			}
			wantJobs := map[string]int{"accepted": 2, "queue full": 0, "duplicate ID": 0}[mode]
			var jobs int
			_ = c.db.QueryRow(`SELECT COUNT(*) FROM remote_upload_jobs`).Scan(&jobs)
			if jobs != wantJobs {
				t.Fatalf("jobs=%d, want %d", jobs, wantJobs)
			}
			if mode == "queue full" {
				if recs, _ := c.PendingTelegramReceipts(ctx, 123); len(recs) != 1 || recs[0].Response != TelegramResponseQueueFull {
					t.Fatalf("queue full receipt = %+v", recs)
				}
			}
		})
	}

	// Linked album receipt tracks all members, stops when all terminal, resumes on retry, and resists compaction while active.
	c := openTelegramCatalog(t)
	_ = c.AcceptTelegramMediaLink(ctx, TelegramReceipt{BotID: 123, ChatID: 42, SenderID: 42, MessageID: 7, UpdateID: -7}, tgLinkedImports(), 100)
	recs, _ := c.PendingTelegramReceipts(ctx, 123)
	r := recs[0]
	_ = c.FailRemoteUploadJob(ctx, "linked-1", "err1")
	_ = c.FailRemoteUploadJob(ctx, "linked-2", "err2")
	_ = c.SaveTelegramNotification(ctx, r, 55, "group:terminal", 0)
	execSQL(t, c, `UPDATE telegram_receipts SET next_attempt=0`)
	if pending, _ := c.PendingTelegramReceipts(ctx, 123); len(pending) != 0 {
		t.Fatalf("terminal group kept notifying: %+v", pending)
	}
	if err := c.RetryTelegramImport(ctx, "linked-2", 123); err != nil {
		t.Fatal(err)
	}
	execSQL(t, c, `UPDATE telegram_receipts SET created_at=1`)
	_ = c.CompactTelegramHistory(ctx, time.Now().Add(-time.Hour))
	if pending, _ := c.PendingTelegramReceipts(ctx, 123); len(pending) != 1 || pending[0].ReplyID != 55 {
		t.Fatalf("active retried group lost after compaction: %+v", pending)
	}
}
