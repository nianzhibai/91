package catalog

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUserVideoSeenBackfillMigrationRunsOnce(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/catalog.db"
	cat, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}

	userID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, v := range []*Video{
		{ID: "watched-vid", DriveID: "d", FileID: "w", Title: "Watched", PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "liked-vid", DriveID: "d", FileID: "l", Title: "Liked", PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "hidden-vid", DriveID: "d", FileID: "h", Title: "Hidden", Hidden: true, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
	} {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	// Simulate an existing pre-upgrade DB: events and likes present, no
	// user_video_seen rows yet, and migration flag absent.
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_events (user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at)
VALUES (?, 'watched-vid', 'shorts', 'complete', 9000, 9000, 0, ?),
       (?, 'hidden-vid', 'shorts', 'complete', 9000, 9000, 0, ?)`,
		userID, now.UnixMilli(), userID, now.UnixMilli()); err != nil {
		t.Fatalf("seed legacy events: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
VALUES (?, 'liked-vid', 'like', ?, ?),
       (?, 'hidden-vid', 'like', ?, ?)`,
		userID, now.UnixMilli(), now.UnixMilli(), userID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatalf("seed legacy reactions: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `DELETE FROM user_video_seen`); err != nil {
		t.Fatalf("clear seen: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, userVideoSeenBackfillKey); err != nil {
		t.Fatalf("clear migration flag: %v", err)
	}
	if err := cat.Close(); err != nil {
		t.Fatalf("close before reopen: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen catalog: %v", err)
	}
	seenMap, err := reopened.UserSeenVideoIDs(ctx, userID, []string{"watched-vid", "liked-vid", "hidden-vid"})
	if err != nil {
		t.Fatalf("UserSeenVideoIDs: %v", err)
	}
	if _, ok := seenMap["watched-vid"]; !ok {
		t.Fatal("expected watched-vid to be backfilled into user_video_seen")
	}
	if _, ok := seenMap["liked-vid"]; !ok {
		t.Fatal("expected liked-vid to be backfilled into user_video_seen")
	}
	if _, ok := seenMap["hidden-vid"]; ok {
		t.Fatal("hidden video must not be backfilled into user_video_seen")
	}

	// Clearing user_video_seen and reopening must NOT re-run the one-time backfill.
	cleared, err := reopened.ResetUserVideoSeen(ctx, userID)
	if err != nil || cleared != 2 {
		t.Fatalf("ResetUserVideoSeen = %d err=%v, want 2", cleared, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close after reset: %v", err)
	}

	third, err := Open(dbPath)
	if err != nil {
		t.Fatalf("third open: %v", err)
	}
	defer third.Close()
	afterReopen, err := third.UserSeenVideoIDs(ctx, userID, []string{"watched-vid", "liked-vid"})
	if err != nil {
		t.Fatalf("UserSeenVideoIDs after third open: %v", err)
	}
	if len(afterReopen) != 0 {
		t.Fatalf("backfill ran a second time after reset: %v", afterReopen)
	}
}

func TestShortsSeenRecallFiltersLikedIndexAndLifecycle(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	aliceID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bobID, err := cat.CreateUser(ctx, "bob", "hash", "user")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	const total = 40
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("v-%02d", i)
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			Author: "SharedAuthor", Tags: []string{"anime"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute),
			CreatedAt:   now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Reject unknown event sources while accepting detail + shorts sources.
	if _, err := cat.RecordUserVideoEvents(ctx, aliceID, []UserVideoEventInput{
		{VideoID: "v-00", Source: "bogus", Kind: UserVideoEventComplete, WatchMS: 10000, CreatedAt: now},
	}, now); !errors.Is(err, ErrInvalidUserVideoEventSource) {
		t.Fatalf("invalid source err = %v, want ErrInvalidUserVideoEventSource", err)
	}

	// Mark the first 37 videos seen (v-00 via detail, v-01..v-36 via shorts),
	// dislike v-37, leaving only v-38 and v-39 unseen & eligible.
	events := make([]UserVideoEventInput, 0, 37)
	events = append(events, UserVideoEventInput{
		VideoID: "v-00", Source: UserVideoEventSourceDetail, Kind: UserVideoEventComplete, WatchMS: 12000, CreatedAt: now,
	})
	for i := 1; i < 37; i++ {
		events = append(events, UserVideoEventInput{
			VideoID: fmt.Sprintf("v-%02d", i), Source: UserVideoEventSourceShorts, Kind: UserVideoEventPartial, WatchMS: 5000, CreatedAt: now.Add(time.Duration(i) * time.Second),
		})
	}
	if _, err := cat.RecordUserVideoEvents(ctx, aliceID, events, now); err != nil {
		t.Fatalf("RecordUserVideoEvents: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "v-37", VideoReactionDislike); err != nil {
		t.Fatalf("dislike v-37: %v", err)
	}

	stats, err := cat.GetShortsSeenStats(ctx, aliceID)
	if err != nil {
		t.Fatalf("GetShortsSeenStats: %v", err)
	}
	if stats.Seen != 37 || stats.Eligible != 39 || stats.Remaining != 2 {
		t.Fatalf("stats = %+v, want seen=37 eligible=39 remaining=2", stats)
	}

	// Even with 95% of videos already seen, every recall channel must find the
	// remaining 2 unseen items without starvation.
	filter := RecallUserFilter{UserID: aliceID, ExcludeSeen: true, ExcludeDisliked: true, ExcludeSelfLikedHot: true}
	rng := rand.New(rand.NewPCG(1, 2))

	tagItems, err := cat.RecallRecommendationsByTags(ctx, []string{"anime"}, nil, false, 10, 10, rng, filter)
	if err != nil {
		t.Fatalf("RecallRecommendationsByTags: %v", err)
	}
	if got := recommendationItemIDs(tagItems); !slices.Equal(got, []string{"v-38", "v-39"}) {
		t.Fatalf("tag recall with 95%% seen = %v, want [v-38 v-39]", got)
	}

	authorItems, err := cat.RecallRecommendationsByAuthor(ctx, "SharedAuthor", nil, false, 10, rng, filter)
	if err != nil {
		t.Fatalf("RecallRecommendationsByAuthor: %v", err)
	}
	if got := recommendationItemIDs(authorItems); !slices.Equal(got, []string{"v-38", "v-39"}) {
		t.Fatalf("author recall with 95%% seen = %v, want [v-38 v-39]", got)
	}

	// Have Bob like v-38 (unseen by Alice) and Alice like v-02; after Alice
	// resets her seen cycle, hot recall with ExcludeSelfLikedHot must still
	// include Bob's liked v-38 while suppressing Alice's own liked v-02.
	if _, err := cat.SetUserReaction(ctx, bobID, "v-38", VideoReactionLike); err != nil {
		t.Fatalf("bob like v-38: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "v-02", VideoReactionLike); err != nil {
		t.Fatalf("alice like v-02: %v", err)
	}
	if _, err := cat.ResetUserVideoSeen(ctx, aliceID); err != nil {
		t.Fatalf("reset alice seen: %v", err)
	}
	hotOnly, err := cat.RecallRecommendationsHotAndLatest(ctx, nil, 10, 0, filter)
	if err != nil {
		t.Fatalf("RecallRecommendationsHotAndLatest: %v", err)
	}
	if got := recommendationItemIDs(hotOnly); !slices.Equal(got, []string{"v-38"}) {
		t.Fatalf("hot recall with ExcludeSelfLikedHot = %v, want [v-38] (not alice's own v-02)", got)
	}

	// Verify ListUserLikedVideoIDs orders most-recently-liked first and drives
	// from the partial user_video_reactions index (only the video_id tie-breaker
	// needs a local LAST TERM sort).
	time.Sleep(2 * time.Millisecond)
	if _, err := cat.SetUserReaction(ctx, aliceID, "v-05", VideoReactionLike); err != nil {
		t.Fatalf("alice like v-05: %v", err)
	}
	likedIDs, err := cat.ListUserLikedVideoIDs(ctx, aliceID)
	if err != nil {
		t.Fatalf("ListUserLikedVideoIDs: %v", err)
	}
	if !slices.Equal(likedIDs, []string{"v-05", "v-02"}) {
		t.Fatalf("likedIDs = %v, want [v-05 v-02]", likedIDs)
	}
	planRows, err := cat.db.QueryContext(ctx, `EXPLAIN QUERY PLAN
SELECT r.video_id
  FROM user_video_reactions AS r
  JOIN videos ON videos.id = r.video_id
 WHERE r.user_id = ?
   AND r.reaction = 'like'
   AND r.reaction != 'none'
   AND COALESCE(videos.hidden, 0) = 0
   AND `+activeDriveWhereSQL+`
   AND `+uniqueVideoWhereSQL+`
 ORDER BY r.updated_at DESC, r.video_id ASC`, aliceID)
	if err != nil {
		t.Fatalf("explain liked query: %v", err)
	}
	var planLines []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			planRows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	_ = planRows.Close()
	plan := strings.Join(planLines, " | ")
	if !strings.Contains(plan, "idx_user_video_reactions_user_reaction_time") {
		t.Fatalf("liked query did not use reaction time index: %s", plan)
	}

	// Lifecycle: dedupe merge moves user_video_seen to canonical, video delete
	// removes it, and user delete clears both seen and owned shorts sessions.
	if _, err := cat.RecordUserVideoEvents(ctx, aliceID, []UserVideoEventInput{
		{VideoID: "v-10", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now},
		{VideoID: "v-11", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now.Add(time.Minute)},
	}, now); err != nil {
		t.Fatalf("seed dedupe seen: %v", err)
	}
	v10, err := cat.GetVideo(ctx, "v-10")
	if err != nil {
		t.Fatalf("get v-10: %v", err)
	}
	v11, err := cat.GetVideo(ctx, "v-11")
	if err != nil {
		t.Fatalf("get v-11: %v", err)
	}
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{
		{
			VideoID:                   "v-11",
			CanonicalVideoID:          "v-10",
			ExpectedRevision:          DuplicateRevision(v11),
			CanonicalExpectedRevision: DuplicateRevision(v10),
		},
	}); err != nil {
		t.Fatalf("ApplyDuplicateVideoDeletions: %v", err)
	}
	var mergedSeenAt int64
	if err := cat.db.QueryRowContext(ctx, `SELECT seen_at FROM user_video_seen WHERE user_id = ? AND video_id = 'v-10'`, aliceID).Scan(&mergedSeenAt); err != nil {
		t.Fatalf("query merged seen: %v", err)
	}
	if mergedSeenAt != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("merged seen_at = %d, want %d", mergedSeenAt, now.Add(time.Minute).UnixMilli())
	}
	var staleSeen int
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_seen WHERE video_id = 'v-11'`).Scan(&staleSeen)
	if staleSeen != 0 {
		t.Fatalf("stale duplicate seen rows = %d, want 0", staleSeen)
	}

	// Video delete cleans user_video_seen.
	if err := cat.DeleteVideoGroup(ctx, "v-10", VideoDeletionOptions{}, time.Time{}, nil, nil); err != nil {
		t.Fatalf("delete v-10: %v", err)
	}
	var remainingV10 int
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_seen WHERE video_id = 'v-10'`).Scan(&remainingV10)
	if remainingV10 != 0 {
		t.Fatalf("seen rows after video delete = %d, want 0", remainingV10)
	}

	// Persist an owned session for Alice, then delete Alice -> both seen and owned sessions vanish.
	if err := cat.SaveShortsFeedSnapshot(ctx, "alice-owned-tok", &ShortsFeedSnapshot{
		Version: 2, Mode: "liked", OwnerUserID: aliceID, VideoIDs: []string{"v-05"},
	}, now); err != nil {
		t.Fatalf("SaveShortsFeedSnapshot: %v", err)
	}
	if err := cat.DeleteUser(ctx, aliceID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	var aliceSeen, aliceSessions int
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_seen WHERE user_id = ?`, aliceID).Scan(&aliceSeen)
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM shorts_feed_sessions WHERE owner_user_id = ?`, aliceID).Scan(&aliceSessions)
	if aliceSeen != 0 || aliceSessions != 0 {
		t.Fatalf("after DeleteUser: seen=%d sessions=%d, want 0/0", aliceSeen, aliceSessions)
	}
}

func TestCreateShortsUnseenSnapshotDoesNotAcquireWriteLockOnReadPathAndSkipsCrowding(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "reader", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"v1", "v2", "v3"} {
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id, Tags: []string{"anime"},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Verify positive events are not crowded out by >userProfileEventLimit skips.
	if _, err := cat.RecordUserVideoEvents(ctx, userID, []UserVideoEventInput{
		{VideoID: "v1", Source: UserVideoEventSourceShorts, Kind: UserVideoEventComplete, WatchMS: 10000, CreatedAt: now.Add(-time.Hour)},
	}, now); err != nil {
		t.Fatalf("record positive event: %v", err)
	}
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin skip seed: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO user_video_events (user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at)
VALUES (?, 'v2', 'shorts', 'skip', 400, 10000, 0, ?)`)
	if err != nil {
		t.Fatalf("prepare skip seed: %v", err)
	}
	for i := 0; i < userProfileEventLimit+50; i++ {
		if _, err := stmt.ExecContext(ctx, userID, now.Add(time.Duration(i)*time.Millisecond).UnixMilli()); err != nil {
			t.Fatalf("seed skip %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit skip seed: %v", err)
	}
	signals, err := cat.LoadUserWatchSignals(ctx, userID, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("LoadUserWatchSignals: %v", err)
	}
	if len(signals.Events) != 1 || signals.Events[0].VideoID != "v1" || signals.Events[0].Source != UserVideoEventSourceShorts {
		t.Fatalf("expected positive v1 to survive %d skips, got %+v", userProfileEventLimit+50, signals.Events)
	}

	// Hold an IMMEDIATE write barrier on another connection: CreateShortsUnseenSnapshot
	// must complete on the unseen read path without contending for the write lock.
	barrier, err := cat.BeginWriteBarrier(ctx)
	if err != nil {
		t.Fatalf("BeginWriteBarrier: %v", err)
	}
	defer barrier.Close()

	readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	res, err := cat.CreateShortsUnseenSnapshot(readCtx, userID, "random", "")
	if err != nil {
		t.Fatalf("CreateShortsUnseenSnapshot blocked on write barrier: %v", err)
	}
	if res.CycleReset || res.Snapshot.Total() != 2 {
		t.Fatalf("unexpected unseen snapshot under write barrier: cycleReset=%v total=%d", res.CycleReset, res.Snapshot.Total())
	}
}

func TestSingleUnseenVideoWithAfterDoesNotSpuriouslyResetCycle(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "solo", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"sole-vid", "disliked-vid"} {
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	// Watch and then dislike disliked-vid so a stale row exists in user_video_seen
	// while sole-vid is the only eligible video and has never been seen.
	if _, err := cat.RecordUserVideoEvents(ctx, userID, []UserVideoEventInput{
		{VideoID: "disliked-vid", Kind: UserVideoEventSkip, WatchMS: 500, CreatedAt: now},
	}, now); err != nil {
		t.Fatalf("seed disliked-vid seen: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, userID, "disliked-vid", VideoReactionDislike); err != nil {
		t.Fatalf("dislike disliked-vid: %v", err)
	}
	if err := cat.SaveShortsFeedSnapshot(ctx, "sibling-random", &ShortsFeedSnapshot{
		Version: 2, Mode: "random", OwnerUserID: userID, VideoIDs: []string{"sole-vid"},
	}, now); err != nil {
		t.Fatalf("save sibling snapshot: %v", err)
	}

	// Opening after=sole-vid before sole-vid is seen must NOT claim CycleReset
	// or invalidate sibling sessions.
	res, err := cat.CreateShortsUnseenSnapshot(ctx, userID, "random", "sole-vid")
	if err != nil {
		t.Fatalf("CreateShortsUnseenSnapshot unseen sole-vid: %v", err)
	}
	if res.CycleReset {
		t.Fatal("expected CycleReset=false when sole eligible video was never seen")
	}
	if res.Snapshot.Total() != 1 {
		t.Fatalf("snapshot total = %d, want 1", res.Snapshot.Total())
	}
	if snap, _, err := cat.LoadShortsFeedSnapshot(ctx, "sibling-random"); err != nil || snap == nil {
		t.Fatalf("sibling snapshot unexpectedly invalidated without cycle reset: snap=%v err=%v", snap, err)
	}

	// Once sole-vid IS seen, requesting a new snapshot genuinely resets the cycle.
	if _, err := cat.RecordUserVideoEvents(ctx, userID, []UserVideoEventInput{
		{VideoID: "sole-vid", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now},
	}, now); err != nil {
		t.Fatalf("mark sole-vid seen: %v", err)
	}
	resetRes, err := cat.CreateShortsUnseenSnapshot(ctx, userID, "random", "sole-vid")
	if err != nil {
		t.Fatalf("CreateShortsUnseenSnapshot seen sole-vid: %v", err)
	}
	if !resetRes.CycleReset || resetRes.Snapshot.Total() != 1 {
		t.Fatalf("expected genuine CycleReset=true total=1, got cycleReset=%v total=%d", resetRes.CycleReset, resetRes.Snapshot.Total())
	}
	if snap, _, err := cat.LoadShortsFeedSnapshot(ctx, "sibling-random"); err != nil || snap != nil {
		t.Fatalf("sibling snapshot should be invalidated on genuine cycle reset: snap=%v err=%v", snap, err)
	}
}

func TestScanBroadTagWindowsShortCircuitsWhenTailExhaustsTag(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("tag-v-%d", i)
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id, Tags: []string{"broad-test"},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	tagIDs, err := cat.resolveTagIDsByLabels(ctx, []string{"broad-test"})
	if err != nil || len(tagIDs) != 1 {
		t.Fatalf("resolve broad-test tag: ids=%v err=%v", tagIDs, err)
	}

	calls := 0
	if err := cat.scanBroadTagWindows(ctx, tagIDs[0], false, 20, 20, rand.New(rand.NewPCG(1, 2)), RecallUserFilter{}, func(querySQL string, args ...any) (int, error) {
		calls++
		// Fewer rows than tailLimit means the tail query already scanned the entire tag.
		return 5, nil
	}); err != nil {
		t.Fatalf("scanBroadTagWindows: %v", err)
	}
	if calls != 1 {
		t.Fatalf("scanBroadTagWindows issued %d queries after tail exhausted tag, want 1", calls)
	}
}
