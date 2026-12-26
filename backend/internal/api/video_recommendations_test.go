package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/recommend"
)

func TestHandleVideoRecommendationsWiringAndFallback(t *testing.T) {
	t.Parallel()
	t.Run("multi-signal reach and compact cards", func(t *testing.T) {
		cat := openTestCatalog(t)
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		for _, v := range []*catalog.Video{
			{ID: "anchor", ParentID: "dir-s1", AncestorDirNames: []string{"Root", "Shows", "Season1"}, Author: "Alice", Tags: []string{"broad", "niche"}, ThumbnailURL: "https://thumb/a.jpg", PublishedAt: now},
			{ID: "old-rare-match", ParentID: "dir-archive", AncestorDirNames: []string{"Root", "Archive"}, Author: "Alice", Tags: []string{"broad", "niche"}, ThumbnailURL: "https://thumb/old.jpg", Likes: 8, PublishedAt: now.AddDate(-2, 0, 0)},
			{ID: "sibling-season2", ParentID: "dir-s2", AncestorDirNames: []string{"Root", "Shows", "Season2"}, Author: "Alice", Tags: []string{"niche"}, ThumbnailURL: "https://thumb/s2.jpg", PublishedAt: now.Add(-2 * time.Hour)},
			{ID: "same-parent-ep2", ParentID: "dir-s1", AncestorDirNames: []string{"Root", "Shows", "Season1"}, Author: "Alice", Tags: []string{"broad", "niche"}, ThumbnailURL: "https://thumb/ep2.jpg", PublishedAt: now.Add(-time.Minute)},
		} {
			seedVideo(t, cat, v)
		}
		for i := 0; i < 60; i++ {
			id := fmt.Sprintf("broad-new-%02d", i)
			seedVideo(t, cat, &catalog.Video{
				ID: id, ParentID: fmt.Sprintf("dir-b-%02d", i), Author: fmt.Sprintf("A-%02d", i),
				Tags: []string{"broad"}, ThumbnailURL: "https://thumb/" + id + ".jpg",
				PublishedAt: now.Add(-time.Duration(i+2) * time.Minute),
			})
		}

		srv := &Server{Catalog: cat}
		// Detail endpoint does not embed relatedVideos.
		detailRR := doHandler(srv.handleVideoDetail, requestWithVideoID(http.MethodGet, "/api/video/anchor", "anchor", nil))
		if detailRR.Code != http.StatusOK || strings.Contains(detailRR.Body.String(), `"relatedVideos"`) {
			t.Fatalf("detail = %d %s", detailRR.Code, detailRR.Body.String())
		}

		rr := doHandler(srv.handleVideoRecommendations, requestWithVideoID(http.MethodGet, "/api/video/anchor/recommendations", "anchor", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("recommendations = %d %s", rr.Code, rr.Body.String())
		}
		got := mustDecode[[]VideoCardDTO](t, rr)
		if len(got) != 6 {
			t.Fatalf("recommendations len = %d, want 6", len(got))
		}
		ids := make(map[string]bool, len(got))
		for _, item := range got {
			if ids[item.ID] {
				t.Fatalf("duplicate recommendation %q", item.ID)
			}
			ids[item.ID] = true
		}
		if ids["anchor"] || !ids["old-rare-match"] || !ids["sibling-season2"] || ids["same-parent-ep2"] {
			t.Fatalf("unexpected recommendations: %v", ids)
		}
		for _, unused := range []string{`"tags"`, `"description"`, `"fileId"`, `"previewLocal"`} {
			if strings.Contains(rr.Body.String(), unused) {
				t.Fatalf("compact recommendation leaked %s", unused)
			}
		}
	})

	t.Run("small library falls back to same parent", func(t *testing.T) {
		cat := openTestCatalog(t)
		now := time.Now()
		for i := 0; i < 4; i++ {
			id := fmt.Sprintf("ep-%d", i)
			seedVideo(t, cat, &catalog.Video{ID: id, ParentID: "only-dir", Tags: []string{"series"}, ThumbnailURL: "https://thumb/" + id + ".jpg", PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
		}
		rr := doHandler((&Server{Catalog: cat}).handleVideoRecommendations, requestWithVideoID(http.MethodGet, "/api/video/ep-0/recommendations", "ep-0", nil))
		if got := mustDecode[[]VideoCardDTO](t, rr); rr.Code != http.StatusOK || len(got) != 3 {
			t.Fatalf("fallback recommendations = %d len=%d", rr.Code, len(got))
		}
	})
}

func TestRecommendationTagStatsCacheAndRecallFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	seedVideo(t, cat, &catalog.Video{ID: "v1", Tags: []string{"alpha"}, PublishedAt: clock})
	seedVideo(t, cat, &catalog.Video{ID: "v2", Tags: []string{"alpha"}, PublishedAt: clock})

	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return clock }}
	s1, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil || s1.TotalVideos != 2 || s1.DocFreq["alpha"] != 2 {
		t.Fatalf("initial stats = %+v err=%v", s1, err)
	}

	seedVideo(t, cat, &catalog.Video{ID: "v3", Tags: []string{"alpha"}, PublishedAt: clock})
	seedVideo(t, cat, &catalog.Video{ID: "v4", Tags: []string{"beta"}, PublishedAt: clock})
	_ = doHandler(srv.handleTags, httptest.NewRequest(http.MethodGet, "/api/tags", nil))

	// Refreshes on own TTL regardless of /api/tags cache.
	clock = clock.Add(recommendTagStatsTTL + time.Second)
	s2, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil || s2.TotalVideos != 4 || s2.DocFreq["alpha"] != 3 || s2.DocFreq["beta"] != 1 {
		t.Fatalf("TTL stats = %+v err=%v", s2, err)
	}

	// Explicit invalidation clears immediately.
	seedVideo(t, cat, &catalog.Video{ID: "v5", Tags: []string{"gamma"}, PublishedAt: clock})
	srv.InvalidateTagCache()
	s3, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil || s3.TotalVideos != 5 || s3.DocFreq["gamma"] != 1 {
		t.Fatalf("invalidated stats = %+v err=%v", s3, err)
	}

	// Recall tag filtering skips ubiquitous (>40%) tags unless all tags are broad.
	stats := recommend.TagStats{TotalVideos: 1000, DocFreq: map[string]int{"niche": 20, "mid": 200, "broad": 600, "huge": 900}}
	if got := filterBroadRecallTags(sortTagsByRarity([]string{"huge", "broad", "mid", "niche"}, stats), stats); len(got) != 2 || got[0] != "niche" || got[1] != "mid" {
		t.Fatalf("mixed broad filter = %v", got)
	}
	if got := filterBroadRecallTags(sortTagsByRarity([]string{"huge", "broad"}, stats), stats); len(got) != 1 || got[0] != "broad" {
		t.Fatalf("all-broad filter = %v", got)
	}
}

type videoReactionResponse struct {
	Reaction string `json:"reaction"`
	Likes    int    `json:"likes"`
	Dislikes int    `json:"dislikes"`
}

func TestVideoReactionsLifecycleAndAccountScoping(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "v-1"})
	alice := seedUser(t, cat, "alice", "user")
	bob := seedUser(t, cat, "bob", "user")

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	router.Delete("/api/video/{id}/like", srv.handleUnlike)
	router.Get("/api/video/{id}", srv.handleVideoDetail)
	router.Get("/api/shorts/next", srv.handleShortsNext)

	call := func(method, path, body string, uid int64) *httptest.ResponseRecorder {
		t.Helper()
		req := withUser(httptest.NewRequest(method, path, strings.NewReader(body)), uid)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", method, path, rr.Code, rr.Body.String())
		}
		return rr
	}

	// Like (ignoring legacy visitId), verify account-scoped detail & shorts hydration.
	liked := mustDecode[videoReactionResponse](t, call(http.MethodPut, "/api/video/v-1/reaction", `{"visitId":"legacy","reaction":"like"}`, alice))
	if liked.Reaction != "like" || liked.Likes != 1 || liked.Dislikes != 0 {
		t.Fatalf("liked = %+v", liked)
	}
	if d := mustDecode[VideoDetailDTO](t, call(http.MethodGet, "/api/video/v-1", "", alice)); d.Reaction != catalog.VideoReactionLike {
		t.Fatalf("alice detail = %q", d.Reaction)
	}
	if d := mustDecode[VideoDetailDTO](t, call(http.MethodGet, "/api/video/v-1", "", bob)); d.Reaction != "" {
		t.Fatalf("bob detail leaked alice reaction: %q", d.Reaction)
	}
	if sf := mustDecode[shortsFeedResponse](t, call(http.MethodGet, "/api/shorts/next?mode=latest&count=5", "", alice)); len(sf.Items) != 1 || sf.Items[0].Reaction != catalog.VideoReactionLike {
		t.Fatalf("shorts hydrated reaction = %+v", sf.Items)
	}

	// Switch to dislike; legacy DELETE /like must preserve dislike.
	disliked := mustDecode[videoReactionResponse](t, call(http.MethodPut, "/api/video/v-1/reaction", `{"reaction":"dislike"}`, alice))
	if disliked.Reaction != "dislike" || disliked.Likes != 0 || disliked.Dislikes != 1 {
		t.Fatalf("disliked = %+v", disliked)
	}
	call(http.MethodDelete, "/api/video/v-1/like", "", alice)
	if got, err := cat.UserReactionByVideoID(context.Background(), alice, "v-1"); err != nil || got != catalog.VideoReactionDislike {
		t.Fatalf("DELETE /like overwrote dislike: %q err=%v", got, err)
	}

	// Clear reaction.
	cleared := mustDecode[videoReactionResponse](t, call(http.MethodPut, "/api/video/v-1/reaction", `{"reaction":"none"}`, alice))
	if cleared.Reaction != "none" || cleared.Likes != 0 || cleared.Dislikes != 0 {
		t.Fatalf("cleared = %+v", cleared)
	}
}

func TestVideoReactionsRequireAuthAndValidateInput(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "video-1"})
	uid := seedUser(t, cat, "viewer", "user")

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Put("/api/video/{id}/reaction", srv.handleSetVideoReaction)
	router.Post("/api/video/{id}/like", srv.handleLike)
	router.Delete("/api/video/{id}/like", srv.handleUnlike)

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/video/video-1/reaction", `{"reaction":"like"}`},
		{http.MethodPost, "/api/video/video-1/like", ""},
		{http.MethodDelete, "/api/video/video-1/like", ""},
	} {
		if rr := doReq(router, tc.method, tc.path, tc.body); rr.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	for _, tc := range []struct {
		id, body string
		want     int
	}{
		{"video-1", `{`, http.StatusBadRequest},
		{"video-1", `{"reaction":"love"}`, http.StatusBadRequest},
		{"video-1", `{"reaction":"like"}{}`, http.StatusBadRequest},
		{"missing", `{"reaction":"like"}`, http.StatusNotFound},
	} {
		req := withUser(httptest.NewRequest(http.MethodPut, "/api/video/"+tc.id+"/reaction", strings.NewReader(tc.body)), uid)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != tc.want {
			t.Fatalf("id=%s body=%s: status=%d, want %d", tc.id, tc.body, rr.Code, tc.want)
		}
	}
}
