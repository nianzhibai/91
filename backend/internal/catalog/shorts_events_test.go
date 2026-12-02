package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAccountScopedReactionsIdempotencyAndSingleUserMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/catalog.db"
	cat, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}

	now := time.Now()
	for _, id := range []string{"v1", "v2"} {
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Simulate pre-upgrade legacy visit reactions before the sole user existed.
	ts := now.UnixMilli()
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO video_reaction_visits (video_id, visit_id, reaction, created_at, updated_at)
VALUES
  ('v1', 'visit-0000000000000001', 'like', ?, ?),
  ('v2', 'visit-0000000000000001', 'dislike', ?, ?)`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed legacy visit reactions: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `UPDATE videos SET likes = 1 WHERE id = 'v1'`); err != nil {
		t.Fatalf("seed v1 likes: %v", err)
	}
	if _, err := cat.db.ExecContext(ctx, `UPDATE videos SET dislikes = 1 WHERE id = 'v2'`); err != nil {
		t.Fatalf("seed v2 dislikes: %v", err)
	}

	// Create sole admin account and reopen to run single-user migration.
	userID, err := cat.CreateUser(ctx, "admin", "hash", "admin")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := cat.Close(); err != nil {
		t.Fatalf("close catalog: %v", err)
	}

	cat, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	r1, err := cat.UserReactionByVideoID(ctx, userID, "v1")
	if err != nil || r1 != VideoReactionLike {
		t.Fatalf("migrated v1 reaction = %q err=%v, want like", r1, err)
	}
	r2, err := cat.UserReactionByVideoID(ctx, userID, "v2")
	if err != nil || r2 != VideoReactionDislike {
		t.Fatalf("migrated v2 reaction = %q err=%v, want dislike", r2, err)
	}

	// Re-liking v1 is idempotent and must not double-increment videos.likes.
	res, err := cat.SetUserReaction(ctx, userID, "v1", VideoReactionLike)
	if err != nil {
		t.Fatalf("idempotent like: %v", err)
	}
	if res.Reaction != VideoReactionLike || res.Likes != 1 || res.Dislikes != 0 {
		t.Fatalf("idempotent like result = %+v, want likes=1 dislikes=0", res)
	}

	// Clearing v1 decrements likes back to 0.
	res, err = cat.SetUserReaction(ctx, userID, "v1", VideoReactionNone)
	if err != nil {
		t.Fatalf("unlike: %v", err)
	}
	if res.Reaction != VideoReactionNone || res.Likes != 0 {
		t.Fatalf("unlike result = %+v, want likes=0", res)
	}

	// Batch lookup returns only non-none reactions.
	batch, err := cat.UserReactionsByVideoIDs(ctx, userID, []string{"v1", "v2"})
	if err != nil {
		t.Fatalf("UserReactionsByVideoIDs: %v", err)
	}
	if len(batch) != 1 || batch["v2"] != VideoReactionDislike {
		t.Fatalf("batch reactions = %#v, want only v2=dislike", batch)
	}
}

func TestRecordUserVideoEventsRetentionLifecycleAndProfileSignals(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, v := range []*Video{
		{
			ID: "v-a", DriveID: "d", FileID: "a", ParentID: "p1",
			Title: "Clip A", Author: "Alice", Tags: []string{"tag1"},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "v-b", DriveID: "d", FileID: "b", ParentID: "p2",
			Title: "Clip B", Author: "Bob", Tags: []string{"tag2"},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	persisted, err := cat.RecordUserVideoEvents(ctx, userID, []UserVideoEventInput{
		{VideoID: "v-a", Kind: UserVideoEventComplete, WatchMS: 12000, DurationMS: 12000, LoopCount: 1, CreatedAt: now.Add(-time.Hour)},
		{VideoID: "v-b", Kind: UserVideoEventSkip, WatchMS: 800, DurationMS: 15000, CreatedAt: now.AddDate(0, 0, -100)}, // pruned by 90d retention
		{VideoID: "non-existent", Kind: UserVideoEventPartial, WatchMS: 3000},                                           // silently ignored
	}, now)
	if err != nil {
		t.Fatalf("RecordUserVideoEvents: %v", err)
	}
	if len(persisted) != 2 || persisted[0].VideoID != "v-a" || persisted[1].VideoID != "v-b" {
		t.Fatalf("persisted = %+v, want [v-a v-b]", persisted)
	}

	if _, err := cat.SetUserReaction(ctx, userID, "v-b", VideoReactionLike); err != nil {
		t.Fatalf("like v-b: %v", err)
	}

	signals, err := cat.LoadUserWatchSignals(ctx, userID, now)
	if err != nil {
		t.Fatalf("LoadUserWatchSignals: %v", err)
	}
	if len(signals.Events) != 1 || signals.Events[0].VideoID != "v-a" || signals.Events[0].LoopCount != 1 {
		t.Fatalf("events = %+v, want only recent v-a", signals.Events)
	}
	if len(signals.Reactions) != 1 || signals.Reactions[0].VideoID != "v-b" || signals.Reactions[0].Reaction != VideoReactionLike {
		t.Fatalf("reactions = %+v, want v-b like", signals.Reactions)
	}
	if signals.Videos["v-a"] == nil || signals.Videos["v-b"] == nil {
		t.Fatalf("missing hydrated video metadata in signals: %+v", signals.Videos)
	}

	// Deleting the user cleans up both user_video_reactions and user_video_events.
	if err := cat.DeleteUser(ctx, userID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	var remainingReactions, remainingEvents int
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_reactions WHERE user_id = ?`, userID).Scan(&remainingReactions)
	_ = cat.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_video_events WHERE user_id = ?`, userID).Scan(&remainingEvents)
	if remainingReactions != 0 || remainingEvents != 0 {
		t.Fatalf("leftover user rows after DeleteUser: reactions=%d events=%d", remainingReactions, remainingEvents)
	}
}

func TestUserReactionAndEventIndexesAndBoundaryPruning(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	explain := func(query string, args ...any) string {
		rows, err := cat.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan explain: %v", err)
			}
			details = append(details, detail)
		}
		return strings.Join(details, " | ")
	}

	likePlan := explain(`
SELECT video_id, updated_at
  FROM user_video_reactions
 WHERE user_id = ?
   AND reaction = 'like'
   AND reaction != 'none'
 ORDER BY updated_at DESC
 LIMIT ?`, 1, 500)
	if !strings.Contains(likePlan, "idx_user_video_reactions_user_reaction_time") || strings.Contains(likePlan, "TEMP B-TREE") {
		t.Fatalf("unexpected like plan: %s", likePlan)
	}

	dislikePlan := explain(`
SELECT video_id, updated_at
  FROM user_video_reactions
 WHERE user_id = ?
   AND reaction = 'dislike'
   AND reaction != 'none'`, 1)
	if !strings.Contains(dislikePlan, "idx_user_video_reactions_user_reaction_time") || strings.Contains(dislikePlan, "TEMP B-TREE") {
		t.Fatalf("unexpected dislike plan: %s", dislikePlan)
	}

	eventPlan := explain(`
SELECT video_id, source, kind, watch_ms, duration_ms, loop_count, created_at
  FROM user_video_events
 WHERE user_id = ?
   AND created_at >= ?
   AND kind != 'skip'
 ORDER BY created_at DESC, id DESC
 LIMIT ?`, 1, 0, 1000)
	if !strings.Contains(eventPlan, "idx_user_video_events_user_time_id") || strings.Contains(eventPlan, "TEMP B-TREE") {
		t.Fatalf("unexpected user_video_events plan: %s", eventPlan)
	}

	userID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := cat.UpsertVideo(ctx, &Video{
		ID: "v1", DriveID: "d", FileID: "v1", Title: "v1",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	// ClearUserLike must leave a stored dislike untouched.
	if _, err := cat.SetUserReaction(ctx, userID, "v1", VideoReactionDislike); err != nil {
		t.Fatalf("dislike v1: %v", err)
	}
	res, err := cat.ClearUserLike(ctx, userID, "v1")
	if err != nil {
		t.Fatalf("ClearUserLike on disliked: %v", err)
	}
	if res.Reaction != VideoReactionDislike || res.Dislikes != 1 || res.Likes != 0 {
		t.Fatalf("ClearUserLike altered dislike: %+v", res)
	}

	// Verify boundary-based pruning retains exactly maxRows newest entries,
	// breaking equal-timestamp ties by id DESC.
	tSame := now.Add(-time.Hour)
	if _, err := cat.RecordUserVideoEvents(ctx, userID, []UserVideoEventInput{
		{VideoID: "v1", Kind: UserVideoEventSkip, CreatedAt: now.Add(-2 * time.Hour)},
		{VideoID: "v1", Kind: UserVideoEventPartial, CreatedAt: tSame},
		{VideoID: "v1", Kind: UserVideoEventComplete, CreatedAt: tSame},
		{VideoID: "v1", Kind: UserVideoEventComplete, CreatedAt: tSame},
		{VideoID: "v1", Kind: UserVideoEventComplete, CreatedAt: now},
	}, now); err != nil {
		t.Fatalf("record events: %v", err)
	}

	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()
	if err := pruneUserVideoEventsTx(ctx, tx, userID, 0, 3); err != nil {
		t.Fatalf("pruneUserVideoEventsTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit prune: %v", err)
	}

	signals, err := cat.LoadUserWatchSignals(ctx, userID, now)
	if err != nil {
		t.Fatalf("LoadUserWatchSignals: %v", err)
	}
	if len(signals.Events) != 3 {
		t.Fatalf("remaining events = %d, want 3", len(signals.Events))
	}
	for _, ev := range signals.Events {
		if ev.Kind != UserVideoEventComplete {
			t.Fatalf("expected only newest 3 complete events to remain, got %+v", signals.Events)
		}
	}
}

func TestDeleteUserRevertsVideoReactionCountersAndDislikesSurviveManyLikes(t *testing.T) {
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
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"sole-like", "shared-like", "sole-dislike"} {
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	if _, err := cat.SetUserReaction(ctx, aliceID, "sole-like", VideoReactionLike); err != nil {
		t.Fatalf("alice sole-like: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "shared-like", VideoReactionLike); err != nil {
		t.Fatalf("alice shared-like: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, bobID, "shared-like", VideoReactionLike); err != nil {
		t.Fatalf("bob shared-like: %v", err)
	}
	if _, err := cat.SetUserReaction(ctx, aliceID, "sole-dislike", VideoReactionDislike); err != nil {
		t.Fatalf("alice sole-dislike: %v", err)
	}

	// Delete alice: sole-like reverts to 0 and clears last_liked_at, shared-like
	// drops from 2 to 1 while keeping last_liked_at, and sole-dislike reverts to 0.
	if err := cat.DeleteUser(ctx, aliceID); err != nil {
		t.Fatalf("DeleteUser(alice): %v", err)
	}
	soleLike, err := cat.GetVideo(ctx, "sole-like")
	if err != nil {
		t.Fatalf("get sole-like: %v", err)
	}
	if soleLike.Likes != 0 || !soleLike.LastLikedAt.IsZero() {
		t.Fatalf("sole-like after DeleteUser = likes:%d lastLikedAt:%v, want 0 and zero", soleLike.Likes, soleLike.LastLikedAt)
	}
	sharedLike, err := cat.GetVideo(ctx, "shared-like")
	if err != nil {
		t.Fatalf("get shared-like: %v", err)
	}
	if sharedLike.Likes != 1 || sharedLike.LastLikedAt.IsZero() {
		t.Fatalf("shared-like after DeleteUser = likes:%d lastLikedAt:%v, want 1 and non-zero", sharedLike.Likes, sharedLike.LastLikedAt)
	}
	soleDislike, err := cat.GetVideo(ctx, "sole-dislike")
	if err != nil {
		t.Fatalf("get sole-dislike: %v", err)
	}
	if soleDislike.Dislikes != 0 {
		t.Fatalf("sole-dislike after DeleteUser = dislikes:%d, want 0", soleDislike.Dislikes)
	}

	// Recreating a user with the same username and liking again keeps exact count 1.
	alice2ID, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("recreate alice: %v", err)
	}
	res, err := cat.SetUserReaction(ctx, alice2ID, "sole-like", VideoReactionLike)
	if err != nil || res.Likes != 1 {
		t.Fatalf("re-like after recreating user = %+v err=%v, want likes=1", res, err)
	}

	// Older dislikes must survive even when a user has more likes than userProfileReactionLimit.
	if _, err := cat.db.ExecContext(ctx, `
INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
VALUES (?, 'sole-dislike', 'dislike', 1, 1)`, bobID); err != nil {
		t.Fatalf("seed old dislike: %v", err)
	}
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at)
VALUES (?, ?, 'like', ?, ?)`)
	if err != nil {
		t.Fatalf("prepare like insert: %v", err)
	}
	for i := 0; i < userProfileReactionLimit+20; i++ {
		ts := now.Add(time.Duration(i+1) * time.Second).UnixMilli()
		if _, err := stmt.ExecContext(ctx, bobID, fmt.Sprintf("many-like-%04d", i), ts, ts); err != nil {
			t.Fatalf("insert like %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit likes: %v", err)
	}

	signals, err := cat.LoadUserWatchSignals(ctx, bobID, now)
	if err != nil {
		t.Fatalf("LoadUserWatchSignals: %v", err)
	}
	foundDislike := false
	likeCount := 0
	for _, r := range signals.Reactions {
		if r.Reaction == VideoReactionDislike && r.VideoID == "sole-dislike" {
			foundDislike = true
		}
		if r.Reaction == VideoReactionLike {
			likeCount++
		}
	}
	if !foundDislike {
		t.Fatal("old dislike was evicted by newer likes; dislikes must load independently of the like cap")
	}
	if likeCount != userProfileReactionLimit {
		t.Fatalf("loaded likes = %d, want cap %d", likeCount, userProfileReactionLimit)
	}
	if signals.Videos["sole-dislike"] != nil {
		t.Fatal("disliked video metadata should not be fetched unnecessarily")
	}
}

func TestRecommendationScanCapAllowsStreamingRecallPastTwoThousandExcludes(t *testing.T) {
	if got := recommendationScanLimit(10, 2500, maxRecommendationStreamScanCap); got != 2510 {
		t.Fatalf("stream scan limit = %d, want 2510", got)
	}
	if got := recommendationScanLimit(10, 2500, maxRecommendationSortScanCap); got != maxRecommendationSortScanCap {
		t.Fatalf("sort scan limit = %d, want %d", got, maxRecommendationSortScanCap)
	}

	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const excludedCount = 2100
	const survivingCount = 5
	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO videos (
	id, drive_id, file_id, title, author, duration_seconds,
	thumbnail_url, badges, tags, published_at, created_at, updated_at, hidden
) VALUES (?, 'd1', ?, ?, 'AuthorX', 30, '', '[]', '[]', ?, ?, ?, 0)`)
	if err != nil {
		t.Fatalf("prepare insert: %v", err)
	}
	excludeIDs := make([]string, 0, excludedCount)
	for i := 0; i < excludedCount+survivingCount; i++ {
		id := fmt.Sprintf("v-%04d", i)
		pubMS := now.Add(-time.Duration(i) * time.Second).UnixMilli()
		if _, err := stmt.ExecContext(ctx, id, id, id, pubMS, pubMS, pubMS); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if i < excludedCount {
			excludeIDs = append(excludeIDs, id)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit videos: %v", err)
	}

	gotLatest, err := cat.RecallRecommendationsHotAndLatest(ctx, excludeIDs, 0, survivingCount, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsHotAndLatest: %v", err)
	}
	if len(gotLatest) != survivingCount {
		t.Fatalf("latest recall with %d excludes returned %d items, want %d", excludedCount, len(gotLatest), survivingCount)
	}
	if gotLatest[0].Summary.ID != fmt.Sprintf("v-%04d", excludedCount) {
		t.Fatalf("first surviving latest item = %q, want v-%04d", gotLatest[0].Summary.ID, excludedCount)
	}

	gotAuthor, err := cat.RecallRecommendationsByAuthor(ctx, "AuthorX", excludeIDs, false, survivingCount, nil, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsByAuthor: %v", err)
	}
	if len(gotAuthor) != survivingCount {
		t.Fatalf("author recall with %d excludes returned %d items, want %d", excludedCount, len(gotAuthor), survivingCount)
	}
}
