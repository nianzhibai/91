package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestShortsRandomAndRecommendShareSeenCycleAndAutoReset(t *testing.T) {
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
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	// Seed 12 videos (all eligible initially) + 1 disliked video.
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("vid-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d1", FileID: id, ParentID: fmt.Sprintf("dir-%02d", i),
			Title: id, Author: fmt.Sprintf("Author-%02d", i%3), Tags: []string{"anime"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "disliked-vid", DriveID: "d1", FileID: "disliked-vid", ParentID: "dir-dis",
		Title: "Disliked", Author: "Author-00", Tags: []string{"anime"}, Likes: 50,
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed disliked: %v", err)
	}

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := chi.NewRouter()
	router.Get("/api/shorts/next", srv.handleShortsNext)
	router.Post("/api/shorts/events", srv.handleShortsEvents)
	router.Get("/api/shorts/seen/stats", srv.handleShortsSeenStats)
	router.Post("/api/shorts/seen/reset", srv.handleShortsSeenReset)
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)

	doJSON := func(method, path, body string, uid int64) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Buffer
		if body != "" {
			reader = bytes.NewBufferString(body)
		} else {
			reader = bytes.NewBuffer(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		if uid > 0 {
			req = req.WithContext(auth.WithUserID(req.Context(), uid))
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	// Dislike disliked-vid so eligible pool is 12 videos.
	if rr := doJSON(http.MethodPut, "/api/video/disliked-vid/reaction", `{"reaction":"dislike"}`, userID); rr.Code != http.StatusOK {
		t.Fatalf("dislike status = %d body=%s", rr.Code, rr.Body.String())
	}

	// 1) Pull 4 videos in recommend mode and report them watched (events).
	rr1 := doJSON(http.MethodGet, "/api/shorts/next?mode=recommend&count=4", "", userID)
	if rr1.Code != http.StatusOK {
		t.Fatalf("recommend batch 1 status = %d body=%s", rr1.Code, rr1.Body.String())
	}
	var rec1 shortsFeedResponse
	if err := json.NewDecoder(rr1.Body).Decode(&rec1); err != nil {
		t.Fatalf("decode rec1: %v", err)
	}
	if len(rec1.Items) != 4 || rec1.Total != 12 || rec1.CycleReset {
		t.Fatalf("unexpected rec1 = %+v", rec1)
	}
	seenInRound1 := make(map[string]struct{}, 12)
	recEvents := make([]shortsEventInput, 0, len(rec1.Items))
	for _, item := range rec1.Items {
		if item.ID == "disliked-vid" {
			t.Fatal("disliked-vid leaked into recommend")
		}
		seenInRound1[item.ID] = struct{}{}
		recEvents = append(recEvents, shortsEventInput{
			VideoID: item.ID, Kind: catalog.UserVideoEventComplete, WatchMS: 10000, DurationMS: 10000,
		})
	}
	evPayload, _ := json.Marshal(shortsEventsRequest{Events: recEvents})
	if rr := doJSON(http.MethodPost, "/api/shorts/events", string(evPayload), userID); rr.Code != http.StatusOK {
		t.Fatalf("post events status = %d body=%s", rr.Code, rr.Body.String())
	}

	// 2) Switch to random mode -> must only serve the remaining 8 unseen videos.
	rrRand1 := doJSON(http.MethodGet, "/api/shorts/next?mode=random&count=4", "", userID)
	if rrRand1.Code != http.StatusOK {
		t.Fatalf("random batch 1 status = %d body=%s", rrRand1.Code, rrRand1.Body.String())
	}
	var rand1 shortsFeedResponse
	if err := json.NewDecoder(rrRand1.Body).Decode(&rand1); err != nil {
		t.Fatalf("decode rand1: %v", err)
	}
	if len(rand1.Items) != 4 || rand1.Total != 8 || rand1.CycleReset {
		t.Fatalf("unexpected rand1: len=%d total=%d cycleReset=%v", len(rand1.Items), rand1.Total, rand1.CycleReset)
	}
	randEvents := make([]shortsEventInput, 0, len(rand1.Items))
	for _, item := range rand1.Items {
		if item.ID == "disliked-vid" {
			t.Fatal("disliked-vid leaked into random")
		}
		if _, dup := seenInRound1[item.ID]; dup {
			t.Fatalf("random repeated recommend-seen video %q", item.ID)
		}
		seenInRound1[item.ID] = struct{}{}
		randEvents = append(randEvents, shortsEventInput{
			VideoID: item.ID, Kind: catalog.UserVideoEventPartial, WatchMS: 4000,
		})
	}
	// Mark rand1 seen (advance clock slightly so last-seen tail ordering is deterministic).
	now = now.Add(time.Minute)
	evPayload, _ = json.Marshal(shortsEventsRequest{Events: randEvents})
	if rr := doJSON(http.MethodPost, "/api/shorts/events", string(evPayload), userID); rr.Code != http.StatusOK {
		t.Fatalf("post rand events status = %d", rr.Code)
	}

	// 3) Insert a brand-new video mid-cycle, then finish the remaining 4 items
	// on the existing random token.
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "new-arrival", DriveID: "d1", FileID: "new-arrival", ParentID: "dir-new",
		Title: "New Arrival", Author: "Author-New", Tags: []string{"anime"},
		PublishedAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("insert new-arrival: %v", err)
	}
	rrRand2 := doJSON(
		http.MethodGet,
		fmt.Sprintf("/api/shorts/next?mode=random&count=10&feedToken=%s&cursor=%d", rand1.FeedToken, rand1.NextCursor),
		"",
		userID,
	)
	if rrRand2.Code != http.StatusOK {
		t.Fatalf("random batch 2 status = %d body=%s", rrRand2.Code, rrRand2.Body.String())
	}
	var rand2 shortsFeedResponse
	if err := json.NewDecoder(rrRand2.Body).Decode(&rand2); err != nil {
		t.Fatalf("decode rand2: %v", err)
	}
	if len(rand2.Items) != 4 || !rand2.RoundComplete {
		t.Fatalf("unexpected rand2: len=%d roundComplete=%v", len(rand2.Items), rand2.RoundComplete)
	}
	now = now.Add(time.Minute)
	tailSeenIDs := make([]string, 0, len(rand2.Items))
	tailEvents := make([]shortsEventInput, 0, len(rand2.Items))
	for _, item := range rand2.Items {
		if _, dup := seenInRound1[item.ID]; dup {
			t.Fatalf("rand2 repeated video %q", item.ID)
		}
		seenInRound1[item.ID] = struct{}{}
		tailSeenIDs = append(tailSeenIDs, item.ID)
		tailEvents = append(tailEvents, shortsEventInput{
			VideoID: item.ID, Kind: catalog.UserVideoEventSkip, WatchMS: 500,
		})
	}
	evPayload, _ = json.Marshal(shortsEventsRequest{Events: tailEvents})
	if rr := doJSON(http.MethodPost, "/api/shorts/events", string(evPayload), userID); rr.Code != http.StatusOK {
		t.Fatalf("post tail events status = %d", rr.Code)
	}

	// 4) Starting a new random snapshot must surface new-arrival WITHOUT resetting
	// the cycle (1 unseen video remains).
	rrNew := doJSON(http.MethodGet, "/api/shorts/next?mode=random&count=5", "", userID)
	if rrNew.Code != http.StatusOK {
		t.Fatalf("new-arrival round status = %d body=%s", rrNew.Code, rrNew.Body.String())
	}
	var newBatch shortsFeedResponse
	if err := json.NewDecoder(rrNew.Body).Decode(&newBatch); err != nil {
		t.Fatalf("decode newBatch: %v", err)
	}
	if newBatch.CycleReset || len(newBatch.Items) != 1 || newBatch.Items[0].ID != "new-arrival" || !newBatch.RoundComplete {
		t.Fatalf("expected only new-arrival without cycleReset, got %+v", newBatch)
	}

	// Watch new-arrival -> now ALL 13 eligible videos are seen!
	now = now.Add(time.Minute)
	evPayload, _ = json.Marshal(shortsEventsRequest{Events: []shortsEventInput{
		{VideoID: "new-arrival", Source: "detail", Kind: catalog.UserVideoEventComplete, WatchMS: 12000},
	}})
	if rr := doJSON(http.MethodPost, "/api/shorts/events", string(evPayload), userID); rr.Code != http.StatusOK {
		t.Fatalf("post new-arrival event status = %d", rr.Code)
	}

	// Check that old rec1 token now drains cleanly (items=[] & roundComplete=true).
	rrDrained := doJSON(
		http.MethodGet,
		fmt.Sprintf("/api/shorts/next?mode=recommend&count=5&feedToken=%s&cursor=%d", rec1.FeedToken, rec1.NextCursor),
		"",
		userID,
	)
	if rrDrained.Code != http.StatusOK {
		t.Fatalf("drained recommend status = %d body=%s", rrDrained.Code, rrDrained.Body.String())
	}
	var drained shortsFeedResponse
	if err := json.NewDecoder(rrDrained.Body).Decode(&drained); err != nil {
		t.Fatalf("decode drained: %v", err)
	}
	if len(drained.Items) != 0 || !drained.RoundComplete {
		t.Fatalf("expected snapshot-drained (items=0, roundComplete=true), got %+v", drained)
	}

	// 5) Opening a fresh feedToken now triggers automatic full-library cycle reset!
	// With 13 eligible videos, tailLimit = min(30, 13/3) = 4, so the most recently
	// seen video (new-arrival) and the 3 tail videos must be postponed past the
	// first batch of 5.
	rrReset := doJSON(http.MethodGet, "/api/shorts/next?mode=recommend&count=5", "", userID)
	if rrReset.Code != http.StatusOK {
		t.Fatalf("cycle reset status = %d body=%s", rrReset.Code, rrReset.Body.String())
	}
	var round2 shortsFeedResponse
	if err := json.NewDecoder(rrReset.Body).Decode(&round2); err != nil {
		t.Fatalf("decode round2: %v", err)
	}
	if !round2.CycleReset || round2.Total != 13 || len(round2.Items) != 5 {
		t.Fatalf("expected cycleReset=true total=13 len=5, got %+v", round2)
	}
	for _, item := range round2.Items {
		if item.ID == "disliked-vid" {
			t.Fatal("disliked video must stay suppressed after cycle reset")
		}
		if item.ID == "new-arrival" {
			t.Fatalf("most recently seen boundary video %q repeated in first batch of new cycle: %+v", item.ID, round2.Items)
		}
	}
	// Verify positive watch profile survived the cycle reset.
	profileAfterReset, err := srv.loadUserProfile(ctx, userID)
	if err != nil {
		t.Fatalf("loadUserProfile after reset: %v", err)
	}
	if !profileAfterReset.HasPositiveSignals() || len(profileAfterReset.DislikedIDs) != 1 {
		t.Fatalf("profile lost signals on cycle reset: %+v", profileAfterReset)
	}
	_ = tailSeenIDs
}

func TestShortsLikedModeOrdersRecentLikesSkipsUnlikesAndEnforcesOwnership(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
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
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Alice likes v1 -> v2 -> v3; Bob likes v4.
	for _, id := range []string{"v1", "v2", "v3"} {
		if _, err := cat.SetUserReaction(ctx, aliceID, id, catalog.VideoReactionLike); err != nil {
			t.Fatalf("alice like %s: %v", id, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := cat.SetUserReaction(ctx, bobID, "v4", catalog.VideoReactionLike); err != nil {
		t.Fatalf("bob like v4: %v", err)
	}

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	reqShorts := func(server *Server, path string, uid int64) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(auth.WithUserID(req.Context(), uid))
		rr := httptest.NewRecorder()
		server.handleShortsNext(rr, req)
		return rr
	}

	// Alice fetches first item of liked feed: must be v3 (most recently liked).
	rr1 := reqShorts(srv, "/api/shorts/next?mode=liked&count=1", aliceID)
	if rr1.Code != http.StatusOK {
		t.Fatalf("alice liked batch 1 status = %d body=%s", rr1.Code, rr1.Body.String())
	}
	var batch1 shortsFeedResponse
	if err := json.NewDecoder(rr1.Body).Decode(&batch1); err != nil {
		t.Fatalf("decode batch1: %v", err)
	}
	if batch1.Total != 3 || len(batch1.Items) != 1 || batch1.Items[0].ID != "v3" || batch1.Items[0].Reaction != catalog.VideoReactionLike {
		t.Fatalf("unexpected liked batch1: %+v", batch1)
	}

	// Bob presenting Alice's liked feedToken must receive 410 Gone (both in-memory and after restart).
	for _, source := range []string{"memory", "persisted"} {
		target := srv
		if source == "persisted" {
			target = &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
		}
		rrCross := reqShorts(target, "/api/shorts/next?mode=liked&feedToken="+batch1.FeedToken+"&cursor=1", bobID)
		if rrCross.Code != http.StatusGone {
			t.Fatalf("cross-account liked token (%s) status = %d, want 410", source, rrCross.Code)
		}
	}

	// Alice unlikes v2 mid-round, server restarts -> resuming returns only v1.
	if _, err := cat.SetUserReaction(ctx, aliceID, "v2", catalog.VideoReactionNone); err != nil {
		t.Fatalf("alice unlike v2: %v", err)
	}
	restarted := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	rr2 := reqShorts(restarted, fmt.Sprintf("/api/shorts/next?mode=liked&count=5&feedToken=%s&cursor=%d", batch1.FeedToken, batch1.NextCursor), aliceID)
	if rr2.Code != http.StatusOK {
		t.Fatalf("alice liked batch 2 status = %d body=%s", rr2.Code, rr2.Body.String())
	}
	var batch2 shortsFeedResponse
	if err := json.NewDecoder(rr2.Body).Decode(&batch2); err != nil {
		t.Fatalf("decode batch2: %v", err)
	}
	if !batch2.RoundComplete || len(batch2.Items) != 1 || batch2.Items[0].ID != "v1" {
		t.Fatalf("expected only [v1] with roundComplete=true after unlike v2, got %+v", batch2)
	}

	// User with zero likes gets an empty feed cleanly.
	carolID, err := cat.CreateUser(ctx, "carol", "hash", "user")
	if err != nil {
		t.Fatalf("create carol: %v", err)
	}
	rrEmpty := reqShorts(restarted, "/api/shorts/next?mode=liked&count=5", carolID)
	if rrEmpty.Code != http.StatusOK {
		t.Fatalf("empty liked status = %d body=%s", rrEmpty.Code, rrEmpty.Body.String())
	}
	var emptyResp shortsFeedResponse
	if err := json.NewDecoder(rrEmpty.Body).Decode(&emptyResp); err != nil {
		t.Fatalf("decode emptyResp: %v", err)
	}
	if emptyResp.Total != 0 || len(emptyResp.Items) != 0 || !emptyResp.RoundComplete || emptyResp.FeedToken != "" {
		t.Fatalf("unexpected empty liked response: %+v", emptyResp)
	}
}

func TestShortsSeenStatsResetAndDetailEvents(t *testing.T) {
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
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d", FileID: id, Title: id,
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := chi.NewRouter()
	router.Get("/api/shorts/next", srv.handleShortsNext)
	router.Post("/api/shorts/events", srv.handleShortsEvents)
	router.Get("/api/shorts/seen/stats", srv.handleShortsSeenStats)
	router.Post("/api/shorts/seen/reset", srv.handleShortsSeenReset)
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)

	// Unauthenticated seen stats & reset return 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/shorts/seen/stats"},
		{http.MethodPost, "/api/shorts/seen/reset"},
	} {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated status = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	// Reject invalid event source with 400.
	badEvReq := httptest.NewRequest(http.MethodPost, "/api/shorts/events", bytes.NewBufferString(`{"events":[{"videoId":"v1","source":"bad","kind":"complete","watchMs":1000}]}`))
	badEvReq = badEvReq.WithContext(auth.WithUserID(badEvReq.Context(), userID))
	badEvRR := httptest.NewRecorder()
	router.ServeHTTP(badEvRR, badEvReq)
	if badEvRR.Code != http.StatusBadRequest {
		t.Fatalf("invalid source status = %d, want 400", badEvRR.Code)
	}

	// Detail watch event on v1 + like on v2 -> both mark seen (2/4).
	evReq := httptest.NewRequest(http.MethodPost, "/api/shorts/events", bytes.NewBufferString(`{"events":[{"videoId":"v1","source":"detail","kind":"complete","watchMs":15000}]}`))
	evReq = evReq.WithContext(auth.WithUserID(evReq.Context(), userID))
	evRR := httptest.NewRecorder()
	router.ServeHTTP(evRR, evReq)
	if evRR.Code != http.StatusOK {
		t.Fatalf("detail event status = %d body=%s", evRR.Code, evRR.Body.String())
	}
	likeReq := httptest.NewRequest(http.MethodPut, "/api/video/v2/reaction", bytes.NewBufferString(`{"reaction":"like"}`))
	likeReq = likeReq.WithContext(auth.WithUserID(likeReq.Context(), userID))
	likeRR := httptest.NewRecorder()
	router.ServeHTTP(likeRR, likeReq)
	if likeRR.Code != http.StatusOK {
		t.Fatalf("like v2 status = %d", likeRR.Code)
	}

	// Check stats: seen=2, eligible=4, remaining=2.
	statsReq := httptest.NewRequest(http.MethodGet, "/api/shorts/seen/stats", nil)
	statsReq = statsReq.WithContext(auth.WithUserID(statsReq.Context(), userID))
	statsRR := httptest.NewRecorder()
	router.ServeHTTP(statsRR, statsReq)
	if statsRR.Code != http.StatusOK {
		t.Fatalf("stats status = %d body=%s", statsRR.Code, statsRR.Body.String())
	}
	var stats catalog.ShortsSeenStats
	if err := json.NewDecoder(statsRR.Body).Decode(&stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.Seen != 2 || stats.Eligible != 4 || stats.Remaining != 2 {
		t.Fatalf("stats = %+v, want {Seen:2 Eligible:4 Remaining:2}", stats)
	}

	// Open active random and liked tokens before reset.
	openToken := func(mode string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode="+mode+"&count=1", nil)
		req = req.WithContext(auth.WithUserID(req.Context(), userID))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("open %s status = %d body=%s", mode, rr.Code, rr.Body.String())
		}
		var resp shortsFeedResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode %s: %v", mode, err)
		}
		return resp.FeedToken
	}
	randomToken := openToken("random")
	likedToken := openToken("liked")

	// Reset seen -> clears 2 rows, invalidates random token (410), keeps liked token alive (200).
	resetReq := httptest.NewRequest(http.MethodPost, "/api/shorts/seen/reset", nil)
	resetReq = resetReq.WithContext(auth.WithUserID(resetReq.Context(), userID))
	resetRR := httptest.NewRecorder()
	router.ServeHTTP(resetRR, resetReq)
	if resetRR.Code != http.StatusOK {
		t.Fatalf("reset status = %d body=%s", resetRR.Code, resetRR.Body.String())
	}
	var resetResp shortsSeenResetResponse
	if err := json.NewDecoder(resetRR.Body).Decode(&resetResp); err != nil {
		t.Fatalf("decode resetResp: %v", err)
	}
	if resetResp.Cleared != 2 {
		t.Fatalf("cleared = %d, want 2", resetResp.Cleared)
	}

	// Random token must now return 410 (both in-memory and after simulated restart).
	for _, srvInst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return now }}} {
		staleReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=random&feedToken="+randomToken+"&cursor=1", nil)
		staleReq = staleReq.WithContext(auth.WithUserID(staleReq.Context(), userID))
		staleRR := httptest.NewRecorder()
		srvInst.handleShortsNext(staleRR, staleReq)
		if staleRR.Code != http.StatusGone {
			t.Fatalf("random token after reset status = %d, want 410", staleRR.Code)
		}
	}

	// Liked token remains valid after seen reset.
	likedResumeReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=liked&feedToken="+likedToken+"&cursor=0&count=1", nil)
	likedResumeReq = likedResumeReq.WithContext(auth.WithUserID(likedResumeReq.Context(), userID))
	likedResumeRR := httptest.NewRecorder()
	router.ServeHTTP(likedResumeRR, likedResumeReq)
	if likedResumeRR.Code != http.StatusOK {
		t.Fatalf("liked token after seen reset status = %d, want 200", likedResumeRR.Code)
	}

	// Stats now show 0 seen, 4 remaining; fresh random feed returns all 4 videos.
	freshReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=random&count=10", nil)
	freshReq = freshReq.WithContext(auth.WithUserID(freshReq.Context(), userID))
	freshRR := httptest.NewRecorder()
	router.ServeHTTP(freshRR, freshReq)
	var freshResp shortsFeedResponse
	if err := json.NewDecoder(freshRR.Body).Decode(&freshResp); err != nil {
		t.Fatalf("decode freshResp: %v", err)
	}
	gotIDs := make([]string, len(freshResp.Items))
	for i, item := range freshResp.Items {
		gotIDs[i] = item.ID
	}
	slices.Sort(gotIDs)
	if !slices.Equal(gotIDs, []string{"v1", "v2", "v3", "v4"}) {
		t.Fatalf("fresh random after reset = %v, want [v1 v2 v3 v4]", gotIDs)
	}
}

func TestShortsAutoCycleResetInvalidatesSiblingSessionsAndAvoidsAfterAnchorMiniRound(t *testing.T) {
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
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("clip-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d", FileID: id, Title: id, Tags: []string{"anime"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if _, err := cat.SetUserReaction(ctx, userID, "clip-00", catalog.VideoReactionLike); err != nil {
		t.Fatalf("like clip-00: %v", err)
	}

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := chi.NewRouter()
	router.Get("/api/shorts/next", srv.handleShortsNext)
	router.Post("/api/shorts/events", srv.handleShortsEvents)

	openMode := func(path string) shortsFeedResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(auth.WithUserID(req.Context(), userID))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", path, rr.Code, rr.Body.String())
		}
		var resp shortsFeedResponse
		if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return resp
	}

	// Open active sibling random and liked sessions before the cycle completes.
	siblingRandom := openMode("/api/shorts/next?mode=random&count=1")
	siblingLiked := openMode("/api/shorts/next?mode=liked&count=1")

	// Mark clip-00..clip-04 seen, leaving ONLY clip-05 unseen (simulating the
	// user currently watching clip-05 as the last item in their queue before its
	// watch event finalizes).
	events := make([]catalog.UserVideoEventInput, 0, 4)
	for i := 1; i <= 4; i++ {
		events = append(events, catalog.UserVideoEventInput{
			VideoID: fmt.Sprintf("clip-%02d", i), Source: catalog.UserVideoEventSourceShorts,
			Kind: catalog.UserVideoEventComplete, WatchMS: 9000, CreatedAt: now.Add(time.Duration(i) * time.Second),
		})
	}
	if _, err := cat.RecordUserVideoEvents(ctx, userID, events, now); err != nil {
		t.Fatalf("RecordUserVideoEvents: %v", err)
	}

	// Requesting a new recommend round with after=clip-05 must NOT build a
	// 1-item [clip-05] mini-round that empties itself; it must trigger an
	// automatic full-library cycle reset and postpone clip-05 past the first batch.
	resetResp := openMode("/api/shorts/next?mode=recommend&count=3&after=clip-05")
	if !resetResp.CycleReset || resetResp.Total != 6 || len(resetResp.Items) != 3 {
		t.Fatalf("expected clean auto-reset with 3 items, got %+v", resetResp)
	}
	for _, item := range resetResp.Items {
		if item.ID == "clip-05" {
			t.Fatalf("after anchor clip-05 repeated in first batch of auto-reset round: %+v", resetResp.Items)
		}
	}

	// Sibling random token must be invalidated (410 Gone) both in-memory and
	// after restart, while sibling liked token remains valid (200 OK).
	for _, inst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return now }}} {
		req := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=random&feedToken="+siblingRandom.FeedToken+"&cursor=1", nil)
		req = req.WithContext(auth.WithUserID(req.Context(), userID))
		rr := httptest.NewRecorder()
		inst.handleShortsNext(rr, req)
		if rr.Code != http.StatusGone {
			t.Fatalf("sibling random token after auto-reset status = %d, want 410", rr.Code)
		}
	}
	likedReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=liked&feedToken="+siblingLiked.FeedToken+"&cursor=0&count=1", nil)
	likedReq = likedReq.WithContext(auth.WithUserID(likedReq.Context(), userID))
	likedRR := httptest.NewRecorder()
	router.ServeHTTP(likedRR, likedReq)
	if likedRR.Code != http.StatusOK {
		t.Fatalf("sibling liked token after auto-reset status = %d, want 200", likedRR.Code)
	}

	// Verify random mode also honors after when only the currently playing video
	// remains unseen (avoiding a 1-item mini-round and postponing it to the tail).
	var randomEvents []catalog.UserVideoEventInput
	for i := 0; i <= 4; i++ {
		randomEvents = append(randomEvents, catalog.UserVideoEventInput{
			VideoID: fmt.Sprintf("clip-%02d", i), Source: catalog.UserVideoEventSourceShorts,
			Kind: catalog.UserVideoEventComplete, WatchMS: 9000, CreatedAt: now.Add(time.Duration(i+10) * time.Second),
		})
	}
	if _, err := cat.RecordUserVideoEvents(ctx, userID, randomEvents, now); err != nil {
		t.Fatalf("RecordUserVideoEvents for random rollover: %v", err)
	}
	randomReset := openMode("/api/shorts/next?mode=random&count=3&after=clip-05")
	if !randomReset.CycleReset || randomReset.Total != 6 || len(randomReset.Items) != 3 {
		t.Fatalf("expected random auto-reset with after anchor, got %+v", randomReset)
	}
	for _, item := range randomReset.Items {
		if item.ID == "clip-05" {
			t.Fatalf("random after anchor clip-05 repeated in first batch of auto-reset round: %+v", randomReset.Items)
		}
	}

	// Legacy unowned (owner_user_id=0) snapshots for seen-filtered modes must
	// expire with 410 Gone for authenticated callers so they rebuild owned.
	legacySnap, err := cat.CreateShortsRecommendSnapshot(ctx)
	if err != nil {
		t.Fatalf("CreateShortsRecommendSnapshot: %v", err)
	}
	if err := cat.SaveShortsFeedSnapshot(ctx, "legacy-unowned-tok", legacySnap, now); err != nil {
		t.Fatalf("SaveShortsFeedSnapshot legacy: %v", err)
	}
	restarted := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	legacyReq := httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&feedToken=legacy-unowned-tok&cursor=0&count=2", nil)
	legacyReq = legacyReq.WithContext(auth.WithUserID(legacyReq.Context(), userID))
	legacyRR := httptest.NewRecorder()
	restarted.handleShortsNext(legacyRR, legacyReq)
	if legacyRR.Code != http.StatusGone {
		t.Fatalf("legacy unowned recommend token for authenticated user status = %d, want 410", legacyRR.Code)
	}
}
