package catalog

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"
)

func assertCanonicalFlag(t *testing.T, cat *Catalog, videoID string, want bool) {
	t.Helper()
	var got int
	if err := cat.db.QueryRow(`SELECT is_canonical FROM videos WHERE id = ?`, videoID).Scan(&got); err != nil {
		t.Fatalf("read canonical flag for %s: %v", videoID, err)
	}
	if (got != 0) != want {
		t.Fatalf("is_canonical(%s) = %d, want %t", videoID, got, want)
	}
}

func assertCanonicalMatchesDynamic(t *testing.T, cat *Catalog) {
	t.Helper()
	var mismatches int
	if err := cat.db.QueryRow(`
SELECT COUNT(*) FROM videos
 WHERE is_canonical != CASE WHEN ` + dynamicUniqueVideoWhereSQL + ` THEN 1 ELSE 0 END`).Scan(&mismatches); err != nil || mismatches != 0 {
		t.Fatalf("canonical materialization mismatches=%d err=%v", mismatches, err)
	}
	if err := cat.db.QueryRow(`
WITH eligible AS (
	SELECT * FROM videos WHERE COALESCE(hidden, 0) = 0 AND file_id != ''
), expected(video_id, basis, representative_id) AS (
	SELECT videos.id, 'self', videos.id FROM videos
	UNION ALL
	SELECT videos.id, 'content_hash',
	       (SELECT canonical.id FROM eligible canonical
	         WHERE canonical.content_hash = videos.content_hash AND COALESCE(canonical.content_hash, '') != ''
	         ORDER BY canonical.created_at ASC, canonical.id ASC LIMIT 1)
	  FROM eligible AS videos WHERE COALESCE(videos.content_hash, '') != ''
	UNION ALL
	SELECT videos.id, 'sampled_sha256',
	       (SELECT canonical.id FROM eligible canonical
	         WHERE canonical.sampled_sha256 = videos.sampled_sha256 AND canonical.size_bytes = videos.size_bytes AND canonical.size_bytes > 0
	         ORDER BY canonical.created_at ASC, canonical.id ASC LIMIT 1)
	  FROM eligible AS videos WHERE COALESCE(videos.sampled_sha256, '') LIKE 's2:%' AND videos.size_bytes > 0
	UNION ALL
	SELECT videos.id, 'file_name_size',
	       (SELECT canonical.id FROM eligible canonical
	         WHERE canonical.file_name = videos.file_name AND canonical.size_bytes = videos.size_bytes
	           AND COALESCE(canonical.file_name, '') != '' AND ` + weakDuplicateCompatibleSQL("canonical", "videos") + ` AND canonical.size_bytes > 0
	         ORDER BY canonical.created_at ASC, canonical.id ASC LIMIT 1)
	  FROM eligible AS videos WHERE COALESCE(videos.file_name, '') != '' AND videos.size_bytes > 0
),
missing AS (SELECT video_id, basis, representative_id FROM expected EXCEPT SELECT video_id, basis, representative_id FROM video_dedup_representatives),
extra   AS (SELECT video_id, basis, representative_id FROM video_dedup_representatives EXCEPT SELECT video_id, basis, representative_id FROM expected)
SELECT (SELECT COUNT(*) FROM missing) + (SELECT COUNT(*) FROM extra)`).Scan(&mismatches); err != nil || mismatches != 0 {
		t.Fatalf("dedup representative mismatches=%d err=%v", mismatches, err)
	}
}

func canonicalVideoSet(t *testing.T, cat *Catalog) map[string]bool {
	t.Helper()
	rows, err := cat.db.Query(`SELECT id FROM videos WHERE is_canonical = 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[id] = true
	}
	return out
}

func reopenAfterSchemeReset(t *testing.T, cat *Catalog, path string) *Catalog {
	t.Helper()
	if err := cat.DeleteSettings(context.Background(), sampledFingerprintSchemeKey); err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	return openTestCatalogAt(t, path)
}

func TestCanonicalMaterializationPreservesRepresentativesAndTagFilter(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.UnixMilli(1_800_000_000_000)

	seedTestVideos(t, cat,
		&Video{ID: "hash-rep", ContentHash: "shared-hash", SampledSHA256: "s2:sample-a", FileName: "a.mp4", Size: 100, CreatedAt: base, PublishedAt: base},
		&Video{ID: "sample-rep", ContentHash: "hash-b", SampledSHA256: "s2:shared-sample", FileName: "b.mp4", Size: 100, CreatedAt: base.Add(time.Millisecond), PublishedAt: base},
		&Video{ID: "name-rep", FileName: "shared-name.mp4", Size: 100, CreatedAt: base.Add(2 * time.Millisecond), PublishedAt: base},
		&Video{ID: "bridge", ContentHash: "shared-hash", SampledSHA256: "s2:shared-sample", FileName: "shared-name.mp4", Size: 100, Tags: []string{"bridge-tag"}, CreatedAt: base.Add(3 * time.Millisecond), PublishedAt: base},
	)
	assertCanonicalMatchesDynamic(t, cat)
	assertCanonicalFlag(t, cat, "hash-rep", true)
	assertCanonicalFlag(t, cat, "sample-rep", true)
	assertCanonicalFlag(t, cat, "name-rep", true)
	assertCanonicalFlag(t, cat, "bridge", false)

	// Filtering by a tag on the hidden bridge duplicate surfaces all 3 independent canonical representatives,
	// and tag count reflects visible canonical videos.
	videos, total, err := cat.ListVideos(ctx, ListParams{Tag: "bridge-tag", Page: 1, PageSize: 10})
	if err != nil || total != 3 {
		t.Fatalf("tagged total=%d err=%v, want 3", total, err)
	}
	gotIDs := make([]string, len(videos))
	for i, v := range videos {
		gotIDs[i] = v.ID
	}
	sort.Strings(gotIDs)
	if !slices.Equal(gotIDs, []string{"hash-rep", "name-rep", "sample-rep"}) {
		t.Fatalf("tag representatives = %v", gotIDs)
	}
	if got := mustTag(t, ctx, cat, "bridge-tag").Count; got != 3 {
		t.Fatalf("bridge-tag count = %d, want 3", got)
	}
}

func TestCanonicalMaterializationTracksInsertUpdateDeleteAndEligibility(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.UnixMilli(1_800_000_000_000)

	seedTestVideos(t, cat,
		&Video{ID: "late", ContentHash: "same", FileName: "late.mp4", Size: 100, CreatedAt: base.Add(time.Hour)},
		&Video{ID: "early", ContentHash: "same", FileName: "early.mp4", Size: 100, CreatedAt: base},
		&Video{ID: "other", ContentHash: "other", FileName: "other.mp4", Size: 100, CreatedAt: base.Add(2 * time.Hour)},
	)
	assertCanonicalFlag(t, cat, "early", true)
	assertCanonicalFlag(t, cat, "late", false)

	// Deleting early promotes late; updating hash toggles canonical membership.
	execSQL(t, cat, `DELETE FROM videos WHERE id = 'early'`)
	assertCanonicalFlag(t, cat, "late", true)
	execSQL(t, cat, `UPDATE videos SET content_hash = 'same' WHERE id = 'other'`)
	assertCanonicalFlag(t, cat, "other", false)
	execSQL(t, cat, `UPDATE videos SET content_hash = 'other' WHERE id = 'other'`)
	assertCanonicalFlag(t, cat, "other", true)

	// Hidden or file_id-less rows are ineligible as representatives.
	seedTestVideos(t, cat, &Video{ID: "hidden-early", ContentHash: "same", FileName: "h.mp4", Size: 100, Hidden: true, CreatedAt: base})
	assertCanonicalFlag(t, cat, "hidden-early", false)
	assertCanonicalFlag(t, cat, "late", true)
	for _, change := range []struct{ sql, wantRep string }{
		{"UPDATE videos SET hidden = 0 WHERE id = 'hidden-early'", "hidden-early"},
		{"UPDATE videos SET file_id = '' WHERE id = 'hidden-early'", "late"},
		{"UPDATE videos SET file_id = 'restored' WHERE id = 'hidden-early'", "hidden-early"},
		{"UPDATE videos SET hidden = 1 WHERE id = 'hidden-early'", "late"},
	} {
		execSQL(t, cat, change.sql)
		assertCanonicalFlag(t, cat, "late", change.wantRep == "late")
		assertCanonicalMatchesDynamic(t, cat)
		var rep string
		if err := cat.db.QueryRowContext(ctx, `SELECT representative_id FROM video_dedup_representatives WHERE video_id='late' AND basis='content_hash'`).Scan(&rep); err != nil || rep != change.wantRep {
			t.Fatalf("%s: rep=%q err=%v, want %q", change.sql, rep, err, change.wantRep)
		}
	}
}

func TestCanonicalUpgradeBackfillsAndNormalizesHashes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat := openTestCatalogAt(t, path)
	base := time.Unix(1, 0)

	seedTestVideos(t, cat,
		&Video{ID: "hidden", Size: 100, ContentHash: "abcdef", Hidden: true, CreatedAt: time.Unix(0, 0)},
		&Video{ID: "migrated", Size: 100, CreatedAt: base},
		&Video{ID: "second", Size: 100, ContentHash: "abcdef", CreatedAt: base.Add(time.Second)},
	)
	if err := cat.MigrateVideoToDrive(ctx, "migrated", VideoDriveMigration{DriveID: "target", FileID: "remote", ContentHash: " ABCDEF "}); err != nil {
		t.Fatal(err)
	}
	// Simulate unnormalized pre-upgrade state with missing migration markers.
	execSQL(t, cat,
		`UPDATE videos SET content_hash = 'ABCDEF', is_canonical = 0 WHERE id = 'migrated'`,
		`UPDATE videos SET is_canonical = 1 WHERE id = 'second'`,
		`DELETE FROM video_dedup_representatives`,
	)
	if _, err := cat.db.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?, ?)`, canonicalMaterializationMarker, dedupRepresentativesMarker, contentHashNormalizationMarker); err != nil {
		t.Fatal(err)
	}
	_ = cat.Close()

	upgraded := openTestCatalogAt(t, path)
	found, err := upgraded.FindEquivalentVideo(ctx, &Video{ID: "copy", DriveID: "elsewhere", FileID: "f", ContentHash: "ABCDEF", Size: 100})
	if err != nil || found.ID != "migrated" || found.ContentHash != "abcdef" {
		t.Fatalf("FindEquivalentVideo = %+v err=%v", found, err)
	}
	assertCanonicalFlag(t, upgraded, "migrated", true)
	assertCanonicalFlag(t, upgraded, "second", false)
	assertCanonicalMatchesDynamic(t, upgraded)
}

func TestSampledFingerprintDeduplicationAndAssetCleanup(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.Date(2026, 5, 29, 12, 0, 0, 0, time.UTC)

	seedTestVideos(t, cat,
		&Video{ID: "a-canonical", DriveID: "da", FileID: "fa", FileName: "a.mp4", Size: 1234, ThumbnailURL: "/p/thumb/a-canonical", PreviewLocal: "/previews/a.mp4", PreviewStatus: "ready", CreatedAt: base, PublishedAt: base},
		&Video{ID: "b-dup", DriveID: "db", FileID: "fb", FileName: "b.mp4", Size: 1234, ThumbnailURL: "/p/thumb/b-dup", PreviewLocal: "/previews/b.mp4", PreviewStatus: "ready", CreatedAt: base.Add(time.Second), PublishedAt: base},
		&Video{ID: "c-remote", DriveID: "dc", FileID: "fc", FileName: "c.mp4", Size: 1234, ThumbnailURL: "https://thumb.example/c.jpg", PreviewStatus: "ready", CreatedAt: base.Add(2 * time.Second), PublishedAt: base},
	)
	if _, total, err := cat.ListVideos(ctx, ListParams{Page: 1, PageSize: 10}); err != nil || total != 3 {
		t.Fatalf("before fingerprint total=%d err=%v", total, err)
	}
	const sampled = "s2:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, id := range []string{"a-canonical", "b-dup", "c-remote"} {
		if _, err := cat.UpdateVideoFingerprintForSource(ctx, loadStoredVideo(t, cat, id), sampled, "ready", ""); err != nil {
			t.Fatal(err)
		}
	}
	if items, total, err := cat.ListVideos(ctx, ListParams{Page: 1, PageSize: 10}); err != nil || total != 1 || items[0].ID != "a-canonical" {
		t.Fatalf("after fingerprint = %v total=%d err=%v", items, total, err)
	}

	// Only non-canonical duplicates with local generated assets are cleanup candidates.
	candidates, err := cat.ListDuplicateAssetCleanupCandidates(ctx, 0)
	if err != nil || len(candidates) != 1 || candidates[0].VideoID != "b-dup" || candidates[0].CanonicalID != "a-canonical" {
		t.Fatalf("cleanup candidates = %+v err=%v", candidates, err)
	}
	if err := cat.ClearGeneratedAssets(ctx, "b-dup", true, true); err != nil {
		t.Fatal(err)
	}
	got := loadStoredVideo(t, cat, "b-dup")
	if got.PreviewLocal != "" || got.PreviewStatus != "pending" || got.ThumbnailURL != "" {
		t.Fatalf("cleared duplicate = %+v", got)
	}
}

func TestFingerprintSchemeUpgradeKeepsLegacyAndSeparatesProvenDifferentFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "scheme.db")
	cat := openTestCatalogAt(t, path)
	now := time.Now()
	seedTestVideos(t, cat,
		&Video{ID: "legacy-a", DriveID: "one", FileID: "a", FileName: "a.mp4", Size: 10, SampledSHA256: "abc", FingerprintStatus: "ready", CreatedAt: now},
		&Video{ID: "legacy-b", DriveID: "two", FileID: "b", FileName: "b.mp4", Size: 10, SampledSHA256: "abc", FingerprintStatus: "ready", CreatedAt: now.Add(time.Millisecond)},
		&Video{ID: "current", DriveID: "one", FileID: "c", FileName: "c.mp4", Size: 20, SampledSHA256: "s2:def", FingerprintStatus: "ready", CreatedAt: now.Add(2 * time.Millisecond)},
		&Video{ID: "diff-1", DriveID: "one", FileID: "d1", FileName: "same.mp4", Size: 40, SampledSHA256: "old-1", FingerprintStatus: "ready", CreatedAt: now.Add(3 * time.Millisecond)},
		&Video{ID: "diff-2", DriveID: "two", FileID: "d2", FileName: "same.mp4", Size: 40, SampledSHA256: "old-2", FingerprintStatus: "ready", CreatedAt: now.Add(4 * time.Millisecond)},
	)
	execSQL(t, cat,
		`INSERT INTO deleted_videos (id, drive_id, file_id, size_bytes, sampled_sha256, restore_payload, deleted_at)
		 VALUES ('gone', 'one', 'g', 10, 'abc', '{"version":1,"video":{"id":"gone","sampledSha256":"abc","fingerprintStatus":"ready"}}', 1)`,
		`INSERT INTO merged_videos (video_id, canonical_video_id, drive_id, file_id, size_bytes, sampled_sha256, merged_at)
		 VALUES ('merged', 'current', 'two', 'm', 20, 'abc', 1)`,
		`INSERT INTO crawler_seen_sources (kind, drive_id, source_id, sampled_sha256, size_bytes, first_seen_at, last_seen_at)
		 VALUES ('scriptcrawler', 'crawler', 'src', 'abc', 10, 1, 1)`,
	)
	cat = reopenAfterSchemeReset(t, cat, path)

	// Old-scheme fingerprints stay pending for re-sampling, don't group videos, and are cleared from historical tables.
	if v := loadStoredVideo(t, cat, "legacy-a"); v.SampledSHA256 != "abc" || v.FingerprintStatus != "pending" {
		t.Fatalf("legacy-a = %+v", v)
	}
	if v := loadStoredVideo(t, cat, "current"); v.SampledSHA256 != "s2:def" || v.FingerprintStatus != "ready" {
		t.Fatalf("current = %+v", v)
	}
	canon := canonicalVideoSet(t, cat)
	for _, id := range []string{"legacy-a", "legacy-b", "diff-1", "diff-2"} {
		if !canon[id] {
			t.Fatalf("expected %s to remain canonical after scheme upgrade", id)
		}
	}
	var delFP, restorePayload, mergedFP, crawlerFP string
	_ = cat.db.QueryRow(`SELECT sampled_sha256, restore_payload FROM deleted_videos WHERE id='gone'`).Scan(&delFP, &restorePayload)
	_ = cat.db.QueryRow(`SELECT sampled_sha256 FROM merged_videos WHERE video_id='merged'`).Scan(&mergedFP)
	_ = cat.db.QueryRow(`SELECT sampled_sha256 FROM crawler_seen_sources WHERE source_id='src'`).Scan(&crawlerFP)
	var restored struct {
		Video Video `json:"video"`
	}
	if err := json.Unmarshal([]byte(restorePayload), &restored); err != nil || delFP != "" || mergedFP != "" || crawlerFP != "" || restored.Video.SampledSHA256 != "" {
		t.Fatalf("historical old fingerprints not cleared: del=%q merged=%q crawler=%q restore=%+v", delFP, mergedFP, crawlerFP, restored.Video)
	}

	// Proven-different same-name/size files stay separate across failure, retry, and gradual re-fingerprinting.
	d1 := loadStoredVideo(t, cat, "diff-1")
	if _, err := cat.UpdateVideoFingerprintForSource(ctx, d1, "", "failed", "stalled"); err != nil {
		t.Fatal(err)
	}
	if d1 = loadStoredVideo(t, cat, "diff-1"); d1.SampledSHA256 != "old-1" || d1.FingerprintStatus != "failed" {
		t.Fatalf("failed re-fingerprint lost old value: %+v", d1)
	}
	if p, err := cat.PreviewVideoDeletion(ctx, "diff-1"); err != nil || len(p.Sources) != 1 {
		t.Fatalf("proven-different files grouped in deletion: %+v err=%v", p, err)
	}
	if counts, err := cat.ResetFailedGeneration(ctx, "one"); err != nil || counts.Fingerprints != 1 {
		t.Fatalf("retry counts = %+v err=%v", counts, err)
	}
	if _, err := cat.UpdateVideoFingerprintForSource(ctx, d1, "s2:new-1", "ready", ""); err != nil {
		t.Fatal(err)
	}
	if p, err := cat.PreviewVideoDeletion(ctx, "diff-1"); err != nil || len(p.Sources) != 1 {
		t.Fatalf("mixed old/new fingerprints grouped files: %+v err=%v", p, err)
	}
}

func TestFingerprintSchemeUpgradeTreatsUnverifiedContentAsReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "unverified.db")
	cat := openTestCatalogAt(t, path)
	seedTestVideos(t, cat,
		&Video{ID: "verifying", DriveID: "one", FileID: "d", FileName: "d.mp4", Size: 30, ContentHash: "stale", DurationSeconds: 60, ThumbnailURL: "/p/thumb/verifying", PreviewStatus: "ready", PreviewLocal: "verifying.mp4"},
		&Video{ID: "hash-copy", DriveID: "one", FileID: "e", FileName: "e.mp4", Size: 50, ContentHash: "stale"},
	)
	execSQL(t, cat, `UPDATE videos SET previous_sampled_sha256 = 'old', sampled_sha256 = '', fingerprint_status = 'pending' WHERE id = 'verifying'`)
	cat = reopenAfterSchemeReset(t, cat, path)

	replaced, err := cat.UpdateVideoFingerprintForSource(ctx, loadStoredVideo(t, cat, "verifying"), "s2:new", "ready", "")
	if err != nil || !replaced {
		t.Fatalf("replaced=%t err=%v, want true", replaced, err)
	}
	v := loadStoredVideo(t, cat, "verifying")
	if v.ContentHash != "" || v.ThumbnailURL != "" || v.PreviewStatus != "pending" || v.DurationSeconds != 0 {
		t.Fatalf("replaced source kept derived state: %+v", v)
	}
	if canon := canonicalVideoSet(t, cat); !canon["verifying"] || !canon["hash-copy"] {
		t.Fatalf("stale hash still grouped videos: %v", canon)
	}
}
