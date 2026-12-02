package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestAccountScopedReactionsAcrossDetailAndShorts(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userA, err := cat.CreateUser(ctx, "alice", "hash", "user")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	userB, err := cat.CreateUser(ctx, "bob", "hash", "user")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "v-1", DriveID: "d", FileID: "f-1", Title: "Clip 1",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed video: %v", err)
	}

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	router.Get("/api/video/{id}", srv.handleVideoDetail)
	router.Get("/api/shorts/next", srv.handleShortsNext)

	// Alice likes v-1 without passing visitId.
	req := httptest.NewRequest(http.MethodPut, "/api/video/v-1/reaction", bytes.NewBufferString(`{"reaction":"like"}`))
	req = req.WithContext(auth.WithUserID(req.Context(), userA))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("alice like status = %d body=%s", rr.Code, rr.Body.String())
	}

	// Detail endpoint returns reaction="like" for Alice and empty for Bob.
	for _, tc := range []struct {
		name   string
		userID int64
		want   catalog.VideoReaction
	}{
		{name: "alice", userID: userA, want: catalog.VideoReactionLike},
		{name: "bob", userID: userB, want: ""},
	} {
		detailReq := httptest.NewRequest(http.MethodGet, "/api/video/v-1", nil)
		detailReq = detailReq.WithContext(auth.WithUserID(detailReq.Context(), tc.userID))
		detailRR := httptest.NewRecorder()
		router.ServeHTTP(detailRR, detailReq)
		if detailRR.Code != http.StatusOK {
			t.Fatalf("%s detail status = %d", tc.name, detailRR.Code)
		}
		var detail VideoDetailDTO
		if err := json.NewDecoder(detailRR.Body).Decode(&detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
		if detail.Reaction != tc.want {
			t.Fatalf("%s detail reaction = %q, want %q", tc.name, detail.Reaction, tc.want)
		}
	}

	// Shorts endpoint hydrates account reaction without requiring visitId.
	shortsReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=latest&count=5", nil)
	shortsReq = shortsReq.WithContext(auth.WithUserID(shortsReq.Context(), userA))
	shortsRR := httptest.NewRecorder()
	router.ServeHTTP(shortsRR, shortsReq)
	if shortsRR.Code != http.StatusOK {
		t.Fatalf("shorts status = %d body=%s", shortsRR.Code, shortsRR.Body.String())
	}
	var feed shortsFeedResponse
	if err := json.NewDecoder(shortsRR.Body).Decode(&feed); err != nil {
		t.Fatalf("decode shorts: %v", err)
	}
	if len(feed.Items) != 1 || feed.Items[0].Reaction != catalog.VideoReactionLike {
		t.Fatalf("shorts items = %#v, want v-1 reaction=like", feed.Items)
	}
}

func TestShortsEventsAndPersonalizedHybridRecommendation(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	videos := []*catalog.Video{
		{ID: "ep-1", DriveID: "d1", FileID: "ep-1", ParentID: "series-dir", FileName: "Anime_1.mp4", Title: "Anime 1", Author: "StudioA", Tags: []string{"anime"}, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "ep-2", DriveID: "d1", FileID: "ep-2", ParentID: "series-dir", FileName: "Anime_2.mp4", Title: "Anime 2", Author: "StudioA", Tags: []string{"anime"}, PublishedAt: now.Add(-time.Minute), CreatedAt: now, UpdatedAt: now},
		{ID: "ep-3", DriveID: "d1", FileID: "ep-3", ParentID: "series-dir", FileName: "Anime_3.mp4", Title: "Anime 3", Author: "StudioA", Tags: []string{"anime"}, PublishedAt: now.Add(-2 * time.Minute), CreatedAt: now, UpdatedAt: now},
		{ID: "ep-4", DriveID: "d1", FileID: "ep-4", ParentID: "series-dir", FileName: "Anime_4.mp4", Title: "Anime 4", Author: "StudioA", Tags: []string{"anime"}, PublishedAt: now.Add(-3 * time.Minute), CreatedAt: now, UpdatedAt: now},
		{ID: "disliked-anime", DriveID: "d1", FileID: "disliked-anime", ParentID: "other-anime", FileName: "Other.mp4", Title: "Other Anime", Author: "StudioA", Tags: []string{"anime"}, Likes: 99, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "cross-anime", DriveID: "d1", FileID: "cross-anime", ParentID: "other-anime-2", FileName: "Cross.mp4", Title: "Cross Anime", Author: "StudioB", Tags: []string{"anime"}, PublishedAt: now.AddDate(-1, 0, 0), CreatedAt: now, UpdatedAt: now},
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("explore-%02d", i)
		videos = append(videos, &catalog.Video{
			ID: id, DriveID: "d2", FileID: id, ParentID: fmt.Sprintf("ex-%02d", i),
			FileName: id + ".mp4", Title: "Explore " + id, Author: fmt.Sprintf("Creator-%02d", i),
			Tags: []string{"variety"}, PublishedAt: now.AddDate(-2, 0, -i), CreatedAt: now, UpdatedAt: now,
		})
	}
	for _, v := range videos {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	srv := &Server{
		Catalog:       cat,
		shortsFeedNow: func() time.Time { return now },
	}
	router := chi.NewRouter()
	router.Post("/api/shorts/events", srv.handleShortsEvents)
	router.Get("/api/shorts/next", srv.handleShortsNext)
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)

	// Warm the profile cache before posting events so we also verify incremental
	// updates fold positive signals and ignore unknown/deleted video IDs.
	if _, err := srv.loadUserProfile(ctx, userID); err != nil {
		t.Fatalf("warm loadUserProfile: %v", err)
	}

	// Report a complete+loop event on ep-1 and one unknown video ID (ignored).
	eventsReq := httptest.NewRequest(http.MethodPost, "/api/shorts/events", bytes.NewBufferString(`{
		"events": [
			{"videoId":"ep-1","kind":"complete","watchMs":15000,"durationMs":15000,"loopCount":1},
			{"videoId":"deleted-video","kind":"skip","watchMs":400}
		]
	}`))
	eventsReq = eventsReq.WithContext(auth.WithUserID(eventsReq.Context(), userID))
	eventsRR := httptest.NewRecorder()
	router.ServeHTTP(eventsRR, eventsReq)
	if eventsRR.Code != http.StatusOK {
		t.Fatalf("events status = %d body=%s", eventsRR.Code, eventsRR.Body.String())
	}
	var eventsResp shortsEventsResponse
	if err := json.NewDecoder(eventsRR.Body).Decode(&eventsResp); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	if eventsResp.Accepted != 1 {
		t.Fatalf("accepted = %d, want 1", eventsResp.Accepted)
	}
	warmedAfterEvents, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("loadUserProfile after events: %v", err)
	}
	if warmedAfterEvents.TagWeights["anime"] <= 0 {
		t.Fatalf("expected accepted event video ep-1 to contribute anime affinity: %+v", warmedAfterEvents.TagWeights)
	}
	seenAfterEvents, err := cat.UserSeenVideoIDs(ctx, userID, []string{"ep-1", "deleted-video"})
	if err != nil {
		t.Fatalf("UserSeenVideoIDs after events: %v", err)
	}
	if _, ok := seenAfterEvents["ep-1"]; !ok {
		t.Fatal("expected accepted event video ep-1 to enter user_video_seen")
	}
	if _, polluted := seenAfterEvents["deleted-video"]; polluted {
		t.Fatal("unknown/deleted event video must not pollute user_video_seen")
	}

	// Dislike disliked-anime; it should be suppressed without penalizing anime/StudioA.
	dislikeReq := httptest.NewRequest(http.MethodPut, "/api/video/disliked-anime/reaction", bytes.NewBufferString(`{"reaction":"dislike"}`))
	dislikeReq = dislikeReq.WithContext(auth.WithUserID(dislikeReq.Context(), userID))
	dislikeRR := httptest.NewRecorder()
	router.ServeHTTP(dislikeRR, dislikeReq)
	if dislikeRR.Code != http.StatusOK {
		t.Fatalf("dislike status = %d", dislikeRR.Code)
	}

	// Request personalized shorts batch after ep-1.
	nextReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&count=5&after=ep-1", nil)
	nextReq = nextReq.WithContext(auth.WithUserID(nextReq.Context(), userID))
	nextRR := httptest.NewRecorder()
	router.ServeHTTP(nextRR, nextReq)
	if nextRR.Code != http.StatusOK {
		t.Fatalf("shorts recommend status = %d body=%s", nextRR.Code, nextRR.Body.String())
	}
	var batch shortsFeedResponse
	if err := json.NewDecoder(nextRR.Body).Decode(&batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if len(batch.Items) != 5 {
		t.Fatalf("batch size = %d, want 5", len(batch.Items))
	}
	ids := make([]string, len(batch.Items))
	for i, item := range batch.Items {
		ids[i] = item.ID
	}
	if slices.Contains(ids, "disliked-anime") {
		t.Fatalf("disliked video must be suppressed: %v", ids)
	}
	if ids[0] != "ep-2" || ids[1] != "ep-3" {
		t.Fatalf("expected contiguous series continuation ep-2 then ep-3: %v", ids)
	}
	if !slices.Contains(ids, "cross-anime") {
		t.Fatalf("expected cross-directory anime video (not penalized by single dislike): %v", ids)
	}

	// Concurrent replay at cursor=0 must be race-free and return identical IDs.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replayReq := httptest.NewRequest(
				http.MethodGet,
				"/api/shorts/next?mode=recommend&count=5&feedToken="+batch.FeedToken+"&cursor=0&after=ep-1",
				nil,
			)
			replayReq = replayReq.WithContext(auth.WithUserID(replayReq.Context(), userID))
			replayRR := httptest.NewRecorder()
			router.ServeHTTP(replayRR, replayReq)
			if replayRR.Code != http.StatusOK {
				errs <- fmt.Errorf("replay status = %d", replayRR.Code)
				return
			}
			var replayed shortsFeedResponse
			if err := json.NewDecoder(replayRR.Body).Decode(&replayed); err != nil {
				errs <- err
				return
			}
			gotIDs := make([]string, len(replayed.Items))
			for j, item := range replayed.Items {
				gotIDs[j] = item.ID
			}
			if !slices.Equal(gotIDs, ids) {
				errs <- fmt.Errorf("replay ids = %v, want %v", gotIDs, ids)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestShortsRecommendExploreCursorPrecisionUnlikePreservesDislikeAndCacheBounds(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Seed 20 videos: 6 anime + 14 explore so a batch of 5 pulls 15 explore
	// candidates but only consumes ~1 explore slot per batch.
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("anime-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d1", FileID: id, ParentID: fmt.Sprintf("p-anime-%02d", i),
			Title: id, Author: fmt.Sprintf("AuthorA-%02d", i), Tags: []string{"anime"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	for i := 0; i < 14; i++ {
		id := fmt.Sprintf("explore-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d2", FileID: id, ParentID: fmt.Sprintf("p-exp-%02d", i),
			Title: id, Author: fmt.Sprintf("AuthorE-%02d", i), Tags: []string{"misc"},
			PublishedAt: now.AddDate(-1, 0, -i), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	srv := &Server{
		Catalog:       cat,
		shortsFeedNow: func() time.Time { return now },
	}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	router.Delete("/api/video/{id}/like", srv.handleUnlike)
	router.Get("/api/shorts/next", srv.handleShortsNext)

	// Dislike anime-00, then call legacy DELETE /like -> dislike must stay intact.
	dislikeReq := httptest.NewRequest(http.MethodPut, "/api/video/anime-00/reaction", bytes.NewBufferString(`{"reaction":"dislike"}`))
	dislikeReq = dislikeReq.WithContext(auth.WithUserID(dislikeReq.Context(), userID))
	dislikeRR := httptest.NewRecorder()
	router.ServeHTTP(dislikeRR, dislikeReq)
	if dislikeRR.Code != http.StatusOK {
		t.Fatalf("dislike status = %d", dislikeRR.Code)
	}
	unlikeReq := httptest.NewRequest(http.MethodDelete, "/api/video/anime-00/like", nil)
	unlikeReq = unlikeReq.WithContext(auth.WithUserID(unlikeReq.Context(), userID))
	unlikeRR := httptest.NewRecorder()
	router.ServeHTTP(unlikeRR, unlikeReq)
	if unlikeRR.Code != http.StatusOK {
		t.Fatalf("unlike status = %d", unlikeRR.Code)
	}
	storedReaction, err := cat.UserReactionByVideoID(ctx, userID, "anime-00")
	if err != nil || storedReaction != catalog.VideoReactionDislike {
		t.Fatalf("reaction after DELETE /like = %q err=%v, want dislike", storedReaction, err)
	}

	// Like anime-01 so the user enters personalized mode.
	likeReq := httptest.NewRequest(http.MethodPut, "/api/video/anime-01/reaction", bytes.NewBufferString(`{"reaction":"like"}`))
	likeReq = likeReq.WithContext(auth.WithUserID(likeReq.Context(), userID))
	likeRR := httptest.NewRecorder()
	router.ServeHTTP(likeRR, likeReq)
	if likeRR.Code != http.StatusOK {
		t.Fatalf("like status = %d", likeRR.Code)
	}

	// Request first personalized batch of 5; exploreCursor should advance only
	// past the consumed explore item(s), not jump across the full 15-item window.
	nextReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&count=5", nil)
	nextReq = nextReq.WithContext(auth.WithUserID(nextReq.Context(), userID))
	nextRR := httptest.NewRecorder()
	router.ServeHTTP(nextRR, nextReq)
	if nextRR.Code != http.StatusOK {
		t.Fatalf("shorts next status = %d body=%s", nextRR.Code, nextRR.Body.String())
	}
	var batch shortsFeedResponse
	if err := json.NewDecoder(nextRR.Body).Decode(&batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	session := srv.shortsRecommendSession(batch.FeedToken, userID, false)
	if session == nil {
		t.Fatal("expected personalized shorts session")
	}
	session.mu.Lock()
	exploreCursor := session.exploreCursor
	session.mu.Unlock()
	if exploreCursor >= 15 {
		t.Fatalf("exploreCursor jumped to %d across entire lookahead window; expected precise advancement", exploreCursor)
	}

	// Generic ttlCache enforces capacity bounds and CAS invalidates on concurrent races.
	var bounded ttlCache[int64, int]
	for i := int64(1); i <= 10; i++ {
		_, _, ver, _ := bounded.get(i, now)
		bounded.setIfVersion(i, int(i), ver, now, time.Duration(i)*time.Minute, 4)
	}
	if len(bounded.entries) != 4 {
		t.Fatalf("bounded ttlCache len = %d, want 4", len(bounded.entries))
	}
	if _, _, _, ok := bounded.get(1, now); ok {
		t.Fatal("expected earliest-expiring entry to be evicted")
	}
	baseVer, warm := bounded.snapshotVersion(10, now)
	if !warm {
		t.Fatal("expected key 10 to be warm")
	}
	// Simulate a concurrent rebuild advancing key 10's version before CAS runs.
	_, _, curVer, _ := bounded.get(10, now)
	bounded.setIfVersion(10, 99, curVer, now, 10*time.Minute, 4)
	if bounded.updateCAS(10, baseVer, now, func(v int) int { return v + 1 }) {
		t.Fatal("stale CAS must fail rather than double-applying on top of a concurrent rebuild")
	}
	if _, _, _, stillWarm := bounded.get(10, now); stillWarm {
		t.Fatal("failed CAS must invalidate the entry for a clean rebuild")
	}

	// Per-key versioning: mutations on key B must never abort an in-flight cold
	// rebuild for key A, while invalidating key A itself still rejects stale writes.
	_, _, tokenA, _ := bounded.get(100, now)
	_, _, tokenB, _ := bounded.get(200, now)
	bounded.setIfVersion(200, 2000, tokenB, now, 10*time.Minute, 8)
	bVer, _ := bounded.snapshotVersion(200, now)
	bounded.updateCAS(200, bVer, now, func(v int) int { return v + 1 })
	bounded.invalidateKey(200)
	bounded.setIfVersion(100, 1000, tokenA, now, 10*time.Minute, 8)
	if gotA, _, _, ok := bounded.get(100, now); !ok || gotA != 1000 {
		t.Fatalf("mutations to key 200 aborted key 100 rebuild: got=%d ok=%v", gotA, ok)
	}
	_, _, staleTokenA, _ := bounded.get(100, now)
	bounded.invalidateKey(100)
	bounded.setIfVersion(100, 9999, staleTokenA, now, 10*time.Minute, 8)
	if _, _, _, ok := bounded.get(100, now); ok {
		t.Fatal("invalidating key 100 must still reject stale rebuild for key 100")
	}
	// Compaction keeps keyVersions bounded and bumps globalEpoch so pre-compaction
	// tokens cannot slip past dropped per-key versions.
	var compactCache ttlCache[int64, int]
	_, _, preCompactToken, _ := compactCache.get(999, now)
	for i := int64(1); i <= 25; i++ {
		_, _, tok, _ := compactCache.get(i, now)
		compactCache.setIfVersion(i, int(i), tok, now, time.Duration(i)*time.Minute, 2)
	}
	if len(compactCache.keyVersions) > 2*8+1 {
		t.Fatalf("keyVersions did not compact: len=%d", len(compactCache.keyVersions))
	}
	compactCache.setIfVersion(999, 999, preCompactToken, now, time.Minute, 2)
	if _, _, _, ok := compactCache.get(999, now); ok {
		t.Fatal("pre-compaction token must be rejected after globalEpoch bump")
	}

	// Incremental watch-event & reaction updates keep warm userProfiles cache alive
	// without rebuilding, while unliking cleanly invalidates the cached entry.
	warmProfile, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("warm loadUserProfile: %v", err)
	}
	baseAnimeWeight := warmProfile.TagWeights["anime"]

	evMutation := srv.beginUserProfileMutation(userID, now)
	srv.applyUserProfileWatchEvents(ctx, userID, evMutation, []catalog.UserVideoEventInput{
		{VideoID: "anime-02", Kind: catalog.UserVideoEventComplete, WatchMS: 10000, DurationMS: 10000, LoopCount: 1, CreatedAt: now},
		{VideoID: "explore-00", Kind: catalog.UserVideoEventSkip, WatchMS: 500, CreatedAt: now},
	}, now)
	afterEv, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("loadUserProfile after watch events: %v", err)
	}
	if afterEv.TagWeights["anime"] <= baseAnimeWeight {
		t.Fatalf("expected incremental watch event to raise anime weight: before=%f after=%f", baseAnimeWeight, afterEv.TagWeights["anime"])
	}
	if afterEv.TagWeights["misc"] != 0 {
		t.Fatalf("skip must not add positive tag affinity: %v", afterEv.TagWeights)
	}
	// Pure-skip batches must not invalidate or mutate a warm cached profile.
	skipVerBefore, skipWarmBefore := srv.recommendCache.userProfiles.snapshotVersion(userID, now)
	if !skipWarmBefore {
		t.Fatal("expected warm cache before pure-skip batch")
	}
	skipMutation := srv.beginUserProfileMutation(userID, now)
	srv.applyUserProfileWatchEvents(ctx, userID, skipMutation, []catalog.UserVideoEventInput{
		{VideoID: "explore-02", Kind: catalog.UserVideoEventSkip, WatchMS: 300, CreatedAt: now},
	}, now)
	skipVerAfter, skipWarmAfter := srv.recommendCache.userProfiles.snapshotVersion(userID, now)
	if !skipWarmAfter || skipVerAfter != skipVerBefore {
		t.Fatalf("pure-skip batch churned warm profile cache: before=(%d,%v) after=(%d,%v)", skipVerBefore, skipWarmBefore, skipVerAfter, skipWarmAfter)
	}

	dislikeMutation := srv.beginUserProfileMutation(userID, now)
	srv.applyUserProfileReaction(ctx, userID, dislikeMutation, "explore-01", catalog.VideoReactionNone, catalog.VideoReactionDislike)
	afterDislike, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("loadUserProfile after dislike: %v", err)
	}
	if _, ok := afterDislike.DislikedIDs["explore-01"]; !ok {
		t.Fatal("expected dislike to enter DislikedIDs incrementally")
	}

	// Removing a prior like must invalidate the cache so the weight is dropped.
	unlikeMutation := srv.beginUserProfileMutation(userID, now)
	srv.applyUserProfileReaction(ctx, userID, unlikeMutation, "anime-01", catalog.VideoReactionLike, catalog.VideoReactionNone)
	if _, _, _, stillCached := srv.recommendCache.userProfiles.get(userID, now); stillCached {
		t.Fatal("expected removing a like to invalidate cached user profile")
	}

	// Pre-write snapshot must prevent double-counting when a concurrent rebuild
	// reads newly written events/reactions before applyUserProfile* runs.
	// Case A: cache was cold before write, then populated by a concurrent reader
	// right after RecordUserVideoEvents committed.
	coldMutation := srv.beginUserProfileMutation(userID, now)
	if coldMutation.warm {
		t.Fatal("expected cold profile cache before watch event write")
	}
	persisted, err := cat.RecordUserVideoEvents(ctx, userID, []catalog.UserVideoEventInput{
		{VideoID: "anime-03", Kind: catalog.UserVideoEventComplete, WatchMS: 10000, DurationMS: 10000, CreatedAt: now},
	}, now)
	if err != nil || len(persisted) != 1 {
		t.Fatalf("record anime-03 event = %+v err=%v", persisted, err)
	}
	rebuiltAfterWrite, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("concurrent rebuild after event write: %v", err)
	}
	wantAnimeWeight := rebuiltAfterWrite.TagWeights["anime"]
	// Applying with the pre-write cold mutation must invalidate instead of
	// adding anime-03 a second time on top of rebuiltAfterWrite.
	srv.applyUserProfileWatchEvents(ctx, userID, coldMutation, persisted, now)
	if _, _, _, stillCached := srv.recommendCache.userProfiles.get(userID, now); stillCached {
		t.Fatal("cold pre-write mutation must invalidate post-write cached rebuild")
	}
	finalAfterEvent, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("reload after cold invalidation: %v", err)
	}
	if finalAfterEvent.TagWeights["anime"] != wantAnimeWeight {
		t.Fatalf("event weight double-counted: got=%f want=%f", finalAfterEvent.TagWeights["anime"], wantAnimeWeight)
	}

	// Case B: cache was warm before reaction write, then invalidated and rebuilt
	// with the newly written like before applyUserProfileReaction runs.
	warmReactionMutation := srv.beginUserProfileMutation(userID, now)
	if !warmReactionMutation.warm {
		t.Fatal("expected warm cache before reaction write")
	}
	res, err := cat.SetUserReaction(ctx, userID, "anime-04", catalog.VideoReactionLike)
	if err != nil {
		t.Fatalf("like anime-04: %v", err)
	}
	srv.InvalidateUserProfile(userID)
	rebuiltWithLike, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("concurrent rebuild after like write: %v", err)
	}
	wantAfterLike := rebuiltWithLike.TagWeights["anime"]
	srv.applyUserProfileReaction(ctx, userID, warmReactionMutation, "anime-04", res.Previous, res.Reaction)
	if _, _, _, stillCached := srv.recommendCache.userProfiles.get(userID, now); stillCached {
		t.Fatal("stale pre-write warm mutation must invalidate concurrent rebuild")
	}
	finalAfterLike, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("reload after reaction CAS miss: %v", err)
	}
	if finalAfterLike.TagWeights["anime"] != wantAfterLike {
		t.Fatalf("like weight double-counted: got=%f want=%f", finalAfterLike.TagWeights["anime"], wantAfterLike)
	}
}

func TestShortsRecommendSessionIsBoundToItsAccount(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	srv := &Server{shortsFeedNow: func() time.Time { return now }}
	const token = "shared-feed-token"
	srv.rememberShortsFeed(token, &catalog.ShortsFeedSnapshot{Mode: "recommend"}, now)

	alice := srv.shortsRecommendSession(token, 1, true)
	alice.recordServed("alice-video")
	alice.recordBatch(0, shortsRecommendBatch{videoIDs: []string{"alice-video"}, nextCursor: 1})

	if got := srv.shortsRecommendSession(token, 1, false); got != alice {
		t.Fatal("owner lookup must return the existing session")
	}
	// Another account presenting the same token must not see Alice's session.
	if got := srv.shortsRecommendSession(token, 2, false); got != nil {
		t.Fatal("lookup by another account must not return the owner's session")
	}

	bob := srv.shortsRecommendSession(token, 2, true)
	if bob == alice || bob.userID != 2 {
		t.Fatalf("create for another account = %+v, want a fresh session for user 2", bob)
	}
	if len(bob.servedSet) != 0 || len(bob.batches) != 0 {
		t.Fatalf("fresh session carries served=%v batches=%v from the previous account", bob.servedSet, bob.batches)
	}
	// Creating Bob's session must leave Alice's session intact and isolated.
	if got := srv.shortsRecommendSession(token, 1, false); got != alice {
		t.Fatal("creating another account's session must not evict Alice's session")
	}
}

func TestShortsColdStartTransitionToPersonalizedDoesNotRepeatFirstBatch(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "fresh-viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Seed 10 videos sharing the same tag/author so liking one from batch 1
	// immediately triggers strong tag/author/hot recall on batch 2.
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("clip-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d1", FileID: id, ParentID: fmt.Sprintf("dir-%02d", i),
			Title: id, Author: "SharedAuthor", Tags: []string{"anime", "4k", "series-x"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	srv := &Server{
		Catalog:       cat,
		shortsFeedNow: func() time.Time { return now },
	}
	router := chi.NewRouter()
	router.Get("/api/shorts/next", srv.handleShortsNext)
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)

	// 1) Cold-start batch 1 (no profile, no after).
	req1 := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&count=5", nil)
	req1 = req1.WithContext(auth.WithUserID(req1.Context(), userID))
	rr1 := httptest.NewRecorder()
	router.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("batch 1 status = %d body=%s", rr1.Code, rr1.Body.String())
	}
	var batch1 shortsFeedResponse
	if err := json.NewDecoder(rr1.Body).Decode(&batch1); err != nil {
		t.Fatalf("decode batch 1: %v", err)
	}
	if len(batch1.Items) != 5 {
		t.Fatalf("batch 1 len = %d, want 5", len(batch1.Items))
	}
	if srv.hasPersonalizedShortsSession(batch1.FeedToken, userID) {
		t.Fatal("cold-start batch must not prematurely mark session personalized")
	}

	batch1IDs := make(map[string]struct{}, len(batch1.Items))
	for _, item := range batch1.Items {
		batch1IDs[item.ID] = struct{}{}
	}

	// 2) User likes the first clip while still watching it (no watch event yet).
	likedID := batch1.Items[0].ID
	likeReq := httptest.NewRequest(http.MethodPut, "/api/video/"+likedID+"/reaction", bytes.NewBufferString(`{"reaction":"like"}`))
	likeReq = likeReq.WithContext(auth.WithUserID(likeReq.Context(), userID))
	likeRR := httptest.NewRecorder()
	router.ServeHTTP(likeRR, likeReq)
	if likeRR.Code != http.StatusOK {
		t.Fatalf("like status = %d body=%s", likeRR.Code, likeRR.Body.String())
	}

	// 3) Batch 2 transitions into personalized mode; none of batch 1 may repeat.
	req2 := httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/shorts/next?mode=recommend&count=5&feedToken=%s&cursor=%d", batch1.FeedToken, batch1.NextCursor),
		nil,
	)
	req2 = req2.WithContext(auth.WithUserID(req2.Context(), userID))
	rr2 := httptest.NewRecorder()
	router.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("batch 2 status = %d body=%s", rr2.Code, rr2.Body.String())
	}
	var batch2 shortsFeedResponse
	if err := json.NewDecoder(rr2.Body).Decode(&batch2); err != nil {
		t.Fatalf("decode batch 2: %v", err)
	}
	if len(batch2.Items) != 5 {
		t.Fatalf("batch 2 len = %d, want 5", len(batch2.Items))
	}
	for _, item := range batch2.Items {
		if _, dup := batch1IDs[item.ID]; dup {
			t.Fatalf("batch 2 repeated cold-start clip %q (batch1=%v batch2=%v)", item.ID, batch1.Items, batch2.Items)
		}
	}
	if !srv.hasPersonalizedShortsSession(batch1.FeedToken, userID) {
		t.Fatal("expected session to be marked personalized after batch 2")
	}
}

func TestShortsMultiTagSeriesDirectoryRemainsSemanticForContinuation(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	userID, err := cat.CreateUser(ctx, "series-viewer", "hash", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Every episode shares 3 identical tags; previously maxCount/sum(tagCounts)
	// was 1/3 < 0.40 and misclassified this series folder as non-semantic.
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("s-ep-%d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d1", FileID: id, ParentID: "cohesive-series",
			FileName: fmt.Sprintf("Show_%d.mp4", i), Title: fmt.Sprintf("Show %d", i),
			Author: "StudioZ", Tags: []string{"anime", "4k", "show-z"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("other-%d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d2", FileID: id, ParentID: fmt.Sprintf("other-dir-%d", i),
			FileName: id + ".mp4", Title: id, Author: "Other", Tags: []string{"misc"},
			PublishedAt: now.AddDate(-1, 0, -i), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	srv := &Server{
		Catalog:       cat,
		shortsFeedNow: func() time.Time { return now },
	}
	req := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&count=5&after=s-ep-1", nil)
	req = req.WithContext(auth.WithUserID(req.Context(), userID))
	rr := httptest.NewRecorder()
	srv.handleShortsNext(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	var batch shortsFeedResponse
	if err := json.NewDecoder(rr.Body).Decode(&batch); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(batch.Items) < 2 || batch.Items[0].ID != "s-ep-2" || batch.Items[1].ID != "s-ep-3" {
		t.Fatalf("expected series continuation [s-ep-2, s-ep-3], got %#v", batch.Items)
	}
}
