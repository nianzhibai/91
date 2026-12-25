package applog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T, dir string, maxBytes int64, retentionDays int) *Store {
	t.Helper()
	store, err := Open(StoreConfig{
		Directory:         dir,
		MaxTotalSizeBytes: maxBytes,
		RetentionDays:     retentionDays,
		LevelFunc:         func() Level { return LevelInfo },
	})
	if err != nil {
		t.Fatalf("open log store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func appendTestRecord(t *testing.T, store *Store, rec Record) int64 {
	t.Helper()
	id, err := store.Append(context.Background(), rec)
	if err != nil {
		t.Fatalf("append log record: %v", err)
	}
	return id
}

func TestStoreRestartAndCorruptDBRecovery(t *testing.T) {
	dir := t.TempDir()
	store := openTestStore(t, dir, 4<<20, 14)

	id1 := appendTestRecord(t, store, Record{
		Source: SourceApp, Level: LevelInfo, Component: ComponentScan,
		DriveID: "drive-1", Message: "scan ready", Attrs: map[string]any{"scanned": 5},
	})
	id2 := appendTestRecord(t, store, Record{
		Source: SourceHTTP, Level: LevelInfo,
		HTTP: &HTTPRecord{Method: MethodPOST, Path: "/api/videos", Status: 201, Bytes: 42, DurationMs: 2.5, Remote: "127.0.0.1"},
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, dir, 4<<20, 14)
	snap, err := reopened.Query(context.Background(), Query{Limit: 10})
	if err != nil || len(snap.Entries) != 2 || snap.Entries[0].ID != id1 || snap.Entries[1].ID != id2 {
		t.Fatalf("reopened entries = %+v, err=%v", snap, err)
	}
	if id3 := appendTestRecord(t, reopened, Record{Level: LevelInfo, Message: "after restart"}); id3 != id2+1 {
		t.Fatalf("id after restart = %d, want %d", id3, id2+1)
	}

	corruptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptDir, dbFileName), []byte("not a valid sqlite database file"), 0o640); err != nil {
		t.Fatal(err)
	}
	recovered := openTestStore(t, corruptDir, 4<<20, 0)
	appendTestRecord(t, recovered, Record{Level: LevelInfo, Message: "recovered"})
	snap, err = recovered.Query(context.Background(), Query{Limit: 10})
	if err != nil || len(snap.Entries) != 1 || snap.Entries[0].Message != "recovered" {
		t.Fatalf("recovered store = %+v, err=%v", snap, err)
	}
	entries, _ := os.ReadDir(corruptDir)
	foundBackup := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), dbFileName+".corrupt-") {
			foundBackup = true
		}
	}
	if !foundBackup {
		t.Fatal("expected corrupt db backup file to be preserved")
	}
}

func TestStoreMigratesLegacyComponentsAndRebuildsFTS(t *testing.T) {
	dir := t.TempDir()
	store := openTestStore(t, dir, 4<<20, 0)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", filepath.Join(dir, dbFileName))
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct{ component, message string }{
		{"thumbnail-maintenance", "reconciled local thumbnails"},
		{"p115", "list cooling down"},
		{"dedupe-maintenance", "duplicate merged"},
		{"logging", "runtime log store enabled"},
	} {
		if _, err := rawDB.Exec(
			`INSERT INTO logs(id, ts_ns, level, source, component, message) VALUES(?, ?, 'info', 'app', ?, ?)`,
			i+1, int64(1700000000+i)*1e9, row.component, row.message,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, dir, 4<<20, 0)
	meta, err := reopened.Meta(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantComponents := []string{ComponentDrive, ComponentMedia, ComponentCatalog, ComponentServer}
	if !slices.Equal(meta.Components, wantComponents) {
		t.Fatalf("migrated meta.Components = %v, want %v", meta.Components, wantComponents)
	}
	snap, err := reopened.Query(context.Background(), Query{Components: []string{ComponentDrive, ComponentMedia}})
	if err != nil || len(snap.Entries) != 2 {
		t.Fatalf("multi-component query after migration = %+v, err=%v", snap, err)
	}
	ftsSnap, err := reopened.Query(context.Background(), Query{Search: "catalog"})
	if err != nil || len(ftsSnap.Entries) != 1 || ftsSnap.Entries[0].Component != ComponentCatalog {
		t.Fatalf("FTS5 query for migrated component = %+v, err=%v", ftsSnap, err)
	}
}

func TestStoreMultiFieldQueriesFTS5AndPagination(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 8<<20, 0)
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

	appendTestRecord(t, store, Record{
		Timestamp: base, Source: SourceApp, Level: LevelInfo,
		Component: ComponentScan, DriveID: "drive-a", TaskID: "task-1", Message: "Scan started for 元胞自动机",
	})
	appendTestRecord(t, store, Record{
		Timestamp: base.Add(time.Minute), Source: SourceApp, Level: LevelError,
		Component: ComponentMedia, DriveID: "drive-b", VideoID: "vid-99", Error: "ffmpeg timeout exceeded", Message: "Preview generation failed",
	})
	appendTestRecord(t, store, Record{
		Timestamp: base.Add(2 * time.Minute), Source: SourceHTTP, Level: LevelWarn, RequestID: "req-404",
		HTTP: &HTTPRecord{Method: MethodGET, Path: "/api/video/vid-99", Status: 404, Bytes: 20, DurationMs: 1250.5, Remote: "10.0.0.2"},
	})
	appendTestRecord(t, store, Record{
		Timestamp: base.Add(3 * time.Minute), Source: SourceHTTP, Level: LevelError, RequestID: "req-500",
		HTTP: &HTTPRecord{Method: MethodPOST, Path: "/admin/api/drives", Status: 502, Bytes: 60, DurationMs: 55.2, Remote: "10.0.0.3"},
	})

	ctx := context.Background()
	if snap, err := store.Query(ctx, Query{Levels: []Level{LevelWarn, LevelError}}); err != nil || len(snap.Entries) != 3 {
		t.Fatalf("warn+error = %+v, err=%v", snap, err)
	}
	if snap, err := store.Query(ctx, Query{Components: []string{ComponentMedia}, DriveID: "drive-b"}); err != nil || len(snap.Entries) != 1 || snap.Entries[0].VideoID != "vid-99" {
		t.Fatalf("component+drive = %+v, err=%v", snap, err)
	}
	if snap, err := store.Query(ctx, Query{Components: []string{ComponentScan, ComponentMedia}}); err != nil || len(snap.Entries) != 2 {
		t.Fatalf("multi-component = %+v, err=%v", snap, err)
	}
	if snap, err := store.Query(ctx, Query{StatusMin: 400, StatusMax: 499, MinDurationMs: 1000}); err != nil || len(snap.Entries) != 1 || snap.Entries[0].RequestID != "req-404" {
		t.Fatalf("status+duration = %+v, err=%v", snap, err)
	}
	for _, q := range []string{"元胞自", "timeout", "vid-99", "404", "元胞"} {
		if snap, err := store.Query(ctx, Query{Search: q}); err != nil || len(snap.Entries) == 0 {
			t.Fatalf("search %q = %+v, err=%v", q, snap, err)
		}
	}
	if snap, err := store.Query(ctx, Query{From: base.Add(30 * time.Second), To: base.Add(150 * time.Second)}); err != nil || len(snap.Entries) != 2 {
		t.Fatalf("time range = %+v, err=%v", snap, err)
	}

	pagedStore := openTestStore(t, t.TempDir(), 8<<20, 0)
	for i := 1; i <= 25; i++ {
		appendTestRecord(t, pagedStore, Record{Level: LevelInfo, Message: fmt.Sprintf("msg-%02d", i)})
	}
	var before int64
	seen := make(map[int64]bool)
	for {
		page, err := pagedStore.Query(ctx, Query{Limit: 10, Before: before})
		if err != nil {
			t.Fatal(err)
		}
		for i, e := range page.Entries {
			if seen[e.ID] || (i > 0 && e.ID <= page.Entries[i-1].ID) {
				t.Fatalf("invalid page ordering/dup: %+v", page.Entries)
			}
			seen[e.ID] = true
		}
		if !page.HasMore {
			break
		}
		before = page.NextBefore
	}
	if len(seen) != 25 {
		t.Fatalf("paged total = %d, want 25", len(seen))
	}
	if page, err := pagedStore.Query(ctx, Query{Limit: 10, After: 20}); err != nil || len(page.Entries) != 5 || page.Entries[0].ID != 21 || page.Entries[4].ID != 25 || page.HasMore {
		t.Fatalf("after page = %+v, err=%v", page, err)
	}
}

func TestStoreRetentionMaxSizeBudgetAndClear(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, t.TempDir(), 4<<20, 7)
	now := time.Now().UTC()
	appendTestRecord(t, store, Record{Timestamp: now.Add(-10 * 24 * time.Hour), Component: "old", Level: LevelInfo, Message: "expired"})
	appendTestRecord(t, store, Record{Timestamp: now, Component: ComponentScan, Level: LevelInfo, Message: "fresh"})

	if err := store.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, err := store.Query(ctx, Query{Limit: 10}); err != nil || len(snap.Entries) != 1 || snap.Entries[0].Message != "fresh" {
		t.Fatalf("after retention prune = %+v, err=%v", snap, err)
	}
	meta, err := store.Meta(ctx)
	if err != nil || meta.TotalCount != 1 || meta.StorageBytes <= 0 || meta.MaxStorageBytes != 4<<20 ||
		meta.RetentionDays != 7 || meta.Level != LevelInfo || !slices.Equal(meta.Components, []string{ComponentScan}) {
		t.Fatalf("meta = %+v, err=%v", meta, err)
	}
	if err := store.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, err := store.Query(ctx, Query{Limit: 10}); err != nil || len(snap.Entries) != 0 {
		t.Fatalf("after clear = %+v, err=%v", snap, err)
	}

	budgetStore := openTestStore(t, t.TempDir(), 160*1024, 0)
	payload := strings.Repeat("diagnostic-payload-", 40)
	for i := 0; i < 600; i++ {
		budgetStore.Submit(Record{Level: LevelInfo, Component: "stress", Message: fmt.Sprintf("entry-%04d %s", i, payload)})
	}
	if err := budgetStore.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if bMeta, err := budgetStore.Meta(ctx); err != nil || bMeta.TotalCount >= 600 {
		t.Fatalf("expected pruning to remove oldest rows, meta=%+v err=%v", bMeta, err)
	}

	// Verify FTS5 delete tombstones are compacted before dropping live logs:
	// expire a wave of unique-trigram records so logs_fts_data grows well past
	// the empty-schema + SHM baseline, then enforce a budget below the bloated
	// size that would wipe the remaining fresh rows if tombstones stayed.
	ftsDir := t.TempDir()
	ftsStore := openTestStore(t, ftsDir, 16<<20, 7)
	expiredAt := now.Add(-10 * 24 * time.Hour)
	for i := 0; i < 1500; i++ {
		u := uint64(i)
		ftsStore.Submit(Record{
			Timestamp: expiredAt,
			Level:     LevelInfo,
			Component: ComponentScan,
			RequestID: fmt.Sprintf("req-%08x-%08x", u*7919, u*104729),
			Message:   fmt.Sprintf("expired-trigram-%06d-%08x-%08x-%08x-%08x", i, u*31337, u*65537, u*2654435761, u*2246822519),
		})
	}
	const freshCount = 20
	for i := 0; i < freshCount; i++ {
		ftsStore.Submit(Record{
			Timestamp: now,
			Level:     LevelInfo,
			Component: ComponentMedia,
			Message:   fmt.Sprintf("fresh-keep-%02d unique-token", i),
		})
	}
	if err := ftsStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Delete expired rows directly inside SQLite first (without optimize) so
	// logs_fts_data retains its trigram delete tombstones, then tighten the
	// size budget directly (without SetLimits' hidden prune) and call Prune().
	if _, err := ftsStore.writeDB.Exec(`DELETE FROM logs WHERE ts_ns < ?`, now.Add(-24*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	ftsStore.invalidateMetaCache()
	_, _ = ftsStore.writeDB.Exec(`PRAGMA incremental_vacuum`)
	_, _ = ftsStore.writeDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	bloatedBytes := ftsStore.storageBytes()
	budget := bloatedBytes / 2
	ftsStore.limitsMu.Lock()
	ftsStore.maxTotalSizeBytes = budget
	ftsStore.limitsMu.Unlock()
	if err := ftsStore.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	ftsMeta, err := ftsStore.Meta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ftsMeta.TotalCount != freshCount {
		t.Fatalf("live rows after FTS compaction prune = %d, want %d (bloated=%d budget=%d after=%d)",
			ftsMeta.TotalCount, freshCount, bloatedBytes, budget, ftsMeta.StorageBytes)
	}
	if ftsMeta.StorageBytes > budget {
		t.Fatalf("expected FTS compaction to reclaim disk bytes below budget=%d: before=%d after=%d", budget, bloatedBytes, ftsMeta.StorageBytes)
	}
	if snap, err := ftsStore.Query(ctx, Query{Search: "unique-token", Limit: 50}); err != nil || len(snap.Entries) != freshCount {
		t.Fatalf("FTS5 search after compaction = %d entries, err=%v; want %d", len(snap.Entries), err, freshCount)
	}

	// Verify a slow concurrent reader pinning the WAL neither stalls Prune()
	// nor causes live logs to be deleted due to uncheckpointed WAL bytes.
	pinStore := openTestStore(t, t.TempDir(), 16<<20, 7)
	const pinFresh = 400
	for i := 0; i < pinFresh; i++ {
		u := uint64(i)
		pinStore.Submit(Record{
			Timestamp: now,
			Level:     LevelInfo,
			Component: ComponentScan,
			Message:   fmt.Sprintf("pinned-fresh-%04d-%08x-%08x", i, u*2654435761, u*2246822519),
		})
	}
	pinStore.Submit(Record{Timestamp: expiredAt, Level: LevelInfo, Component: ComponentScan, Message: "pinned-expired"})
	if err := pinStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Pin WAL with an active read transaction on readDB, then write enough WAL
	// frames so storageBytes() exceeds a comfortable live-data budget.
	readTx, err := pinStore.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var pinCount int64
	if err := readTx.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&pinCount); err != nil {
		_ = readTx.Rollback()
		t.Fatal(err)
	}
	liveBudget := pinStore.storageBytes() + 64*1024
	for i := 0; i < 400; i++ {
		u := uint64(i + 10000)
		pinStore.Submit(Record{
			Timestamp: now,
			Level:     LevelInfo,
			Component: ComponentMedia,
			Message:   fmt.Sprintf("wal-pinned-wave-%04d-%08x-%08x", i, u*2654435761, u*2246822519),
		})
	}
	if err := pinStore.Flush(ctx); err != nil {
		_ = readTx.Rollback()
		t.Fatal(err)
	}
	pinStore.limitsMu.Lock()
	pinStore.maxTotalSizeBytes = liveBudget
	pinStore.limitsMu.Unlock()
	pruneStart := time.Now()
	if err := pinStore.Prune(ctx); err != nil {
		_ = readTx.Rollback()
		t.Fatal(err)
	}
	if elapsed := time.Since(pruneStart); elapsed > 2*time.Second {
		_ = readTx.Rollback()
		t.Fatalf("Prune() stalled %v while WAL was pinned by reader", elapsed)
	}
	_ = readTx.Rollback()
	if pinMeta, err := pinStore.Meta(ctx); err != nil || pinMeta.TotalCount != pinFresh+400 {
		t.Fatalf("fresh rows deleted while WAL was pinned: got %d, want %d (err=%v)", pinMeta.TotalCount, pinFresh+400, err)
	}

	// Verify SQLITE_FULL during FTS optimize still falls back to size-budget
	// row deletion instead of wedging pruning indefinitely.
	fullStore := openTestStore(t, t.TempDir(), 16<<20, 0)
	for i := 0; i < 500; i++ {
		u := uint64(i)
		fullStore.Submit(Record{
			Timestamp: now,
			Level:     LevelInfo,
			Component: ComponentScan,
			Message:   fmt.Sprintf("full-disk-%04d-%08x-%08x-%s", i, u*2654435761, u*2246822519, strings.Repeat("x", 120)),
		})
	}
	if err := fullStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fullStore.writeDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	var curPages int64
	if err := fullStore.writeDB.QueryRow(`PRAGMA page_count`).Scan(&curPages); err != nil {
		t.Fatal(err)
	}
	// Cap max_page_count with small headroom so FTS optimize (which merges all
	// segments) hits SQLITE_FULL while deleting oldest rows + incremental_vacuum
	// still succeeds and recovers the size budget.
	if _, err := fullStore.writeDB.Exec(fmt.Sprintf(`PRAGMA max_page_count = %d`, curPages+16)); err != nil {
		t.Fatal(err)
	}
	fullBudget := fullStore.storageBytes() - 16*1024
	fullStore.limitsMu.Lock()
	fullStore.maxTotalSizeBytes = fullBudget
	fullStore.limitsMu.Unlock()
	if err := fullStore.Prune(ctx); err != nil {
		t.Fatalf("Prune() failed instead of falling back under tight max_page_count: %v", err)
	}
	if fullMeta, err := fullStore.Meta(ctx); err != nil || fullMeta.TotalCount >= 500 || fullMeta.StorageBytes > fullBudget || fullMeta.WriteHealth.FailedWrites == 0 {
		t.Fatalf("expected fallback budget recovery + recorded optimize warning under SQLITE_FULL: meta=%+v budget=%d err=%v", fullMeta, fullBudget, err)
	}
}

func TestStoreSubscribeAndExport(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 4<<20, 0)
	ch, cancel := store.Subscribe(Query{Levels: []Level{LevelError}, Components: []string{"preview", ComponentCrawler}})
	defer cancel()

	store.Submit(Record{Level: LevelInfo, Component: ComponentMedia, Message: "ignored info"})
	store.Submit(Record{Level: LevelError, Component: ComponentScan, Message: "ignored component"})
	expectedID := store.Submit(Record{
		Source: SourceApp, Level: LevelError, Component: ComponentMedia,
		DriveID: "drive-1", Message: "failed job", Error: "boom",
	})

	select {
	case got := <-ch:
		if got.ID != expectedID || got.Component != ComponentMedia || got.Message != "failed job" {
			t.Fatalf("live event = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live record")
	}

	var textBuf, jsonlBuf bytes.Buffer
	if err := store.Export(context.Background(), Query{Levels: []Level{LevelError}, Components: []string{ComponentMedia}}, "text", &textBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textBuf.String(), "[media]") || !strings.Contains(textBuf.String(), "driveId=drive-1") || !strings.Contains(textBuf.String(), "error=boom") {
		t.Fatalf("text export = %q", textBuf.String())
	}
	if err := store.Export(context.Background(), Query{Components: []string{ComponentMedia}, Levels: []Level{LevelError}}, "jsonl", &jsonlBuf); err != nil {
		t.Fatal(err)
	}
	var decoded Record
	if err := json.Unmarshal(bytes.TrimSpace(jsonlBuf.Bytes()), &decoded); err != nil || decoded.Component != ComponentMedia || decoded.Error != "boom" {
		t.Fatalf("jsonl export = %+v, err=%v", decoded, err)
	}
}

func TestStoreConcurrentWritesAndQueries(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 16<<20, 0)
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				store.Submit(Record{Level: LevelInfo, Component: "worker", Message: fmt.Sprintf("worker-%d line-%d", w, i)})
				if i%10 == 0 {
					_, _ = store.Query(context.Background(), Query{Limit: 20, Search: "line"})
				}
			}
		}(worker)
	}
	wg.Wait()
	if snap, err := store.Query(context.Background(), Query{Limit: 500}); err != nil || len(snap.Entries) != 300 {
		t.Fatalf("entries = %d, err=%v; want 300", len(snap.Entries), err)
	}
}
