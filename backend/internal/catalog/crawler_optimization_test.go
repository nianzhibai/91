package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	_ "modernc.org/sqlite"
)

func TestCrawlerPrefixCollisionDoesNotCrossContaminate(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	// Seed two crawlers where one drive ID is a strict prefix of the other.
	for _, id := range []string{"crawler-demo", "crawler-demo-2"} {
		if err := cat.UpsertDrive(ctx, &Drive{
			ID: id, Kind: "scriptcrawler", Name: id, RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/" + id + ".py"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	shortLegacy := &Video{
		ID: "scriptcrawler-crawler-demo-legacy1", DriveID: "crawler-demo", FileID: "legacy1.mp4",
		Title: "Short legacy", Size: 100, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := cat.UpsertVideo(ctx, shortLegacy); err != nil {
		t.Fatal(err)
	}

	longV3 := &Video{
		ID: "scriptcrawler-crawler-demo-2-v3~" + strings.Repeat("a", 64), DriveID: "remote-drive", FileID: "remote-1",
		Title: "Long v3 migrated", Size: 200, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := cat.ImportCrawlerVideo(ctx, &Video{
		ID: longV3.ID, DriveID: "crawler-demo-2", FileID: "v3~" + strings.Repeat("a", 64) + ".mp4",
		Title: longV3.Title, Size: longV3.Size, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}, "src-2", "key-2"); err != nil {
		t.Fatal(err)
	}

	// Simulate a migrated v3 video from a third deleted crawler whose ID also extended crawler-demo.
	deletedSiblingV3 := &Video{
		ID: "scriptcrawler-crawler-demo-3-v3~" + strings.Repeat("b", 64), DriveID: "remote-drive", FileID: "remote-3",
		Title: "Deleted sibling v3", Size: 300, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := cat.UpsertVideo(ctx, deletedSiblingV3); err != nil {
		t.Fatal(err)
	}

	// Backfill on the shorter crawler must only index its own legacy video.
	if err := cat.BackfillCrawlerSources(ctx, "crawler-demo"); err != nil {
		t.Fatal(err)
	}
	seenShort, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "crawler-demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(seenShort) != 1 || seenShort[0] != "legacy1" {
		t.Fatalf("short crawler seen sources = %v, want [legacy1] only", seenShort)
	}

	// Asset counts for crawler-demo must not include crawler-demo-2 or deleted crawler-demo-3.
	assets, err := cat.CountCrawlerAssets(ctx, "crawler-demo", []string{"scriptcrawler-crawler-demo-"})
	if err != nil {
		t.Fatal(err)
	}
	if assets.Total != 1 || assets.Local != 1 || assets.Migrated != 0 {
		t.Fatalf("short crawler assets = %+v, want total=1 local=1 migrated=0", assets)
	}

	// Prefix tagging for crawler-demo must not tag crawler-demo-2 or deleted crawler-demo-3.
	tagged, err := cat.EnsureCrawlerTagForVideoIDPrefix(ctx, "scriptcrawler-crawler-demo-", "Demo Tag")
	if err != nil {
		t.Fatal(err)
	}
	if tagged != 1 {
		t.Fatalf("tagged count = %d, want 1", tagged)
	}

	// Verify one-time repair migration cleans historical colliding seen rows.
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-demo", "2-v3~"+strings.Repeat("a", 64), "imported", longV3.ID, "", 200); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingCrawlerPrefixCollisionRepaired); err != nil {
		t.Fatal(err)
	}
	removed, err := cat.repairCollidingCrawlerSeenSourcesOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("repaired colliding rows = %d, want 1", removed)
	}
}

func TestCrawlerHotQueriesUseIndexes(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	explain := func(query string, args ...any) string {
		rows, err := cat.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, " | ")
	}

	nearPlan := explain(`SELECT id FROM videos WHERE id != ? AND `+duplicateLookupScope+` AND `+contentVerifiedWhere+` AND `+currentSignatureWhere+` AND duration_seconds BETWEEN ? AND ? ORDER BY ABS(duration_seconds - ?) ASC LIMIT ?`,
		"v1", 58, 62, 60, 200)
	if !strings.Contains(nearPlan, "idx_videos_duration") {
		t.Fatalf("near-duration plan did not use idx_videos_duration: %s", nearPlan)
	}

	uploadPlan := explain(`SELECT id FROM videos WHERE drive_id = ? AND COALESCE(hidden, 0) = 0 AND id > ? AND rowid <= ? ORDER BY id LIMIT ?`,
		"crawler-1", "", 1000, 50)
	if !strings.Contains(uploadPlan, "idx_videos_crawler_upload") {
		t.Fatalf("upload candidates plan did not use idx_videos_crawler_upload: %s", uploadPlan)
	}

	childPlan := explain(`SELECT result FROM crawler_upload_tasks WHERE parent_task_id = ?`, "task-1")
	if !strings.Contains(childPlan, "idx_crawler_upload_parent") {
		t.Fatalf("child upload lookup plan did not use idx_crawler_upload_parent: %s", childPlan)
	}
}

func TestAdmitCrawlerVideoPersistsSignatureAndBlocksExactDuplicate(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	now := time.Now()
	fp := dedupe.SampledFingerprintPrefix + strings.Repeat("1", 64)
	sig := &mediasig.Signature{
		Duration: 60 * time.Second,
		Frames: []mediasig.Frame{
			{At: 5 * time.Second, Window: 0, Hash: 0x1234, Informative: true},
		},
	}

	first := &Video{
		ID: "scriptcrawler-c1-v3~one", DriveID: "c1", FileID: "v3~one.mp4", FileName: "v3~one.mp4",
		Title: "First", Size: 1024, DurationSeconds: 60, SampledSHA256: fp, FingerprintStatus: "ready",
		PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	outcome, err := cat.AdmitCrawlerVideo(ctx, first, "src-1", "key-1", CrawlerAdmissionOptions{
		Signature:         sig,
		SignatureComplete: true,
	})
	if err != nil || outcome != CrawlerAdmissionAdded {
		t.Fatalf("first admit = %s err=%v, want added", outcome, err)
	}
	stored, err := cat.GetVideo(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.MediaStatus != "ready" {
		t.Fatalf("stored MediaStatus = %q, want ready", stored.MediaStatus)
	}
	if stored.MediaWants(false).Any() {
		t.Fatalf("previews off MediaWants = %+v, want none when signature is already persisted", stored.MediaWants(false))
	}
	if wants := stored.MediaWants(true); !wants.Teaser || wants.Signature {
		t.Fatalf("previews on MediaWants = %+v, want Teaser=true Signature=false", wants)
	}
	sigs, err := cat.LoadVideoSignatures(ctx, []string{first.ID})
	if err != nil || sigs[first.ID] == nil {
		t.Fatalf("persisted signature missing: %v %v", sigs, err)
	}

	// Second distinct crawler admitting exact same fingerprint must be rejected atomically.
	second := &Video{
		ID: "scriptcrawler-c2-v3~two", DriveID: "c2", FileID: "v3~two.mp4", FileName: "v3~two.mp4",
		Title: "Second", Size: 1024, DurationSeconds: 60, SampledSHA256: fp, FingerprintStatus: "ready",
		PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	outcome, err = cat.AdmitCrawlerVideo(ctx, second, "src-2", "key-2", CrawlerAdmissionOptions{})
	if err != nil || outcome != CrawlerAdmissionDuplicate {
		t.Fatalf("duplicate admit = %s err=%v, want duplicate", outcome, err)
	}
	if _, err := cat.GetVideo(ctx, second.ID); err == nil {
		t.Fatal("duplicate video should not be inserted")
	}
}

func TestLookupTagLabelsAndBindCrawlerDiscoveriesBatch(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	if _, err := cat.EnsureTag(ctx, "Action", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.EnsureTag(ctx, "中文标签", "user"); err != nil {
		t.Fatal(err)
	}
	found, err := cat.LookupTagLabels(ctx, []string{"action", "中文标签", "nonexistent", "ACTION"})
	if err != nil {
		t.Fatal(err)
	}
	if found["action"] != "Action" || found["中文标签"] != "中文标签" || len(found) != 2 {
		t.Fatalf("LookupTagLabels = %#v, want Action and 中文标签", found)
	}

	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "demo", "s1", "imported", "v1", "", 10); err != nil {
		t.Fatal(err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "demo", "s2", "imported", "v2", "", 20); err != nil {
		t.Fatal(err)
	}
	batch := []CrawlerIdentity{
		{DiscoveryKey: "k1", SourceID: "s1"},
		{DiscoveryKey: "k2", SourceID: "s2"},
		{DiscoveryKey: "k3", SourceID: "unseen"},
	}
	if err := cat.BindCrawlerDiscoveries(ctx, "demo", batch); err != nil {
		t.Fatal(err)
	}
	known, err := cat.KnownCrawlerCandidates(ctx, "demo", []CrawlerIdentity{
		{DiscoveryKey: "k1"},
		{DiscoveryKey: "k2"},
		{DiscoveryKey: "k3"},
	})
	if err != nil || !known["k1"] || !known["k2"] || known["k3"] {
		t.Fatalf("known after batch bind = %#v err=%v", known, err)
	}
}

func TestOpenLegacyDatabaseWithoutHiddenColumnCreatesUploadIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Create a legacy videos table predating the hidden column (matching tags_test.go legacy schema).
	if _, err := raw.ExecContext(ctx, `
CREATE TABLE videos (
    id               TEXT PRIMARY KEY,
    drive_id         TEXT NOT NULL,
    file_id          TEXT NOT NULL,
    content_hash     TEXT DEFAULT '',
    parent_id        TEXT,
    title            TEXT NOT NULL,
    author           TEXT,
    tags             TEXT,
    duration_seconds INTEGER DEFAULT 0,
    size_bytes       INTEGER DEFAULT 0,
    ext              TEXT,
    thumbnail_url    TEXT,
    preview_file_id  TEXT,
    preview_local    TEXT,
    preview_status   TEXT DEFAULT 'pending',
    views            INTEGER DEFAULT 0,
    favorites        INTEGER DEFAULT 0,
    comments         INTEGER DEFAULT 0,
    likes            INTEGER DEFAULT 0,
    dislikes         INTEGER DEFAULT 0,
    badges           TEXT,
    published_at     INTEGER NOT NULL DEFAULT 0,
    created_at       INTEGER NOT NULL DEFAULT 0,
    updated_at       INTEGER NOT NULL DEFAULT 0
);`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	cat, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy database without hidden column failed: %v", err)
	}
	defer cat.Close()

	var idxName string
	if err := cat.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_videos_crawler_upload'`).Scan(&idxName); err != nil {
		t.Fatalf("idx_videos_crawler_upload missing after legacy upgrade: %v", err)
	}
}

func TestRepairCollidingSeenSourcesPreservesLegitimateV3TildeSourceID(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "repair.db")
	cat, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"crawler-a", "crawler-b", "crawler-a-2"} {
		if err := cat.UpsertDrive(ctx, &Drive{
			ID: id, Kind: "scriptcrawler", Name: id, RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/" + id + ".py"},
		}); err != nil {
			cat.Close()
			t.Fatal(err)
		}
	}

	now := time.Now()
	legitHash := strings.Repeat("a", 64)
	legitVideoID := "scriptcrawler-crawler-a-v3~" + legitHash
	if err := cat.UpsertVideo(ctx, &Video{
		ID: legitVideoID, DriveID: "crawler-a", FileID: "v3~" + legitHash + ".mp4",
		FileName: "v3~" + legitHash + ".mp4", Title: "Legit", Size: 100,
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		cat.Close()
		t.Fatal(err)
	}
	// Legitimate v3 source_id containing "-v3~", plus a cross-crawler duplicate from crawler-b.
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "series-v3~episode", "imported", legitVideoID, "", 100); err != nil {
		cat.Close()
		t.Fatal(err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-b", "other-src", "duplicate", legitVideoID, "", 100); err != nil {
		cat.Close()
		t.Fatal(err)
	}

	// Spurious legacy backfill row created when crawler-a matched crawler-a-2's v3 video.
	siblingHash := strings.Repeat("b", 64)
	siblingVideoID := "scriptcrawler-crawler-a-2-v3~" + siblingHash
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a-2", "real-src-2", "imported", siblingVideoID, "", 200); err != nil {
		cat.Close()
		t.Fatal(err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "2-v3~"+siblingHash, "imported", siblingVideoID, "", 200); err != nil {
		cat.Close()
		t.Fatal(err)
	}

	// Reset repair marker and re-open to run repairCollidingCrawlerSeenSourcesOnce.
	if _, err := cat.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingCrawlerPrefixCollisionRepaired); err != nil {
		cat.Close()
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}

	cat2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen after resetting repair marker: %v", err)
	}
	defer cat2.Close()

	// Legitimate "series-v3~episode" MUST survive!
	gotSource, err := cat2.CrawlerSourceForVideo(ctx, "crawler-a", legitVideoID)
	if err != nil || gotSource != "series-v3~episode" {
		t.Fatalf("legitimate source_id = %q err=%v, want series-v3~episode", gotSource, err)
	}
	// Spurious colliding backfill row MUST be deleted!
	var bogusCount int
	if err := cat2.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM crawler_seen_sources WHERE drive_id='crawler-a' AND source_id=?`,
		"2-v3~"+siblingHash,
	).Scan(&bogusCount); err != nil || bogusCount != 0 {
		t.Fatalf("bogus colliding backfill row count = %d err=%v, want 0", bogusCount, err)
	}
}

func TestCrossCrawlerDuplicatePreservesOriginalOwnerCountsAndTags(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(t.TempDir(), "crossdup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	for _, id := range []string{"crawler-a", "crawler-b"} {
		if err := cat.UpsertDrive(ctx, &Drive{
			ID: id, Kind: "scriptcrawler", Name: id, RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/" + id + ".py"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	hash := strings.Repeat("c", 64)
	videoID := "scriptcrawler-crawler-a-v3~" + hash
	if err := cat.UpsertVideo(ctx, &Video{
		ID: videoID, DriveID: "crawler-a", FileID: "v3~" + hash + ".mp4",
		FileName: "v3~" + hash + ".mp4", Title: "Owned By A", Size: 512,
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "src-a", "imported", videoID, "", 512); err != nil {
		t.Fatal(err)
	}
	// Crawler B discovers identical content and records a legitimate duplicate pointing to A's video.
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-b", "src-b", "duplicate", videoID, "", 512); err != nil {
		t.Fatal(err)
	}

	countsA, err := cat.CountCrawlerAssets(ctx, "crawler-a", []string{"scriptcrawler-crawler-a-"})
	if err != nil {
		t.Fatal(err)
	}
	if countsA.Total != 1 || countsA.Local != 1 {
		t.Fatalf("crawler-a asset counts dropped after cross-crawler duplicate: %+v, want Total=1 Local=1", countsA)
	}

	exists, err := cat.videoIDPrefixExists(ctx, "scriptcrawler-crawler-a-")
	if err != nil || !exists {
		t.Fatalf("videoIDPrefixExists(crawler-a) = %v err=%v, want true", exists, err)
	}
}

func BenchmarkCrawlerCatalogHotPaths(b *testing.B) {
	ctx := context.Background()
	cat, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer cat.Close()

	now := time.Now()
	sig := &mediasig.Signature{
		Duration: 120 * time.Second,
		Frames:   []mediasig.Frame{{At: 5 * time.Second, Window: 0, Hash: 0xabc, Informative: true}},
	}
	encodedSig, _ := sig.MarshalBinary()
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		driveID := fmt.Sprintf("drive-%d", i%5)
		vid := fmt.Sprintf("video-%05d", i)
		if i < 400 {
			driveID = "crawler-bench"
			vid = fmt.Sprintf("scriptcrawler-crawler-bench-v3~%064x", i)
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO videos(id, drive_id, file_id, file_name, title, duration_seconds, size_bytes,
  sampled_sha256, fingerprint_status, thumbnail_url, thumbnail_status, preview_status,
  content_signature, media_status, hidden, published_at, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,?,?,?)`,
			vid, driveID, vid+".mp4", vid+".mp4", "Title", 100+(i%50), 1000+i,
			dedupe.SampledFingerprintPrefix+fmt.Sprintf("%064x", i), "ready",
			"/p/thumb/"+vid, "ready", "ready", encodedSig, "ready",
			now.UnixMilli(), now.UnixMilli(), now.UnixMilli(),
		)
		if err != nil {
			tx.Rollback()
			b.Fatal(err)
		}
	}
	for i := 0; i < 500; i++ {
		task := crawljob.Result{
			TaskID: fmt.Sprintf("task-%04d", i), DriveID: fmt.Sprintf("crawler-%d", i%10),
			State: "completed", AcceptedAt: now.Add(time.Duration(i) * time.Second),
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO crawler_tasks(task_id, drive_id, state, accepted_at, result) VALUES(?,?,?,?,?)`,
			task.TaskID, task.DriveID, task.State, task.AcceptedAt.UnixMilli(), `{"taskId":"`+task.TaskID+`","driveId":"`+task.DriveID+`","state":"completed"}`); err != nil {
			tx.Rollback()
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	b.Run("BackfillCrawlerSources", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := cat.BackfillCrawlerSources(ctx, "crawler-bench"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ListSignedNearDuplicateCandidates", func(b *testing.B) {
		probe := &Video{ID: "probe", DurationSeconds: 120}
		for i := 0; i < b.N; i++ {
			if _, err := cat.ListSignedNearDuplicateCandidates(ctx, probe, 2, 200); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("CountCrawlerAssets", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := cat.CountCrawlerAssets(ctx, "crawler-bench", []string{"scriptcrawler-crawler-bench-"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("LatestCrawlerTasks", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := cat.LatestCrawlerTasks(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}
