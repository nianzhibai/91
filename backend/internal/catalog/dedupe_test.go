package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func assertDuplicateRecords(t *testing.T, cat *Catalog, want int) {
	t.Helper()
	var n int
	if err := cat.db.QueryRow(`SELECT COUNT(*) FROM duplicate_records`).Scan(&n); err != nil || n != want {
		t.Fatalf("duplicate_records count=%d err=%v, want %d", n, err, want)
	}
}

func TestApplyDuplicateVideoDeletionsIsAtomicAndRetargetsReferences(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	videos := []*Video{
		{ID: "old-a", DriveID: "drive", FileID: "a", PreviewLocal: "/previews/a.mp4", Size: 100, Tags: []string{"loser-a", "shared"}, Views: 3, Favorites: 1, Comments: 2, Likes: 4, Dislikes: 1, LastViewedAt: now.Add(time.Minute), LastLikedAt: now.Add(2 * time.Minute), PublishedAt: now, CreatedAt: now},
		{ID: "old-b", DriveID: "drive", FileID: "b", PreviewLocal: "/previews/b.mp4", Size: 100, Tags: []string{"loser-b"}, Views: 5, Favorites: 2, Comments: 1, Likes: 2, Dislikes: 3, LastViewedAt: now.Add(3 * time.Minute), LastLikedAt: now.Add(4 * time.Minute), PublishedAt: now, CreatedAt: now.Add(time.Second)},
		{ID: "final", DriveID: "drive", FileID: "c", Size: 200, Tags: []string{"canonical", "shared"}, Views: 7, Favorites: 3, Comments: 4, Likes: 6, Dislikes: 2, PublishedAt: now, CreatedAt: now.Add(2 * time.Second)},
	}
	seedTestVideos(t, cat, videos...)
	for i, v := range videos {
		videos[i] = loadStoredVideo(t, cat, v.ID)
	}
	execSQL(t, cat,
		`UPDATE video_tags SET source = 'auto' WHERE video_id = 'final' AND tag_id = (SELECT id FROM tags WHERE label = 'shared')`,
		`INSERT INTO merged_videos (video_id, canonical_video_id, merged_at) VALUES ('historical', 'old-a', 1)`,
		`INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at) VALUES
		  ('old-a','v1','like',1,1),('old-b','v2','dislike',2,2),('final','v3','like',3,3),
		  ('old-a','v-shared','dislike',4,5),('final','v-shared','like',4,4)`,
		`INSERT INTO video_shares (id, token_hash, video_id, created_at) VALUES ('sa','ta','old-a',1),('sb','tb','old-b',2)`,
		`INSERT INTO remote_upload_jobs (id, state, completed_video_id, created_at, updated_at) VALUES ('ua','completed','old-a',1,1)`,
	)
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler", "source", "duplicate", "old-a", "", 0)
	aliceID, _ := cat.CreateUser(ctx, "alice", "hash", "user")
	bobID, _ := cat.CreateUser(ctx, "bob", "hash", "user")
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
VALUES (?, 'old-a', 'dislike', 4, 5), (?, 'final', 'like', 4, 4), (?, 'old-b', 'like', 2, 2);
INSERT INTO user_video_events (user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at)
VALUES (?, 'old-a', 'shorts', 'complete', 5000, 5000, 1, 100), (?, 'old-b', 'shorts', 'partial', 2000, 5000, 0, 200);`,
		aliceID, aliceID, bobID, aliceID, bobID); err != nil {
		t.Fatal(err)
	}

	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{
		{VideoID: "old-a", CanonicalVideoID: "final", ExpectedRevision: DuplicateRevision(videos[0]), CanonicalExpectedRevision: DuplicateRevision(videos[2])},
		{VideoID: "old-b", CanonicalVideoID: "final", ExpectedRevision: DuplicateRevision(videos[1]), CanonicalExpectedRevision: DuplicateRevision(videos[2])},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old-a", "old-b"} {
		if _, err := cat.GetVideo(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s remained: %v", id, err)
		}
	}
	final := loadStoredVideo(t, cat, "final")
	if final.Views != 15 || final.Favorites != 6 || final.Comments != 7 || final.Likes != 12 || final.Dislikes != 6 {
		t.Fatalf("merged counters = %+v", final)
	}
	for _, label := range []string{"canonical", "shared", "loser-a", "loser-b"} {
		if !slices.Contains(final.Tags, label) {
			t.Fatalf("merged tags = %v, missing %q", final.Tags, label)
		}
	}
	var sharedSrc string
	if err := cat.db.QueryRow(`SELECT vt.source FROM video_tags vt JOIN tags t ON t.id = vt.tag_id WHERE vt.video_id='final' AND t.label='shared'`).Scan(&sharedSrc); err != nil || sharedSrc != "manual" {
		t.Fatalf("shared tag source = %q err=%v, want manual", sharedSrc, err)
	}
	for _, id := range []string{"old-a", "old-b", "historical"} {
		if resolved, err := cat.ResolveVideoID(ctx, id); err != nil || resolved != "final" {
			t.Fatalf("ResolveVideoID(%q) = %q err=%v", id, resolved, err)
		}
	}
	var seenCanonical, sharedVisit, uploadVideo string
	var mergedShares, mergedUserEvents int
	_ = cat.db.QueryRow(`SELECT canonical_video_id FROM crawler_seen_sources WHERE source_id='source'`).Scan(&seenCanonical)
	_ = cat.db.QueryRow(`SELECT reaction FROM video_reaction_visits WHERE video_id='final' AND visit_id='v-shared'`).Scan(&sharedVisit)
	_ = cat.db.QueryRow(`SELECT completed_video_id FROM remote_upload_jobs WHERE id='ua'`).Scan(&uploadVideo)
	_ = cat.db.QueryRow(`SELECT COUNT(*) FROM video_shares WHERE video_id='final'`).Scan(&mergedShares)
	_ = cat.db.QueryRow(`SELECT COUNT(*) FROM user_video_events WHERE video_id='final'`).Scan(&mergedUserEvents)
	if seenCanonical != "final" || sharedVisit != "dislike" || uploadVideo != "final" || mergedShares != 2 || mergedUserEvents != 2 {
		t.Fatalf("retargeted state: seen=%q visit=%q upload=%q shares=%d events=%d", seenCanonical, sharedVisit, uploadVideo, mergedShares, mergedUserEvents)
	}
	if r, _ := cat.UserReactionByVideoID(ctx, aliceID, "final"); r != VideoReactionDislike {
		t.Fatalf("alice reaction = %q, want latest dislike", r)
	}
	if r, _ := cat.UserReactionByVideoID(ctx, bobID, "final"); r != VideoReactionLike {
		t.Fatalf("bob reaction = %q, want like", r)
	}
	if jobs, err := cat.ListDuplicateAssetCleanupJobs(ctx, 10); err != nil || len(jobs) != 2 {
		t.Fatalf("cleanup jobs = %+v err=%v", jobs, err)
	}
}

func TestApplyDuplicateVideoDeletionsRevisionGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)

	// Stale revision rejects without partial writes; engagement bumps are ignored, title edits rejected.
	cat, _ := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "dup", Title: "same", Size: 100, PublishedAt: now, CreatedAt: now},
		&Video{ID: "canon", Title: "same", Size: 200, PublishedAt: now, CreatedAt: now},
		&Video{ID: "edited", Title: "same", Size: 100, PublishedAt: now, CreatedAt: now},
	)
	revDup := DuplicateRevision(loadStoredVideo(t, cat, "dup"))
	revCanon := DuplicateRevision(loadStoredVideo(t, cat, "canon"))
	revEdited := DuplicateRevision(loadStoredVideo(t, cat, "edited"))

	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{VideoID: "dup", CanonicalVideoID: "canon", ExpectedRevision: "stale"}}); !errors.Is(err, ErrDuplicatePlanStale) {
		t.Fatalf("stale err=%v", err)
	}
	if jobs, _ := cat.ListDuplicateAssetCleanupJobs(ctx, 10); len(jobs) != 0 {
		t.Fatalf("stale plan enqueued cleanup jobs: %+v", jobs)
	}

	_, _ = cat.IncrementView(ctx, "dup")
	_, _ = cat.IncrementView(ctx, "canon")
	execSQL(t, cat, `UPDATE videos SET title = 'renamed' WHERE id = 'edited'`)

	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{
		VideoID: "edited", CanonicalVideoID: "canon", ExpectedRevision: revEdited, CanonicalExpectedRevision: revCanon,
	}}); !errors.Is(err, ErrDuplicatePlanStale) {
		t.Fatalf("renamed duplicate err=%v, want ErrDuplicatePlanStale", err)
	}
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{
		VideoID: "dup", CanonicalVideoID: "canon", ExpectedRevision: revDup, CanonicalExpectedRevision: revCanon,
	}}); err != nil {
		t.Fatalf("viewed rows should still merge: %v", err)
	}
	if loadStoredVideo(t, cat, "canon").Views != 2 {
		t.Fatalf("merged views = %d, want 2", loadStoredVideo(t, cat, "canon").Views)
	}

	// Regenerating either thumbnail or preview on duplicate or canonical invalidates the plan.
	for _, tc := range []struct {
		name string
		role string
		fn   func(*Catalog, string) error
	}{
		{"thumb/dup", "duplicate", func(c *Catalog, id string) error {
			return c.UpdateVideoMeta(ctx, id, VideoMetaPatch{ThumbnailURL: "/p/thumb/" + id})
		}},
		{"preview/canon", "canonical", func(c *Catalog, id string) error {
			return c.UpdatePreviewForSource(ctx, loadStoredVideo(t, c, id), id+".mp4", "ready")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := openTestCatalog(t)
			for _, id := range []string{"duplicate", "canonical"} {
				seedTestVideos(t, c, &Video{ID: id, Size: 100, ThumbnailURL: "/p/thumb/" + id, PreviewLocal: id + ".mp4", PreviewStatus: "ready", PublishedAt: now, CreatedAt: now})
			}
			rDup := DuplicateRevision(loadStoredVideo(t, c, "duplicate"))
			rCan := DuplicateRevision(loadStoredVideo(t, c, "canonical"))
			if err := tc.fn(c, tc.role); err != nil {
				t.Fatal(err)
			}
			if err := c.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{
				VideoID: "duplicate", CanonicalVideoID: "canonical", ExpectedRevision: rDup, CanonicalExpectedRevision: rCan,
			}}); !errors.Is(err, ErrDuplicatePlanStale) {
				t.Fatalf("regenerated asset err=%v, want ErrDuplicatePlanStale", err)
			}
		})
	}
}

func TestScanAndCrawlerDuplicateRecordsCoalesceAndAbortAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat := openTestCatalogAt(t, path)

	canonical := &Video{ID: "kept", DriveID: "drive-a", FileID: "kept", FileName: "same.mp4", Title: "Kept", Size: 123456789, ContentHash: "same", SampledSHA256: "s2:sample"}
	seedTestVideos(t, cat, canonical)
	source := &Video{ID: "skipped", DriveID: "drive-b", FileID: "skipped", FileName: "same.mp4", Title: "Skipped", Size: canonical.Size, ContentHash: " SAME "}

	// Audit write failure must abort scan skip without silently reporting success.
	execSQL(t, cat, `CREATE TRIGGER fail_dup_rec BEFORE INSERT ON duplicate_records BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
	if inserted, err := cat.InsertScannedVideo(ctx, source, nil); err == nil || inserted {
		t.Fatalf("audit failure hidden: inserted=%v err=%v", inserted, err)
	}
	execSQL(t, cat, `DROP TRIGGER fail_dup_rec`)

	// Repeated observations coalesce into 1 record and survive reopen.
	for range 2 {
		_, _ = cat.IncrementView(ctx, canonical.ID)
		if inserted, err := cat.InsertScannedVideo(ctx, source, nil); err != nil || inserted {
			t.Fatalf("inserted=%v err=%v", inserted, err)
		}
	}
	_ = cat.Close()

	cat = openTestCatalogAt(t, path)
	if inserted, err := cat.InsertScannedVideo(ctx, source, nil); err != nil || inserted {
		t.Fatalf("post-reopen skip: inserted=%v err=%v", inserted, err)
	}
	var reason, origin, outcome, key, evidenceJSON string
	var occurrences int
	if err := cat.db.QueryRow(`SELECT record_key, reason, origin, outcome, evidence, occurrences FROM duplicate_records WHERE video_id='skipped'`).Scan(
		&key, &reason, &origin, &outcome, &evidenceJSON, &occurrences); err != nil {
		t.Fatal(err)
	}
	if key == "" || reason != dedupe.ReasonContentHash || origin != DuplicateOriginScan || outcome != DuplicateOutcomeSkipped || occurrences != 3 {
		t.Fatalf("record = key:%s %s/%s/%s occ=%d", key, reason, origin, outcome, occurrences)
	}
	var ev dedupe.Evidence
	if err := json.Unmarshal([]byte(evidenceJSON), &ev); err != nil || ev.MatchedVideoID != canonical.ID {
		t.Fatalf("evidence = %+v err=%v", ev, err)
	}
	// Audit record does not block future admission after canonical is deleted.
	if err := cat.DeleteVideo(ctx, canonical.ID); err != nil {
		t.Fatal(err)
	}
	if inserted, err := cat.InsertScannedVideo(ctx, source, nil); err != nil || !inserted {
		t.Fatalf("audit record blocked later admission: inserted=%v err=%v", inserted, err)
	}

	// RecordCrawlerDuplicate commits atomically with crawler_seen_sources and coalesces repeats.
	cat2, _ := openTestCatalog(t)
	seedTestVideos(t, cat2, &Video{ID: "kept", DriveID: "other", FileID: "kept", FileName: "kept.mp4", Size: 100, SampledSHA256: "sample"})
	kept := loadStoredVideo(t, cat2, "kept")
	src := &Video{ID: "cskip", DriveID: "crawler", FileID: "cskip", FileName: "cskip.mp4", Size: 100, SampledSHA256: "sample"}
	seen := CrawlerSourceSeen{Kind: "scriptcrawler", DriveID: "crawler", SourceID: "source", Status: "duplicate", Size: 100, SampledSHA256: "sample"}
	evidence := dedupe.NewEvidence(dedupe.ReasonSampledSHA256, kept.ID, kept.ID, "existing_match")

	execSQL(t, cat2, `CREATE TRIGGER fail_cr BEFORE INSERT ON duplicate_records BEGIN SELECT RAISE(ABORT, 'audit failed'); END`)
	if err := cat2.RecordCrawlerDuplicate(ctx, src, kept, seen, evidence); err == nil {
		t.Fatal("expected crawler audit failure")
	}
	var seenCount int
	if err := cat2.db.QueryRow(`SELECT COUNT(*) FROM crawler_seen_sources`).Scan(&seenCount); err != nil || seenCount != 0 {
		t.Fatalf("failed audit committed crawler seen: %d err=%v", seenCount, err)
	}
	execSQL(t, cat2, `DROP TRIGGER fail_cr`)
	for range 2 {
		if err := cat2.RecordCrawlerDuplicate(ctx, src, kept, seen, evidence); err != nil {
			t.Fatal(err)
		}
	}
	assertDuplicateRecords(t, cat2, 1)
	if err := cat2.db.QueryRow(`SELECT occurrences FROM duplicate_records`).Scan(&occurrences); err != nil || occurrences != 2 {
		t.Fatalf("crawler duplicate occurrences = %d err=%v, want 2", occurrences, err)
	}
}

func TestDuplicateRecordsCommitWithTransitiveMerges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, failure := range []string{"", "audit", "retirement"} {
		t.Run("failure="+failure, func(t *testing.T) {
			cat, _ := openTestCatalog(t)
			var candidates []dedupe.Candidate
			for i, id := range []string{"a", "b", "c"} {
				seedTestVideos(t, cat, &Video{
					ID: id, DriveID: "drive", FileID: id, FileName: id + ".mp4", Title: "同一个测试视频标题",
					DurationSeconds: 300, Size: int64(100 * (i + 1)),
					ParentID: id + "-parent", DirName: id + "-directory", AncestorDirIDs: []string{"root", id + "-parent"},
				})
				cand := dedupe.Candidate{ID: id, Size: 200, DurationSeconds: 300, AssetScore: i}
				if id != "c" {
					cand.ContentHash = "hash-ab"
				}
				if id != "a" {
					cand.SampledSHA256 = "s2:sampled-bc"
				}
				candidates = append(candidates, cand)
			}
			plan, err := dedupe.Build(ctx, candidates, dedupe.Options{Channels: dedupe.ChannelExact})
			if err != nil {
				t.Fatal(err)
			}
			if failure == "audit" {
				execSQL(t, cat, `CREATE TRIGGER rej_audit BEFORE INSERT ON duplicate_records WHEN NEW.video_id = 'b' BEGIN SELECT RAISE(ABORT, 'audit'); END`)
			} else if failure == "retirement" {
				execSQL(t, cat, `CREATE TRIGGER rej_ret BEFORE DELETE ON videos WHEN OLD.id = 'b' BEGIN SELECT RAISE(ABORT, 'retire'); END`)
			}
			var dels []DuplicateVideoDeletion
			for _, a := range plan.Actions {
				dels = append(dels, DuplicateVideoDeletion{VideoID: a.VideoID, CanonicalVideoID: a.CanonicalVideoID, Evidence: a.Evidence})
			}
			err = cat.ApplyDuplicateVideoDeletions(ctx, dels)
			if failure != "" {
				if err == nil {
					t.Fatal("expected rollback")
				}
				assertDuplicateRecords(t, cat, 0)
				for _, id := range []string{"a", "b", "c"} {
					if _, err := cat.GetVideo(ctx, id); err != nil {
						t.Fatalf("partial merge removed %s: %v", id, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertDuplicateRecords(t, cat, 2)
			var matched, canonical, matchedJSON string
			if err := cat.db.QueryRow(`SELECT matched_video_id, canonical_video_id, matched_snapshot FROM duplicate_records WHERE video_id='a'`).Scan(&matched, &canonical, &matchedJSON); err != nil {
				t.Fatal(err)
			}
			var snap duplicateSnapshot
			if err := json.Unmarshal([]byte(matchedJSON), &snap); err != nil || matched != "b" || canonical != "c" || snap.FileName != "b.mp4" || !slices.Equal(snap.AncestorDirIDs, []string{"root", "b-parent"}) {
				t.Fatalf("transitive snapshot: matched=%s canonical=%s snap=%+v err=%v", matched, canonical, snap, err)
			}
		})
	}
}

func TestDuplicateReviewsRefreshDismissAndMerge(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "a", Size: 100, DurationSeconds: 300},
		&Video{ID: "b", Size: 200, DurationSeconds: 300},
		&Video{ID: "c", Size: 300, DurationSeconds: 300},
	)
	review := func(l, r string) dedupe.Review {
		return dedupe.Review{LeftID: l, RightID: r, Match: dedupe.Match{
			Stage: dedupe.StageSignature, Reason: dedupe.ReasonSignature, LeftID: l, RightID: r,
			Signature: &mediasig.Comparison{Verdict: mediasig.VerdictProbable, MatchedWindows: 2, Windows: 4},
		}}
	}

	if err := cat.ReplaceDuplicateReviews(ctx, []dedupe.Review{review("b", "a"), review("a", "c")}); err != nil {
		t.Fatal(err)
	}
	list, err := cat.ListDuplicateReviews(ctx, 1, 10)
	if err != nil || list.Total != 2 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	firstSeen := map[string]int64{}
	for _, it := range list.Items {
		firstSeen[it.Left.ID+"-"+it.Right.ID] = it.FirstSeenAt.UnixMilli()
	}
	if _, ok := firstSeen["a-b"]; !ok {
		t.Fatalf("pairs not normalized to id order: %v", firstSeen)
	}

	// Dismissing holds across refresh and retains remaining pair's FirstSeenAt.
	if err := cat.DismissDuplicateReview(ctx, "b", "a"); err != nil {
		t.Fatal(err)
	}
	if err := cat.DismissDuplicateReview(ctx, "a", "b"); !errors.Is(err, ErrDuplicateReviewNotFound) {
		t.Fatalf("second dismiss err=%v", err)
	}
	if err := cat.ReplaceDuplicateReviews(ctx, []dedupe.Review{review("a", "b"), review("a", "c")}); err != nil {
		t.Fatal(err)
	}
	list, _ = cat.ListDuplicateReviews(ctx, 1, 10)
	if list.Total != 1 || list.Items[0].Left.ID != "a" || list.Items[0].Right.ID != "c" || list.Items[0].FirstSeenAt.UnixMilli() != firstSeen["a-c"] {
		t.Fatalf("refreshed list=%+v", list)
	}
	if distinct, err := cat.DismissedDuplicatePairs(ctx); err != nil || !distinct("b", "a") || distinct("a", "c") {
		t.Fatalf("dismissed pairs wrong: err=%v", err)
	}

	// Merging an unreviewed pair fails; merging a reviewed pair retires the video and logs review origin.
	if err := cat.MergeDuplicateReview(ctx, "b", "c"); !errors.Is(err, ErrDuplicateReviewNotFound) {
		t.Fatalf("unreviewed merge err=%v", err)
	}
	if err := cat.MergeDuplicateReview(ctx, "a", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.GetVideo(ctx, "c"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("merged c remained: %v", err)
	}
	if m, err := cat.GetMergedVideo(ctx, "c"); err != nil || m.CanonicalVideoID != "a" {
		t.Fatalf("merged record = %+v err=%v", m, err)
	}
	var origin, sel string
	if err := cat.db.QueryRow(`SELECT origin, selection_reason FROM duplicate_records WHERE video_id='c'`).Scan(&origin, &sel); err != nil || origin != DuplicateOriginReview || sel != "manual_review" {
		t.Fatalf("origin=%q sel=%q err=%v", origin, sel, err)
	}
	if list, _ := cat.ListDuplicateReviews(ctx, 1, 10); list.Total != 0 {
		t.Fatalf("remaining reviews = %+v", list)
	}
}
