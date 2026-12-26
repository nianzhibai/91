package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func newShortsRouter(srv *Server) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/shorts/next", srv.handleShortsNext)
	r.Post("/api/shorts/events", srv.handleShortsEvents)
	r.Get("/api/shorts/seen/stats", srv.handleShortsSeenStats)
	r.Post("/api/shorts/seen/reset", srv.handleShortsSeenReset)
	r.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	return r
}

func doUserReq(r http.Handler, method, path, body string, uid int64) *httptest.ResponseRecorder {
	req := withUser(httptest.NewRequest(method, path, strings.NewReader(body)), uid)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestShortsEventsAndPersonalizedHybridRecommendation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "viewer", "user")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Cohesive multi-tag series folder + cross-dir anime + disliked anime + explore pool.
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("ep-%d", i)
		seedVideo(t, cat, &catalog.Video{
			ID: id, DriveID: "d1", ParentID: "series-dir", FileName: fmt.Sprintf("Anime_%d.mp4", i),
			Title: fmt.Sprintf("Anime %d", i), Author: "StudioA", Tags: []string{"anime", "4k", "series-a"},
			PublishedAt: now.Add(-time.Duration(i) * time.Minute),
		})
	}
	seedVideo(t, cat, &catalog.Video{ID: "disliked-anime", DriveID: "d1", ParentID: "other-1", FileName: "Other.mp4", Author: "StudioA", Tags: []string{"anime"}, Likes: 99, PublishedAt: now})
	seedVideo(t, cat, &catalog.Video{ID: "cross-anime", DriveID: "d1", ParentID: "other-2", FileName: "Cross.mp4", Author: "StudioB", Tags: []string{"anime"}, PublishedAt: now.AddDate(-1, 0, 0)})
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("explore-%02d", i)
		seedVideo(t, cat, &catalog.Video{ID: id, DriveID: "d2", ParentID: fmt.Sprintf("ex-%02d", i), FileName: id + ".mp4", Author: fmt.Sprintf("C-%02d", i), Tags: []string{"variety"}, PublishedAt: now.AddDate(-2, 0, -i)})
	}

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := newShortsRouter(srv)

	if _, err := srv.loadUserProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	evRR := doUserReq(router, http.MethodPost, "/api/shorts/events", `{"events":[{"videoId":"ep-1","kind":"complete","watchMs":15000,"durationMs":15000,"loopCount":1},{"videoId":"deleted-video","kind":"skip","watchMs":400}]}`, uid)
	if evRR.Code != http.StatusOK || mustDecode[shortsEventsResponse](t, evRR).Accepted != 1 {
		t.Fatalf("events = %d %s", evRR.Code, evRR.Body.String())
	}
	if seen, err := cat.UserSeenVideoIDs(ctx, uid, []string{"ep-1", "deleted-video"}); err != nil {
		t.Fatalf("seen after events err=%v", err)
	} else if _, ok := seen["ep-1"]; !ok {
		t.Fatalf("expected ep-1 in seen: %v", seen)
	} else if _, ok := seen["deleted-video"]; ok {
		t.Fatalf("did not expect deleted-video in seen: %v", seen)
	}
	if rr := doUserReq(router, http.MethodPut, "/api/video/disliked-anime/reaction", `{"reaction":"dislike"}`, uid); rr.Code != http.StatusOK {
		t.Fatalf("dislike = %d", rr.Code)
	}

	nextRR := doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=5&after=ep-1", "", uid)
	if nextRR.Code != http.StatusOK {
		t.Fatalf("next = %d %s", nextRR.Code, nextRR.Body.String())
	}
	batch := mustDecode[shortsFeedResponse](t, nextRR)
	ids := make([]string, len(batch.Items))
	for i, item := range batch.Items {
		ids[i] = item.ID
	}
	if len(ids) != 5 || slices.Contains(ids, "disliked-anime") || ids[0] != "ep-2" || ids[1] != "ep-3" || !slices.Contains(ids, "cross-anime") {
		t.Fatalf("hybrid recommend ids = %v", ids)
	}

	// Concurrent cursor=0 replay is race-free and returns identical IDs.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=5&feedToken="+batch.FeedToken+"&cursor=0&after=ep-1", "", uid)
			if rr.Code != http.StatusOK {
				errs <- fmt.Errorf("status=%d", rr.Code)
				return
			}
			var r shortsFeedResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &r); err != nil {
				errs <- err
				return
			}
			got := make([]string, len(r.Items))
			for i, it := range r.Items {
				got[i] = it.ID
			}
			if !slices.Equal(got, ids) {
				errs <- fmt.Errorf("replay=%v want=%v", got, ids)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestShortsColdStartTransitionToPersonalizedDoesNotRepeatFirstBatch(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "fresh-viewer", "user")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("clip-%02d", i)
		seedVideo(t, cat, &catalog.Video{ID: id, ParentID: fmt.Sprintf("dir-%02d", i), Author: "SharedAuthor", Tags: []string{"anime", "4k", "series-x"}, PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := newShortsRouter(srv)

	batch1 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=5", "", uid))
	if len(batch1.Items) != 5 || srv.hasPersonalizedShortsSession(batch1.FeedToken, uid) {
		t.Fatalf("cold batch1 = %+v", batch1)
	}
	seen := make(map[string]struct{}, 5)
	for _, item := range batch1.Items {
		seen[item.ID] = struct{}{}
	}
	if rr := doUserReq(router, http.MethodPut, "/api/video/"+batch1.Items[0].ID+"/reaction", `{"reaction":"like"}`, uid); rr.Code != http.StatusOK {
		t.Fatalf("like = %d", rr.Code)
	}

	batch2 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, fmt.Sprintf("/api/shorts/next?mode=recommend&count=5&feedToken=%s&cursor=%d", batch1.FeedToken, batch1.NextCursor), "", uid))
	if len(batch2.Items) != 5 || !srv.hasPersonalizedShortsSession(batch1.FeedToken, uid) {
		t.Fatalf("batch2 len=%d personalized=%v", len(batch2.Items), srv.hasPersonalizedShortsSession(batch1.FeedToken, uid))
	}
	for _, item := range batch2.Items {
		if _, dup := seen[item.ID]; dup {
			t.Fatalf("batch2 repeated cold-start clip %q", item.ID)
		}
	}
}

func TestRecommendProfileCacheCASAndBounds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "viewer", "user")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"anime-1", "anime-2"} {
		seedVideo(t, cat, &catalog.Video{ID: id, Tags: []string{"anime"}, PublishedAt: now})
	}

	// ttlCache enforces capacity bounds, per-key versioning, stale CAS rejection, and compaction epoch bump.
	var c ttlCache[int64, int]
	for i := int64(1); i <= 10; i++ {
		_, _, v, _ := c.get(i, now)
		c.setIfVersion(i, int(i), v, now, time.Duration(i)*time.Minute, 4)
	}
	if _, _, _, ok := c.get(1, now); ok || len(c.entries) != 4 {
		t.Fatalf("bounded cache len=%d", len(c.entries))
	}
	baseVer, _ := c.snapshotVersion(10, now)
	_, _, curVer, _ := c.get(10, now)
	c.setIfVersion(10, 99, curVer, now, 10*time.Minute, 4)
	if c.updateCAS(10, baseVer, now, func(v int) int { return v + 1 }) {
		t.Fatal("stale CAS succeeded")
	}
	if _, _, _, ok := c.get(10, now); ok {
		t.Fatal("failed CAS did not invalidate")
	}

	// Mutations to key B must not abort key A's cold rebuild; compaction bumps epoch.
	_, _, tokA, _ := c.get(100, now)
	c.invalidateKey(200)
	c.setIfVersion(100, 1000, tokA, now, time.Minute, 8)
	if got, _, _, ok := c.get(100, now); !ok || got != 1000 {
		t.Fatalf("unrelated key aborted rebuild: got=%d ok=%v", got, ok)
	}
	var compact ttlCache[int64, int]
	_, _, preCompact, _ := compact.get(999, now)
	for i := int64(1); i <= 25; i++ {
		_, _, tok, _ := compact.get(i, now)
		compact.setIfVersion(i, int(i), tok, now, time.Duration(i)*time.Minute, 2)
	}
	compact.setIfVersion(999, 999, preCompact, now, time.Minute, 2)
	if _, _, _, ok := compact.get(999, now); ok {
		t.Fatal("pre-compaction token slipped past epoch bump")
	}

	// Pre-write mutation snapshot prevents double-counting when a concurrent rebuild reads committed writes.
	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	coldMut := srv.beginUserProfileMutation(uid, now)
	persisted, err := cat.RecordUserVideoEvents(ctx, uid, []catalog.UserVideoEventInput{
		{VideoID: "anime-1", Kind: catalog.UserVideoEventComplete, WatchMS: 10000, DurationMS: 10000, CreatedAt: now},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := srv.loadUserProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	srv.applyUserProfileWatchEvents(ctx, uid, coldMut, persisted, now)
	finalEv, err := srv.loadUserProfile(ctx, uid)
	if err != nil || finalEv.TagWeights["anime"] != rebuilt.TagWeights["anime"] {
		t.Fatalf("watch event double-counted: got=%f want=%f err=%v", finalEv.TagWeights["anime"], rebuilt.TagWeights["anime"], err)
	}

	warmMut := srv.beginUserProfileMutation(uid, now)
	res, err := cat.SetUserReaction(ctx, uid, "anime-2", catalog.VideoReactionLike)
	if err != nil {
		t.Fatal(err)
	}
	srv.InvalidateUserProfile(uid)
	rebuiltLike, _ := srv.loadUserProfile(ctx, uid)
	srv.applyUserProfileReaction(ctx, uid, warmMut, "anime-2", res.Previous, res.Reaction)
	finalLike, _ := srv.loadUserProfile(ctx, uid)
	if finalLike.TagWeights["anime"] != rebuiltLike.TagWeights["anime"] {
		t.Fatalf("reaction double-counted: got=%f want=%f", finalLike.TagWeights["anime"], rebuiltLike.TagWeights["anime"])
	}
}

func TestShortsRandomAndRecommendShareSeenCycleAndAutoReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "viewer", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("vid-%02d", i)
		seedVideo(t, cat, &catalog.Video{ID: id, ParentID: fmt.Sprintf("dir-%02d", i), Author: fmt.Sprintf("A-%02d", i%3), Tags: []string{"anime"}, PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	seedVideo(t, cat, &catalog.Video{ID: "disliked-vid", ParentID: "dir-dis", Tags: []string{"anime"}, Likes: 50, PublishedAt: now})

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := newShortsRouter(srv)

	postEvents := func(items []ShortsItemDTO, kind catalog.UserVideoEventKind) {
		t.Helper()
		evs := make([]shortsEventInput, len(items))
		for i, it := range items {
			evs[i] = shortsEventInput{VideoID: it.ID, Kind: kind, WatchMS: 10000, DurationMS: 10000}
		}
		b, _ := json.Marshal(shortsEventsRequest{Events: evs})
		if rr := doUserReq(router, http.MethodPost, "/api/shorts/events", string(b), uid); rr.Code != http.StatusOK {
			t.Fatalf("events = %d %s", rr.Code, rr.Body.String())
		}
	}

	_ = doUserReq(router, http.MethodPut, "/api/video/disliked-vid/reaction", `{"reaction":"dislike"}`, uid)

	// 1) Watch 4 videos in recommend mode.
	rec1 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=4", "", uid))
	if len(rec1.Items) != 4 || rec1.Total != 12 || rec1.CycleReset {
		t.Fatalf("rec1 = %+v", rec1)
	}
	seen := make(map[string]struct{}, 12)
	for _, it := range rec1.Items {
		if it.ID == "disliked-vid" {
			t.Fatal("disliked leaked into recommend")
		}
		seen[it.ID] = struct{}{}
	}
	postEvents(rec1.Items, catalog.UserVideoEventComplete)

	// 2) Switch to random -> only remaining 8 unseen videos.
	rand1 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=4", "", uid))
	if len(rand1.Items) != 4 || rand1.Total != 8 || rand1.CycleReset {
		t.Fatalf("rand1 = %+v", rand1)
	}
	for _, it := range rand1.Items {
		if _, dup := seen[it.ID]; dup || it.ID == "disliked-vid" {
			t.Fatalf("random repeated or leaked %q", it.ID)
		}
		seen[it.ID] = struct{}{}
	}
	now = now.Add(time.Minute)
	postEvents(rand1.Items, catalog.UserVideoEventPartial)

	// 3) Insert mid-cycle video and finish remaining 4 on existing random token.
	seedVideo(t, cat, &catalog.Video{ID: "new-arrival", ParentID: "dir-new", Tags: []string{"anime"}, PublishedAt: now.Add(time.Hour)})
	rand2 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, fmt.Sprintf("/api/shorts/next?mode=random&count=10&feedToken=%s&cursor=%d", rand1.FeedToken, rand1.NextCursor), "", uid))
	if len(rand2.Items) != 4 || !rand2.RoundComplete {
		t.Fatalf("rand2 = %+v", rand2)
	}
	now = now.Add(time.Minute)
	postEvents(rand2.Items, catalog.UserVideoEventSkip)

	// 4) New random snapshot surfaces new-arrival without resetting cycle.
	newBatch := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=5", "", uid))
	if newBatch.CycleReset || len(newBatch.Items) != 1 || newBatch.Items[0].ID != "new-arrival" || !newBatch.RoundComplete {
		t.Fatalf("newBatch = %+v", newBatch)
	}
	now = now.Add(time.Minute)
	if rr := doUserReq(router, http.MethodPost, "/api/shorts/events", `{"events":[{"videoId":"new-arrival","source":"detail","kind":"complete","watchMs":12000}]}`, uid); rr.Code != http.StatusOK {
		t.Fatalf("new-arrival event = %d", rr.Code)
	}
	drained := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, fmt.Sprintf("/api/shorts/next?mode=recommend&count=5&feedToken=%s&cursor=%d", rec1.FeedToken, rec1.NextCursor), "", uid))
	if len(drained.Items) != 0 || !drained.RoundComplete {
		t.Fatalf("drained = %+v", drained)
	}

	// 5) Fresh token auto-resets cycle, postpones boundary video, preserves profile & dislike.
	round2 := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=5", "", uid))
	if !round2.CycleReset || round2.Total != 13 || len(round2.Items) != 5 {
		t.Fatalf("round2 = %+v", round2)
	}
	for _, it := range round2.Items {
		if it.ID == "disliked-vid" || it.ID == "new-arrival" {
			t.Fatalf("unexpected item %q in first batch of new cycle", it.ID)
		}
	}
	if prof, err := srv.loadUserProfile(ctx, uid); err != nil || !prof.HasPositiveSignals() || len(prof.DislikedIDs) != 1 {
		t.Fatalf("profile after reset = %+v err=%v", prof, err)
	}
}

func TestShortsLikedModeOrdersRecentLikesSkipsUnlikesAndEnforcesOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	alice := seedUser(t, cat, "alice", "user")
	bob := seedUser(t, cat, "bob", "user")
	carol := seedUser(t, cat, "carol", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		seedVideo(t, cat, &catalog.Video{ID: id, PublishedAt: now})
	}
	for _, id := range []string{"v1", "v2", "v3"} {
		_, _ = cat.SetUserReaction(ctx, alice, id, catalog.VideoReactionLike)
		time.Sleep(2 * time.Millisecond)
	}
	_, _ = cat.SetUserReaction(ctx, bob, "v4", catalog.VideoReactionLike)

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	b1 := fetchShorts(t, srv, "/api/shorts/next?mode=liked&count=1", alice)
	if b1.Total != 3 || len(b1.Items) != 1 || b1.Items[0].ID != "v3" || b1.Items[0].Reaction != catalog.VideoReactionLike {
		t.Fatalf("alice b1 = %+v", b1)
	}

	// Cross-account liked token returns 410 (memory & persisted).
	for _, inst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return now }}} {
		if rr := doHandler(inst.handleShortsNext, withUser(httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=liked&feedToken="+b1.FeedToken+"&cursor=1", nil), bob)); rr.Code != http.StatusGone {
			t.Fatalf("cross-account liked = %d, want 410", rr.Code)
		}
	}

	// Unliking v2 mid-round skips v2 after restart; empty user receives empty feed.
	_, _ = cat.SetUserReaction(ctx, alice, "v2", catalog.VideoReactionNone)
	restarted := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	b2 := fetchShorts(t, restarted, fmt.Sprintf("/api/shorts/next?mode=liked&count=5&feedToken=%s&cursor=%d", b1.FeedToken, b1.NextCursor), alice)
	if !b2.RoundComplete || len(b2.Items) != 1 || b2.Items[0].ID != "v1" {
		t.Fatalf("alice b2 = %+v", b2)
	}
	if empty := fetchShorts(t, restarted, "/api/shorts/next?mode=liked&count=5", carol); empty.Total != 0 || !empty.RoundComplete || empty.FeedToken != "" {
		t.Fatalf("carol empty = %+v", empty)
	}
}

func TestShortsSeenStatsResetAndDetailEvents(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "viewer", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		seedVideo(t, cat, &catalog.Video{ID: id, PublishedAt: now})
	}
	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := newShortsRouter(srv)

	if rr := doReq(router, http.MethodGet, "/api/shorts/seen/stats", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth stats = %d", rr.Code)
	}
	if rr := doReq(router, http.MethodPost, "/api/shorts/seen/reset", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth reset = %d", rr.Code)
	}
	if rr := doUserReq(router, http.MethodPost, "/api/shorts/events", `{"events":[{"videoId":"v1","source":"bad","kind":"complete","watchMs":1000}]}`, uid); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad event source = %d", rr.Code)
	}

	_ = doUserReq(router, http.MethodPost, "/api/shorts/events", `{"events":[{"videoId":"v1","source":"detail","kind":"complete","watchMs":15000}]}`, uid)
	_ = doUserReq(router, http.MethodPut, "/api/video/v2/reaction", `{"reaction":"like"}`, uid)
	stats := mustDecode[catalog.ShortsSeenStats](t, doUserReq(router, http.MethodGet, "/api/shorts/seen/stats", "", uid))
	if stats.Seen != 2 || stats.Eligible != 4 || stats.Remaining != 2 {
		t.Fatalf("stats = %+v", stats)
	}

	randTok := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=1", "", uid)).FeedToken
	likedTok := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=liked&count=1", "", uid)).FeedToken

	reset := mustDecode[shortsSeenResetResponse](t, doUserReq(router, http.MethodPost, "/api/shorts/seen/reset", "", uid))
	if reset.Cleared != 2 {
		t.Fatalf("cleared = %d, want 2", reset.Cleared)
	}
	for _, inst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return now }}} {
		if rr := doHandler(inst.handleShortsNext, withUser(httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=random&feedToken="+randTok+"&cursor=1", nil), uid)); rr.Code != http.StatusGone {
			t.Fatalf("random after reset = %d, want 410", rr.Code)
		}
	}
	if rr := doUserReq(router, http.MethodGet, "/api/shorts/next?mode=liked&feedToken="+likedTok+"&cursor=0&count=1", "", uid); rr.Code != http.StatusOK {
		t.Fatalf("liked after reset = %d, want 200", rr.Code)
	}
	fresh := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=10", "", uid))
	if len(fresh.Items) != 4 {
		t.Fatalf("fresh after reset = %d items, want 4", len(fresh.Items))
	}
}

func TestShortsAutoCycleResetInvalidatesSiblingSessionsAndAvoidsAfterAnchorMiniRound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	uid := seedUser(t, cat, "viewer", "user")
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		seedVideo(t, cat, &catalog.Video{ID: fmt.Sprintf("clip-%02d", i), Tags: []string{"anime"}, PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	_, _ = cat.SetUserReaction(ctx, uid, "clip-00", catalog.VideoReactionLike)

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	router := newShortsRouter(srv)

	siblingRand := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=1", "", uid))
	siblingLiked := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=liked&count=1", "", uid))

	var evs []catalog.UserVideoEventInput
	for i := 1; i <= 4; i++ {
		evs = append(evs, catalog.UserVideoEventInput{VideoID: fmt.Sprintf("clip-%02d", i), Source: catalog.UserVideoEventSourceShorts, Kind: catalog.UserVideoEventComplete, WatchMS: 9000, CreatedAt: now.Add(time.Duration(i) * time.Second)})
	}
	if _, err := cat.RecordUserVideoEvents(ctx, uid, evs, now); err != nil {
		t.Fatal(err)
	}

	// Only clip-05 remains unseen; after=clip-05 triggers clean auto-reset for both recommend and random.
	recReset := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=recommend&count=3&after=clip-05", "", uid))
	if !recReset.CycleReset || recReset.Total != 6 || len(recReset.Items) != 3 {
		t.Fatalf("recReset = %+v", recReset)
	}
	for _, it := range recReset.Items {
		if it.ID == "clip-05" {
			t.Fatal("after anchor clip-05 repeated in recommend auto-reset")
		}
	}
	for _, inst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return now }}} {
		if rr := doHandler(inst.handleShortsNext, withUser(httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=random&feedToken="+siblingRand.FeedToken+"&cursor=1", nil), uid)); rr.Code != http.StatusGone {
			t.Fatalf("sibling random = %d, want 410", rr.Code)
		}
	}
	if rr := doUserReq(router, http.MethodGet, "/api/shorts/next?mode=liked&feedToken="+siblingLiked.FeedToken+"&cursor=0&count=1", "", uid); rr.Code != http.StatusOK {
		t.Fatalf("sibling liked = %d, want 200", rr.Code)
	}

	// Random mode rollover also honors after anchor.
	evs = append([]catalog.UserVideoEventInput{{VideoID: "clip-00", Source: catalog.UserVideoEventSourceShorts, Kind: catalog.UserVideoEventComplete, WatchMS: 9000, CreatedAt: now.Add(10 * time.Second)}}, evs...)
	_, _ = cat.RecordUserVideoEvents(ctx, uid, evs, now)
	randReset := mustDecode[shortsFeedResponse](t, doUserReq(router, http.MethodGet, "/api/shorts/next?mode=random&count=3&after=clip-05", "", uid))
	if !randReset.CycleReset || randReset.Total != 6 || len(randReset.Items) != 3 {
		t.Fatalf("randReset = %+v", randReset)
	}
	for _, it := range randReset.Items {
		if it.ID == "clip-05" {
			t.Fatal("after anchor clip-05 repeated in random auto-reset")
		}
	}

	// Legacy unowned snapshot expires with 410 for authenticated caller.
	legacySnap, _ := cat.CreateShortsRecommendSnapshot(ctx)
	_ = cat.SaveShortsFeedSnapshot(ctx, "legacy-unowned-tok", legacySnap, now)
	restarted := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return now }}
	if rr := doHandler(restarted.handleShortsNext, withUser(httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=recommend&feedToken=legacy-unowned-tok&cursor=0&count=2", nil), uid)); rr.Code != http.StatusGone {
		t.Fatalf("legacy unowned = %d, want 410", rr.Code)
	}
}
