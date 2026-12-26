package catalog

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestRandomVideosExcludingAndReadyThumbnails(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	for i := range 4 {
		id := fmt.Sprintf("ready-%d", i)
		seedTestVideos(t, cat, &Video{ID: id, ThumbnailURL: "/p/thumb/" + id, PublishedAt: now.Add(time.Duration(i) * time.Second)})
	}
	for i := range 2 {
		seedTestVideos(t, cat, &Video{ID: fmt.Sprintf("pending-%d", i), PublishedAt: now})
	}
	seedTestVideos(t, cat, &Video{ID: "hidden", FileID: "f-hidden"})
	_ = cat.MarkInvalidSizeSources(ctx, "drive", []string{"f-hidden"})

	if total, err := cat.CountVisibleVideos(ctx); err != nil || total != 6 {
		t.Fatalf("visible count = %d err=%v, want 6", total, err)
	}
	got, err := cat.RandomVideosExcluding(ctx, []string{"ready-0", "ready-1", "pending-0", "pending-1"}, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("RandomVideosExcluding = %d err=%v, want 2 remaining", len(got), err)
	}
	if got0, err := cat.RandomVideosExcluding(ctx, nil, 0); err != nil || got0 != nil {
		t.Fatalf("limit 0 = %v err=%v, want nil", got0, err)
	}
	ready, err := cat.RandomVideosWithReadyThumbnailsExcluding(ctx, []string{"ready-0"}, 10)
	if err != nil || len(ready) != 3 {
		t.Fatalf("RandomVideosWithReadyThumbnailsExcluding = %d err=%v, want 3", len(ready), err)
	}
	for _, v := range ready {
		if v.ID == "ready-0" || v.ThumbnailURL == "" {
			t.Fatalf("unexpected ready video: %+v", v)
		}
	}
}

func TestShortsFeedSessionRoundTripAndPruning(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.Now()

	// Round trip preserves shuffled order, supports touch/overwrite/delete, and rejects empty tokens.
	if err := cat.SaveShortsFeed(ctx, "", []string{"v1"}, base); err == nil {
		t.Fatal("empty token accepted")
	}
	if err := cat.SaveShortsFeed(ctx, "tok-a", []string{"v3", "v1", "v2"}, base); err != nil {
		t.Fatal(err)
	}
	if ids, at, err := cat.LoadShortsFeed(ctx, "tok-a"); err != nil || !slices.Equal(ids, []string{"v3", "v1", "v2"}) || at.UnixMilli() != base.UnixMilli() {
		t.Fatalf("load = %v/%v err=%v", ids, at, err)
	}
	touched := base.Add(time.Hour)
	_ = cat.TouchShortsFeed(ctx, "tok-a", touched)
	if _, at, _ := cat.LoadShortsFeed(ctx, "tok-a"); at.UnixMilli() != touched.UnixMilli() {
		t.Fatalf("touch time = %v, want %v", at, touched)
	}
	_ = cat.SaveShortsFeed(ctx, "tok-a", []string{"v9"}, touched)
	if ids, _, _ := cat.LoadShortsFeed(ctx, "tok-a"); !slices.Equal(ids, []string{"v9"}) {
		t.Fatalf("overwrite = %v", ids)
	}
	_ = cat.DeleteShortsFeed(ctx, "tok-a")
	if ids, _, _ := cat.LoadShortsFeed(ctx, "tok-a"); ids != nil {
		t.Fatalf("deleted feed still loaded: %v", ids)
	}

	// PruneShortsFeeds enforces both age cutoff and max-session cap.
	for i := range 5 {
		_ = cat.SaveShortsFeed(ctx, "t-"+strconv.Itoa(i), []string{"v"}, base.Add(time.Duration(i)*time.Minute))
	}
	if err := cat.PruneShortsFeeds(ctx, base.Add(2*time.Minute), 10); err != nil {
		t.Fatal(err)
	}
	if err := cat.PruneShortsFeeds(ctx, base, 2); err != nil {
		t.Fatal(err)
	}
	for i, wantAlive := range []bool{false, false, false, true, true} {
		ids, _, err := cat.LoadShortsFeed(ctx, "t-"+strconv.Itoa(i))
		if err != nil || (ids != nil) != wantAlive {
			t.Fatalf("t-%d alive=%v err=%v, want %v", i, ids != nil, err, wantAlive)
		}
	}
}

func TestUserVideoEventsRetentionPruningAndDislikeSignalCap(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	uid, _ := cat.CreateUser(ctx, "viewer", "hash", "user")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	seedTestVideos(t, cat,
		&Video{ID: "va", Author: "Alice", Tags: []string{"t1"}, PublishedAt: now},
		&Video{ID: "vb", Author: "Bob", Tags: []string{"t2"}, PublishedAt: now},
		&Video{ID: "disliked", PublishedAt: now},
	)

	// 90-day retention prunes old events, ignores non-existent videos, and hydrates recent signals.
	persisted, err := cat.RecordUserVideoEvents(ctx, uid, []UserVideoEventInput{
		{VideoID: "va", Kind: UserVideoEventComplete, WatchMS: 12000, DurationMS: 12000, LoopCount: 1, CreatedAt: now.Add(-time.Hour)},
		{VideoID: "vb", Kind: UserVideoEventSkip, WatchMS: 800, DurationMS: 15000, CreatedAt: now.AddDate(0, 0, -100)},
		{VideoID: "missing", Kind: UserVideoEventPartial, WatchMS: 3000},
	}, now)
	if err != nil || len(persisted) != 2 {
		t.Fatalf("persisted = %+v err=%v", persisted, err)
	}

	// Boundary pruning keeps exact newest maxRows breaking timestamp ties by id DESC.
	tSame := now.Add(-30 * time.Minute)
	_, _ = cat.RecordUserVideoEvents(ctx, uid, []UserVideoEventInput{
		{VideoID: "va", Kind: UserVideoEventPartial, CreatedAt: tSame},
		{VideoID: "va", Kind: UserVideoEventComplete, CreatedAt: tSame},
		{VideoID: "va", Kind: UserVideoEventComplete, CreatedAt: now},
	}, now)
	tx, _ := cat.db.BeginTx(ctx, nil)
	if err := pruneUserVideoEventsTx(ctx, tx, uid, 0, 2); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	_ = tx.Commit()
	signals, err := cat.LoadUserWatchSignals(ctx, uid, now)
	if err != nil || len(signals.Events) != 2 || signals.Events[0].Kind != UserVideoEventComplete || signals.Events[1].Kind != UserVideoEventComplete {
		t.Fatalf("pruned events = %+v err=%v", signals.Events, err)
	}

	// Older dislikes survive even when user has >userProfileReactionLimit newer likes.
	if _, err := cat.db.ExecContext(ctx, `INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at) VALUES (?, 'disliked', 'dislike', 1, 1)`, uid); err != nil {
		t.Fatal(err)
	}
	tx, _ = cat.db.BeginTx(ctx, nil)
	stmt, _ := tx.PrepareContext(ctx, `INSERT INTO user_video_reactions (user_id, video_id, reaction, created_at, updated_at) VALUES (?, ?, 'like', ?, ?)`)
	for i := range userProfileReactionLimit + 20 {
		ts := now.Add(time.Duration(i+1) * time.Second).UnixMilli()
		_, _ = stmt.ExecContext(ctx, uid, fmt.Sprintf("like-%04d", i), ts, ts)
	}
	_ = stmt.Close()
	_ = tx.Commit()

	signals, err = cat.LoadUserWatchSignals(ctx, uid, now)
	if err != nil {
		t.Fatal(err)
	}
	foundDislike, likeCount := false, 0
	for _, r := range signals.Reactions {
		if r.Reaction == VideoReactionDislike && r.VideoID == "disliked" {
			foundDislike = true
		}
		if r.Reaction == VideoReactionLike {
			likeCount++
		}
	}
	if !foundDislike || likeCount != userProfileReactionLimit || signals.Videos["disliked"] != nil {
		t.Fatalf("dislike=%v likes=%d hydratedDisliked=%v", foundDislike, likeCount, signals.Videos["disliked"] != nil)
	}
}

func TestShortsSeenRecallFiltersAndLifecycle(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	aliceID, _ := cat.CreateUser(ctx, "alice", "hash", "user")
	bobID, _ := cat.CreateUser(ctx, "bob", "hash", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	for i := range 40 {
		id := fmt.Sprintf("v-%02d", i)
		seedTestVideos(t, cat, &Video{ID: id, Author: "SharedAuthor", Tags: []string{"anime"}, PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now})
	}
	if _, err := cat.RecordUserVideoEvents(ctx, aliceID, []UserVideoEventInput{{VideoID: "v-00", Source: "bogus", Kind: UserVideoEventComplete, CreatedAt: now}}, now); !errors.Is(err, ErrInvalidUserVideoEventSource) {
		t.Fatalf("invalid source err=%v", err)
	}

	events := make([]UserVideoEventInput, 0, 37)
	events = append(events, UserVideoEventInput{VideoID: "v-00", Source: UserVideoEventSourceDetail, Kind: UserVideoEventComplete, WatchMS: 12000, CreatedAt: now})
	for i := 1; i < 37; i++ {
		events = append(events, UserVideoEventInput{VideoID: fmt.Sprintf("v-%02d", i), Source: UserVideoEventSourceShorts, Kind: UserVideoEventPartial, WatchMS: 5000, CreatedAt: now.Add(time.Duration(i) * time.Second)})
	}
	_, _ = cat.RecordUserVideoEvents(ctx, aliceID, events, now)
	_, _ = cat.SetUserReaction(ctx, aliceID, "v-37", VideoReactionDislike)

	if stats, err := cat.GetShortsSeenStats(ctx, aliceID); err != nil || stats.Seen != 37 || stats.Eligible != 39 || stats.Remaining != 2 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}

	// With 95% seen, tag and author recall still find the remaining 2 unseen videos; ExcludeSelfLikedHot suppresses Alice's own likes.
	filter := RecallUserFilter{UserID: aliceID, ExcludeSeen: true, ExcludeDisliked: true, ExcludeSelfLikedHot: true}
	rng := rand.New(rand.NewPCG(1, 2))
	if items, err := cat.RecallRecommendationsByTags(ctx, []string{"anime"}, nil, false, 10, 10, rng, filter); err != nil || !slices.Equal(recommendationItemIDs(items), []string{"v-38", "v-39"}) {
		t.Fatalf("tag recall = %v err=%v", recommendationItemIDs(items), err)
	}
	if items, err := cat.RecallRecommendationsByAuthor(ctx, "SharedAuthor", nil, false, 10, rng, filter); err != nil || !slices.Equal(recommendationItemIDs(items), []string{"v-38", "v-39"}) {
		t.Fatalf("author recall = %v err=%v", recommendationItemIDs(items), err)
	}
	_, _ = cat.SetUserReaction(ctx, bobID, "v-38", VideoReactionLike)
	_, _ = cat.SetUserReaction(ctx, aliceID, "v-02", VideoReactionLike)
	time.Sleep(2 * time.Millisecond)
	_, _ = cat.SetUserReaction(ctx, aliceID, "v-05", VideoReactionLike)
	_, _ = cat.ResetUserVideoSeen(ctx, aliceID)
	if hot, err := cat.RecallRecommendationsHotAndLatest(ctx, nil, 10, 0, filter); err != nil || !slices.Equal(recommendationItemIDs(hot), []string{"v-38"}) {
		t.Fatalf("hot recall excluding self-likes = %v err=%v", recommendationItemIDs(hot), err)
	}
	if liked, err := cat.ListUserLikedVideoIDs(ctx, aliceID); err != nil || !slices.Equal(liked, []string{"v-05", "v-02"}) {
		t.Fatalf("ListUserLikedVideoIDs = %v err=%v", liked, err)
	}

	// Lifecycle: dedupe merges user_video_seen onto canonical; video delete cleans seen; user delete cleans seen + owned sessions.
	_, _ = cat.RecordUserVideoEvents(ctx, aliceID, []UserVideoEventInput{
		{VideoID: "v-10", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now},
		{VideoID: "v-11", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now.Add(time.Minute)},
	}, now)
	v10, v11 := loadStoredVideo(t, cat, "v-10"), loadStoredVideo(t, cat, "v-11")
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []DuplicateVideoDeletion{{
		VideoID: "v-11", CanonicalVideoID: "v-10", ExpectedRevision: DuplicateRevision(v11), CanonicalExpectedRevision: DuplicateRevision(v10),
	}}); err != nil {
		t.Fatal(err)
	}
	var mergedSeenAt int64
	if err := cat.db.QueryRow(`SELECT seen_at FROM user_video_seen WHERE user_id=? AND video_id='v-10'`, aliceID).Scan(&mergedSeenAt); err != nil || mergedSeenAt != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("merged seen_at = %d err=%v", mergedSeenAt, err)
	}
	_ = cat.DeleteVideoGroup(ctx, "v-10", VideoDeletionOptions{}, time.Time{}, nil, nil)
	var remV10 int
	_ = cat.db.QueryRow(`SELECT COUNT(*) FROM user_video_seen WHERE video_id='v-10'`).Scan(&remV10)
	if remV10 != 0 {
		t.Fatalf("seen rows after video delete = %d", remV10)
	}

	_ = cat.SaveShortsFeedSnapshot(ctx, "alice-tok", &ShortsFeedSnapshot{Version: 2, Mode: "liked", OwnerUserID: aliceID, VideoIDs: []string{"v-05"}}, now)
	if err := cat.DeleteUser(ctx, aliceID); err != nil {
		t.Fatal(err)
	}
	var seenN, sessN int
	_ = cat.db.QueryRow(`SELECT COUNT(*) FROM user_video_seen WHERE user_id=?`, aliceID).Scan(&seenN)
	_ = cat.db.QueryRow(`SELECT COUNT(*) FROM shorts_feed_sessions WHERE owner_user_id=?`, aliceID).Scan(&sessN)
	if seenN != 0 || sessN != 0 {
		t.Fatalf("after DeleteUser: seen=%d sessions=%d", seenN, sessN)
	}
}

func TestCreateShortsUnseenSnapshotReadLockAndSkipCrowding(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	uid, _ := cat.CreateUser(ctx, "reader", "hash", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	seedTestVideos(t, cat,
		&Video{ID: "v1", Tags: []string{"anime"}, PublishedAt: now},
		&Video{ID: "v2", Tags: []string{"anime"}, PublishedAt: now},
		&Video{ID: "v3", Tags: []string{"anime"}, PublishedAt: now},
	)

	// Positive events are not crowded out by >userProfileEventLimit skips.
	_, _ = cat.RecordUserVideoEvents(ctx, uid, []UserVideoEventInput{{VideoID: "v1", Source: UserVideoEventSourceShorts, Kind: UserVideoEventComplete, WatchMS: 10000, CreatedAt: now.Add(-time.Hour)}}, now)
	tx, _ := cat.db.BeginTx(ctx, nil)
	stmt, _ := tx.PrepareContext(ctx, `INSERT INTO user_video_events (user_id, video_id, source, kind, watch_ms, duration_ms, loop_count, created_at) VALUES (?, 'v2', 'shorts', 'skip', 400, 10000, 0, ?)`)
	for i := range userProfileEventLimit + 50 {
		_, _ = stmt.ExecContext(ctx, uid, now.Add(time.Duration(i)*time.Millisecond).UnixMilli())
	}
	_ = stmt.Close()
	_ = tx.Commit()
	if signals, err := cat.LoadUserWatchSignals(ctx, uid, now.Add(time.Minute)); err != nil || len(signals.Events) != 1 || signals.Events[0].VideoID != "v1" {
		t.Fatalf("positive event crowded out: %+v err=%v", signals.Events, err)
	}

	// Unseen read path must not contend on an active IMMEDIATE write barrier.
	barrier, err := cat.BeginWriteBarrier(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.Close()
	readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if res, err := cat.CreateShortsUnseenSnapshot(readCtx, uid, "random", ""); err != nil || res.CycleReset || res.Snapshot.Total() != 2 {
		t.Fatalf("unseen snapshot under write barrier = %+v err=%v", res, err)
	}
}

func TestSingleUnseenVideoWithAfterCycleReset(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	uid, _ := cat.CreateUser(ctx, "solo", "hash", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	seedTestVideos(t, cat, &Video{ID: "sole-vid", PublishedAt: now}, &Video{ID: "disliked-vid", PublishedAt: now})

	_, _ = cat.RecordUserVideoEvents(ctx, uid, []UserVideoEventInput{{VideoID: "disliked-vid", Kind: UserVideoEventSkip, WatchMS: 500, CreatedAt: now}}, now)
	_, _ = cat.SetUserReaction(ctx, uid, "disliked-vid", VideoReactionDislike)
	_ = cat.SaveShortsFeedSnapshot(ctx, "sibling", &ShortsFeedSnapshot{Version: 2, Mode: "random", OwnerUserID: uid, VideoIDs: []string{"sole-vid"}}, now)

	// Unseen sole video with after=sole-vid must NOT spuriously reset cycle or invalidate sibling session.
	if res, err := cat.CreateShortsUnseenSnapshot(ctx, uid, "random", "sole-vid"); err != nil || res.CycleReset || res.Snapshot.Total() != 1 {
		t.Fatalf("unseen sole-vid = %+v err=%v", res, err)
	}
	if snap, _, err := cat.LoadShortsFeedSnapshot(ctx, "sibling"); err != nil || snap == nil {
		t.Fatalf("sibling invalidated without reset: %v %v", snap, err)
	}

	// Once sole-vid IS seen, requesting a new snapshot triggers genuine cycle reset and invalidates sibling.
	_, _ = cat.RecordUserVideoEvents(ctx, uid, []UserVideoEventInput{{VideoID: "sole-vid", Kind: UserVideoEventComplete, WatchMS: 5000, CreatedAt: now}}, now)
	if res, err := cat.CreateShortsUnseenSnapshot(ctx, uid, "random", "sole-vid"); err != nil || !res.CycleReset || res.Snapshot.Total() != 1 {
		t.Fatalf("seen sole-vid = %+v err=%v", res, err)
	}
	if snap, _, err := cat.LoadShortsFeedSnapshot(ctx, "sibling"); err != nil || snap != nil {
		t.Fatalf("sibling survived genuine reset: %v %v", snap, err)
	}
}
