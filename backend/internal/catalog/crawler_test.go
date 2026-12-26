package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/uploadjob"
)

func TestCrawlerPrefixCollisionDoesNotCrossContaminate(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	for _, id := range []string{"crawler-demo", "crawler-demo-2"} {
		if err := cat.UpsertDrive(ctx, &Drive{ID: id, Kind: "scriptcrawler", Name: id, RootID: "/", Credentials: map[string]string{"script_path": "/tmp/" + id + ".py"}}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	seedTestVideos(t, cat,
		&Video{ID: "scriptcrawler-crawler-demo-legacy1", DriveID: "crawler-demo", FileID: "legacy1.mp4", Size: 100},
		&Video{ID: "scriptcrawler-crawler-demo-3-v3~" + strings.Repeat("b", 64), DriveID: "remote-drive", FileID: "remote-3", Size: 300},
	)
	longID := "scriptcrawler-crawler-demo-2-v3~" + strings.Repeat("a", 64)
	if err := cat.ImportCrawlerVideo(ctx, &Video{
		ID: longID, DriveID: "crawler-demo-2", FileID: "v3~" + strings.Repeat("a", 64) + ".mp4",
		Title: "Long v3", Size: 200, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}, "src-2", "key-2"); err != nil {
		t.Fatal(err)
	}

	if err := cat.BackfillCrawlerSources(ctx, "crawler-demo"); err != nil {
		t.Fatal(err)
	}
	if seen, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "crawler-demo"); err != nil || !slices.Equal(seen, []string{"legacy1"}) {
		t.Fatalf("short crawler seen = %v err=%v, want [legacy1]", seen, err)
	}
	if assets, err := cat.CountCrawlerAssets(ctx, "crawler-demo", []string{"scriptcrawler-crawler-demo-"}); err != nil || assets.Total != 1 || assets.Local != 1 || assets.Migrated != 0 {
		t.Fatalf("short crawler assets = %+v err=%v", assets, err)
	}
	if tagged, err := cat.EnsureCrawlerTagForVideoIDPrefix(ctx, "scriptcrawler-crawler-demo-", "Demo Tag"); err != nil || tagged != 1 {
		t.Fatalf("prefix tagged = %d err=%v, want 1", tagged, err)
	}

	// One-time repair migration cleans colliding seen rows.
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-demo", "2-v3~"+strings.Repeat("a", 64), "imported", longID, "", 200); err != nil {
		t.Fatal(err)
	}
	execSQL(t, cat, `DELETE FROM settings WHERE key = '`+settingCrawlerPrefixCollisionRepaired+`'`)
	if removed, err := cat.repairCollidingCrawlerSeenSourcesOnce(ctx); err != nil || removed != 1 {
		t.Fatalf("repaired colliding rows = %d err=%v, want 1", removed, err)
	}
}

func TestRepairCollidingSeenSourcesPreservesLegitimateV3TildeAndCrossDuplicates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "repair.db")
	cat := openTestCatalogAt(t, dbPath)

	for _, id := range []string{"crawler-a", "crawler-b", "crawler-a-2"} {
		if err := cat.UpsertDrive(ctx, &Drive{ID: id, Kind: "scriptcrawler", Name: id, RootID: "/"}); err != nil {
			t.Fatal(err)
		}
	}
	legitHash := strings.Repeat("a", 64)
	legitVideoID := "scriptcrawler-crawler-a-v3~" + legitHash
	seedTestVideos(t, cat, &Video{ID: legitVideoID, DriveID: "crawler-a", FileID: "v3~" + legitHash + ".mp4", Size: 100})

	// Legitimate v3 source_id containing "-v3~", plus cross-crawler duplicate from crawler-b.
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "series-v3~episode", "imported", legitVideoID, "", 100)
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-b", "other-src", "duplicate", legitVideoID, "", 100)

	// Cross-crawler duplicate must not break owner asset counts or prefix existence.
	if counts, err := cat.CountCrawlerAssets(ctx, "crawler-a", []string{"scriptcrawler-crawler-a-"}); err != nil || counts.Total != 1 || counts.Local != 1 {
		t.Fatalf("owner asset counts after cross-duplicate = %+v err=%v", counts, err)
	}
	if exists, err := cat.videoIDPrefixExists(ctx, "scriptcrawler-crawler-a-"); err != nil || !exists {
		t.Fatalf("videoIDPrefixExists = %v err=%v", exists, err)
	}

	// Spurious colliding backfill row from crawler-a-2 must be deleted while legitimate source_id survives.
	siblingHash := strings.Repeat("b", 64)
	siblingVideoID := "scriptcrawler-crawler-a-2-v3~" + siblingHash
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a-2", "real-src-2", "imported", siblingVideoID, "", 200)
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "2-v3~"+siblingHash, "imported", siblingVideoID, "", 200)
	execSQL(t, cat, `DELETE FROM settings WHERE key = '`+settingCrawlerPrefixCollisionRepaired+`'`)
	_ = cat.Close()

	cat2 := openTestCatalogAt(t, dbPath)
	if gotSrc, err := cat2.CrawlerSourceForVideo(ctx, "crawler-a", legitVideoID); err != nil || gotSrc != "series-v3~episode" {
		t.Fatalf("legitimate source_id = %q err=%v", gotSrc, err)
	}
	var bogus int
	if err := cat2.db.QueryRow(`SELECT COUNT(*) FROM crawler_seen_sources WHERE drive_id='crawler-a' AND source_id=?`, "2-v3~"+siblingHash).Scan(&bogus); err != nil || bogus != 0 {
		t.Fatalf("bogus colliding row count = %d err=%v, want 0", bogus, err)
	}
}

func TestAdmitCrawlerVideoPersistsSignatureAndBlocksExactDuplicate(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	fp := dedupe.SampledFingerprintPrefix + strings.Repeat("1", 64)
	sig := &mediasig.Signature{
		Duration: 60 * time.Second,
		Frames:   []mediasig.Frame{{At: 5 * time.Second, Window: 0, Hash: 0x1234, Informative: true}},
	}
	first := &Video{
		ID: "scriptcrawler-c1-v3~one", DriveID: "c1", FileID: "v3~one.mp4", FileName: "v3~one.mp4",
		Title: "First", Size: 1024, DurationSeconds: 60, SampledSHA256: fp, FingerprintStatus: "ready",
		PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if outcome, err := cat.AdmitCrawlerVideo(ctx, first, "src-1", "key-1", CrawlerAdmissionOptions{Signature: sig, SignatureComplete: true}); err != nil || outcome != CrawlerAdmissionAdded {
		t.Fatalf("first admit = %s err=%v", outcome, err)
	}
	stored := loadStoredVideo(t, cat, first.ID)
	if stored.MediaStatus != "ready" || stored.MediaWants(false).Any() || !stored.MediaWants(true).Teaser || stored.MediaWants(true).Signature {
		t.Fatalf("stored media state = %q wants(off)=%+v wants(on)=%+v", stored.MediaStatus, stored.MediaWants(false), stored.MediaWants(true))
	}
	if sigs, err := cat.LoadVideoSignatures(ctx, []string{first.ID}); err != nil || sigs[first.ID] == nil {
		t.Fatalf("persisted signature missing: %v %v", sigs, err)
	}

	second := &Video{
		ID: "scriptcrawler-c2-v3~two", DriveID: "c2", FileID: "v3~two.mp4", FileName: "v3~two.mp4",
		Title: "Second", Size: 1024, DurationSeconds: 60, SampledSHA256: fp, FingerprintStatus: "ready",
		PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if outcome, err := cat.AdmitCrawlerVideo(ctx, second, "src-2", "key-2", CrawlerAdmissionOptions{}); err != nil || outcome != CrawlerAdmissionDuplicate {
		t.Fatalf("duplicate admit = %s err=%v, want duplicate", outcome, err)
	}
	if _, err := cat.GetVideo(ctx, second.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("duplicate video was inserted: %v", err)
	}
}

func TestCrawlerIdentityBackfillBatchBindAndMigratedSourceIDs(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "scriptcrawler-demo-local1", DriveID: "demo", FileID: "local1.mp4", Size: 1},
		&Video{ID: "scriptcrawler-demo-migrated2", DriveID: "target-drive", FileID: "TARGET-2", Size: 1},
		&Video{ID: "scriptcrawler-demo-deleted3", DriveID: "demo", FileID: "del3.mp4", FileName: "del3.mp4", ContentHash: "ABCDEF", Size: 2048},
		&Video{ID: "scriptcrawler-other-999", DriveID: "other", FileID: "999.mp4", Size: 1},
	)
	if err := cat.DeleteVideoWithTombstoneOptions(ctx, "scriptcrawler-demo-deleted3", DeleteVideoTombstoneOptions{}); err != nil {
		t.Fatal(err)
	}
	if deleted, err := cat.IsDeletedVideoCandidate(ctx, "scriptcrawler-demo-deleted3", "demo", "del3.mp4", "abcdef", "del3.mp4", 2048); err != nil || !deleted {
		t.Fatalf("deleted tombstone not recognized: %v err=%v", deleted, err)
	}

	// ListCrawlerSourceIDs includes local, migrated, and tombstoned sources for the crawler only.
	gotIDs, err := cat.ListCrawlerSourceIDs(ctx, "scriptcrawler", "demo")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(gotIDs)
	if !slices.Equal(gotIDs, []string{"deleted3", "local1", "migrated2"}) {
		t.Fatalf("ListCrawlerSourceIDs = %v", gotIDs)
	}

	// Backfill + batch discovery binding + drive scoping + LookupTagLabels case-insensitivity.
	if err := cat.BackfillCrawlerSources(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := cat.BindCrawlerDiscoveries(ctx, "demo", []CrawlerIdentity{
		{DiscoveryKey: "alias-1", SourceID: "local1"},
		{DiscoveryKey: "alias-del", SourceID: "deleted3"},
		{DiscoveryKey: "failed-alias", SourceID: "never-imported"},
	}); err != nil {
		t.Fatal(err)
	}
	known, err := cat.KnownCrawlerCandidates(ctx, "demo", []CrawlerIdentity{
		{DiscoveryKey: "k-mig", SourceID: "migrated2"},
		{DiscoveryKey: "alias-1"},
		{DiscoveryKey: "alias-del"},
		{DiscoveryKey: "failed-alias"},
	})
	if err != nil || !known["k-mig"] || !known["alias-1"] || !known["alias-del"] || known["failed-alias"] {
		t.Fatalf("known = %v err=%v", known, err)
	}
	if leaked, err := cat.KnownCrawlerCandidates(ctx, "different", []CrawlerIdentity{{DiscoveryKey: "alias-1", SourceID: "local1"}}); err != nil || len(leaked) != 0 {
		t.Fatalf("scope leaked: %v err=%v", leaked, err)
	}
	_, _ = cat.EnsureTag(ctx, "Action", "user")
	_, _ = cat.EnsureTag(ctx, "中文标签", "user")
	if found, err := cat.LookupTagLabels(ctx, []string{"action", "中文标签", "missing", "ACTION"}); err != nil || found["action"] != "Action" || found["中文标签"] != "中文标签" || len(found) != 2 {
		t.Fatalf("LookupTagLabels = %v err=%v", found, err)
	}
}

func TestCrawlerImportIdentityAndAliasAreAtomic(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	execSQL(t, cat, `CREATE TRIGGER reject_alias BEFORE INSERT ON crawler_discoveries BEGIN SELECT RAISE(ABORT,'alias failure'); END`)
	v := &Video{ID: "opaque", DriveID: "demo", FileID: "opaque.mp4", Size: 1}
	if err := cat.ImportCrawlerVideo(ctx, v, "source", "discovery"); err == nil {
		t.Fatal("expected rollback")
	}
	if _, err := cat.GetVideo(ctx, v.ID); err == nil {
		t.Fatal("video committed without identity")
	}
	if known, err := cat.KnownCrawlerCandidates(ctx, "demo", []CrawlerIdentity{{"discovery", "source"}}); err != nil || len(known) > 0 {
		t.Fatalf("history committed after failure: %v %v", known, err)
	}
}

func TestCrawlerTasksAndUploadResultsRecoveryAndDriveDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat := openTestCatalogAt(t, path)

	_ = cat.UpsertDrive(ctx, &Drive{ID: "demo", Kind: "scriptcrawler"})
	_ = cat.CreateCrawlerTask(ctx, crawljob.Result{TaskID: "parent", DriveID: "demo", State: "queued", AcceptedAt: time.Now()})
	child := uploadjob.Result{TaskID: "child", ParentTaskID: "parent", DriveID: "demo", State: "running", UploadedCount: 2, FailedCount: 1}
	child.AddIssue(uploadjob.Issue{VideoID: "missing", Reason: "missing_file", Message: "missing"})
	_ = cat.SaveCrawlerUploadResult(ctx, child)
	_ = cat.Close()

	cat = openTestCatalogAt(t, path)
	if err := cat.InterruptCrawlerTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if stored, err := cat.GetCrawlerTask(ctx, "demo", "parent"); err != nil || stored.State != "interrupted" {
		t.Fatalf("parent task = %+v err=%v", stored, err)
	}
	if children, err := cat.CrawlerTaskUploads(ctx, "parent"); err != nil || len(children) != 1 || children[0].State != "interrupted" {
		t.Fatalf("child uploads = %+v err=%v", children, err)
	}
	if latest, err := cat.LatestCrawlerUploadResults(ctx); err != nil || latest["demo"].State != "interrupted" || latest["demo"].UploadedCount != 2 || len(latest["demo"].Issues) != 1 {
		t.Fatalf("latest uploads = %+v err=%v", latest, err)
	}

	// Deleting drive removes upload results and prevents late writes from recreating them.
	if err := cat.DeleteDrive(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	_ = cat.SaveCrawlerUploadResult(ctx, child)
	if latest, err := cat.LatestCrawlerUploadResults(ctx); err != nil || len(latest) != 0 {
		t.Fatalf("upload results survived drive delete: %+v err=%v", latest, err)
	}
}
