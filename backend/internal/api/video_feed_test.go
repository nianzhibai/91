package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func requestVideoFeed(t *testing.T, server *Server, path string) videoFeedResponse {
	t.Helper()
	rr := doHandler(server.handleVideoFeed, httptest.NewRequest(http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("feed %s = %d %s", path, rr.Code, rr.Body.String())
	}
	return mustDecode[videoFeedResponse](t, rr)
}

func videoFeedIDs(items []VideoCardDTO) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func newHomeTestRouter(t *testing.T, total, readyCount int) (*Server, http.Handler, *http.Cookie) {
	t.Helper()
	cat := openTestCatalog(t)
	now := time.Now()
	for i := 0; i < total; i++ {
		id := "home-video-" + strconv.Itoa(i)
		v := &catalog.Video{ID: id, PublishedAt: now.Add(time.Duration(i) * time.Minute)}
		if i < readyCount {
			v.ThumbnailURL = "https://thumb.example/" + id + ".jpg"
		}
		seedVideo(t, cat, v)
	}
	cookie := seedSession(t, cat, "home-session", createSessionUser(t, cat))
	server := &Server{Catalog: cat}
	router := chi.NewRouter()
	server.RegisterRoutes(router, &auth.Authenticator{Catalog: cat})
	return server, router, cookie
}

func requestHomeBatch(t *testing.T, router http.Handler, path string, cookie *http.Cookie) []VideoDTO {
	t.Helper()
	rr := doReq(router, http.MethodGet, path, "", cookie)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, rr.Code, rr.Body.String())
	}
	return mustDecode[[]VideoDTO](t, rr)
}

func assertUniqueHomeBatch(t *testing.T, items []VideoDTO) {
	t.Helper()
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, dup := seen[item.ID]; dup {
			t.Fatalf("duplicate video %q in home batch", item.ID)
		}
		seen[item.ID] = struct{}{}
	}
}

func TestVideoFeedSnapshotCursorIdempotencyAndPrivacy(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 7; i++ {
		seedVideo(t, cat, &catalog.Video{
			ID: "listing-" + strconv.Itoa(i), ThumbnailURL: "/p/thumb/v",
			PublishedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	server := &Server{Catalog: cat}

	// Identical deterministic feeds share a single snapshot and support idempotent replay.
	first := requestVideoFeed(t, server, "/api/feed?kind=listing&sort=latest&count=3")
	shared := requestVideoFeed(t, server, "/api/feed?kind=latest&count=3")
	if first.FeedToken == "" || first.Total != 7 || first.NextCursor != 3 || first.Exhausted ||
		shared.FeedToken != first.FeedToken || server.videoFeeds.len() != 1 {
		t.Fatalf("first=%+v shared=%+v len=%d", first, shared, server.videoFeeds.len())
	}
	repeated := requestVideoFeed(t, server, "/api/feed?kind=listing&feedToken="+first.FeedToken+"&cursor=0&count=3")
	if !slices.Equal(videoFeedIDs(repeated.Items), videoFeedIDs(first.Items)) {
		t.Fatalf("repeated batch mismatch")
	}

	// Post-snapshot insert does not leak into the frozen snapshot, while a fresh request sees it.
	seedVideo(t, cat, &catalog.Video{ID: "new-after-snapshot", PublishedAt: time.Now()})
	fresh := requestVideoFeed(t, server, "/api/feed?kind=latest&count=3")
	if fresh.FeedToken == first.FeedToken || fresh.Total != 8 {
		t.Fatalf("fresh feed reused stale snapshot: %+v", fresh)
	}
	peeked, _ := server.videoFeeds.peek(first.FeedToken)
	next := requestVideoFeed(t, server, "/api/feed?kind=listing&feedToken="+first.FeedToken+"&cursor=3&count=3")
	if !slices.Equal(videoFeedIDs(next.Items), peeked[3:6]) || slices.Contains(videoFeedIDs(next.Items), "new-after-snapshot") {
		t.Fatalf("frozen range = %v, want %v", videoFeedIDs(next.Items), peeked[3:6])
	}

	// Completed first batch retains no snapshot and omits unused fields.
	server2 := &Server{Catalog: cat}
	completed := requestVideoFeed(t, server2, "/api/feed?kind=listing&count=10")
	if completed.FeedToken != "" || !completed.Exhausted || server2.videoFeeds.len() != 0 {
		t.Fatalf("completed = %+v len=%d", completed, server2.videoFeeds.len())
	}
	encoded, _ := json.Marshal(completed.Items[0])
	for _, unused := range []string{"tags", "description", "fileId", "previewLocal"} {
		if strings.Contains(string(encoded), `"`+unused+`"`) {
			t.Fatalf("compact feed item exposed %q: %s", unused, encoded)
		}
	}

	// Random recommendations stay private per request, refresh immediately on
	// CatalogVersion() mutations, and expire cleanly at readinessSnapshotCacheTTL.
	clock := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	server2.homeRecommendationNow = func() time.Time { return clock }
	r1 := requestVideoFeed(t, server2, "/api/feed?kind=recommend&count=2")
	r2 := requestVideoFeed(t, server2, "/api/feed?kind=recommend&count=2")
	if r1.FeedToken == "" || r2.FeedToken == "" || r1.FeedToken == r2.FeedToken || server2.videoFeeds.len() != 2 {
		t.Fatalf("recommend tokens %q / %q len=%d", r1.FeedToken, r2.FeedToken, server2.videoFeeds.len())
	}
	seedVideo(t, cat, &catalog.Video{ID: "recommend-fresh", ThumbnailURL: "/p/thumb/fresh", PublishedAt: time.Now()})
	r3 := requestVideoFeed(t, server2, "/api/feed?kind=recommend&count=20")
	if r3.Total != 9 || !slices.Contains(videoFeedIDs(r3.Items), "recommend-fresh") {
		t.Fatalf("recommend after catalog insert = total=%d ids=%v, want 9 with recommend-fresh", r3.Total, videoFeedIDs(r3.Items))
	}
	clock = clock.Add(readinessSnapshotCacheTTL)
	r4 := requestVideoFeed(t, server2, "/api/feed?kind=recommend&count=20")
	if r4.Total != 9 {
		t.Fatalf("recommend after TTL expiry = total=%d, want 9", r4.Total)
	}
}

func TestVideoFeedSharesDeterministicSnapshotConcurrently(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	now := time.Now()
	for i := 0; i < 10; i++ {
		seedVideo(t, cat, &catalog.Video{ID: "shared-" + strconv.Itoa(i), PublishedAt: now.Add(time.Duration(i) * time.Minute)})
	}
	server := &Server{Catalog: cat}
	const clients = 16
	tokens := make(chan string, clients)
	errs := make(chan error, clients)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(clients)
	for range clients {
		go func() {
			defer wg.Done()
			<-start
			rr := doHandler(server.handleVideoFeed, httptest.NewRequest(http.MethodGet, "/api/feed?kind=latest&count=2", nil))
			if rr.Code != http.StatusOK {
				errs <- fmt.Errorf("status=%d", rr.Code)
				return
			}
			var resp videoFeedResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				errs <- err
				return
			}
			tokens <- resp.FeedToken
		}()
	}
	close(start)
	wg.Wait()
	close(tokens)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var shared string
	for tok := range tokens {
		if tok == "" || (shared != "" && tok != shared) {
			t.Fatalf("concurrent token = %q, want shared %q", tok, shared)
		}
		shared = tok
	}
	if server.videoFeeds.len() != 1 {
		t.Fatalf("stored snapshots = %d, want 1", server.videoFeeds.len())
	}
}

func TestVideoFeedSkipsRemovedSnapshotRowsAndExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	for i := 0; i < 3; i++ {
		seedVideo(t, cat, &catalog.Video{ID: "visible-" + strconv.Itoa(i), PublishedAt: now.Add(time.Duration(i) * time.Minute)})
	}
	clock := now
	server := &Server{Catalog: cat, videoFeedNow: func() time.Time { return clock }}
	first := requestVideoFeed(t, server, "/api/feed?kind=latest&count=1")

	peeked, _ := server.videoFeeds.peek(first.FeedToken)
	removedID := peeked[first.NextCursor]
	removed, err := cat.GetVideo(ctx, removedID)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.MarkInvalidSizeSources(ctx, removed.DriveID, []string{removed.FileID}); err != nil {
		t.Fatal(err)
	}

	next := requestVideoFeed(t, server, "/api/feed?feedToken="+first.FeedToken+"&cursor="+strconv.Itoa(first.NextCursor)+"&count=1")
	if len(next.Items) != 1 || next.Items[0].ID == removedID || next.NextCursor <= first.NextCursor+1 {
		t.Fatalf("did not skip removed row: %+v", next)
	}

	clock = clock.Add(videoFeedTTL)
	if rr := doHandler(server.handleVideoFeed, httptest.NewRequest(http.MethodGet, "/api/feed?feedToken="+first.FeedToken+"&cursor="+strconv.Itoa(next.NextCursor)+"&count=1", nil)); rr.Code != http.StatusGone {
		t.Fatalf("expired feed = %d, want 410", rr.Code)
	}
}

func TestHomeRouteRoundLifecycleReadyPriorityAndValidation(t *testing.T) {
	t.Parallel()
	// Rejects invalid recommendation count.
	if rr := doHandler((&Server{}).handleHome, httptest.NewRequest(http.MethodGet, "/api/home?count=13", nil)); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid count = %d, want 400", rr.Code)
	}

	// Ready thumbnails come first, and a 28-video library completes before repeating.
	server, router, cookie := newHomeTestRouter(t, 28, 20)
	seen := make(map[string]struct{}, 28)
	for i, count := range []int{8, 12, 8} {
		batch := requestHomeBatch(t, router, "/api/home?count="+strconv.Itoa(count), cookie)
		if len(batch) != count {
			t.Fatalf("batch %d len = %d, want %d", i, len(batch), count)
		}
		assertUniqueHomeBatch(t, batch)
		for _, item := range batch {
			if i == 0 && item.Thumbnail == "" {
				t.Fatalf("first batch returned pending thumbnail video %q before ready pool exhausted", item.ID)
			}
			if _, dup := seen[item.ID]; dup {
				t.Fatalf("video %q repeated before 28-video round completed", item.ID)
			}
			seen[item.ID] = struct{}{}
		}
	}
	if len(seen) != 28 || len(server.homeRecommendationSessions) != 1 {
		t.Fatalf("seen=%d sessions=%d", len(seen), len(server.homeRecommendationSessions))
	}
	if nextRound := requestHomeBatch(t, router, "/api/home?count=8", cookie); len(nextRound) != 8 {
		t.Fatalf("next round len = %d, want 8", len(nextRound))
	}

	// Boundary batch finishes old-round remainder before filling from next round.
	_, bRouter, bCookie := newHomeTestRouter(t, 14, 14)
	first := requestHomeBatch(t, bRouter, "/api/home?count=12", bCookie)
	second := requestHomeBatch(t, bRouter, "/api/home?count=12", bCookie)
	assertUniqueHomeBatch(t, first)
	assertUniqueHomeBatch(t, second)
	firstIDs := make(map[string]struct{}, 12)
	for _, item := range first {
		firstIDs[item.ID] = struct{}{}
	}
	unseenAtBoundary := 0
	for idx, item := range second {
		if _, old := firstIDs[item.ID]; !old {
			unseenAtBoundary++
			if idx >= 2 {
				t.Fatalf("old-round remainder appeared after next round started at index %d", idx)
			}
		}
	}
	if unseenAtBoundary != 2 {
		t.Fatalf("unseen at boundary = %d, want 2", unseenAtBoundary)
	}

	// Small library does not duplicate cards to pad grid size.
	_, sRouter, sCookie := newHomeTestRouter(t, 5, 3)
	for range 2 {
		batch := requestHomeBatch(t, sRouter, "/api/home?count="+strconv.Itoa(homePageSize), sCookie)
		if len(batch) != 5 {
			t.Fatalf("small library len = %d, want 5", len(batch))
		}
		assertUniqueHomeBatch(t, batch)
	}
}

func TestHomeLatestSnapshotRotationAndTTLRefresh(t *testing.T) {
	t.Parallel()
	server, router, cookie := newHomeTestRouter(t, 20, 20)
	clock := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	server.homeRecommendationNow = func() time.Time { return clock }

	first := requestHomeBatch(t, router, "/api/home/latest?count=8", cookie)
	firstIDs := make(map[string]struct{}, len(first))
	for _, item := range first {
		firstIDs[item.ID] = struct{}{}
	}

	seedVideo(t, server.Catalog, &catalog.Video{
		ID: "new-latest-video", ThumbnailURL: "https://thumb.example/new.jpg",
		PublishedAt: time.Now().Add(24 * time.Hour),
	})

	withinTTL := requestHomeBatch(t, router, "/api/home/latest?count=8", cookie)
	for _, item := range withinTTL {
		if item.ID == "new-latest-video" {
			t.Fatal("new video appeared before shared latest snapshot TTL expired")
		}
	}

	clock = clock.Add(homeLatestSnapshotTTL)
	afterTTL := requestHomeBatch(t, router, "/api/home/latest?count=4", cookie)
	if len(afterTTL) != 4 || afterTTL[0].ID != "new-latest-video" {
		t.Fatalf("after TTL = %+v, want new-latest-video first", afterTTL)
	}
	for _, item := range append(withinTTL, afterTTL...) {
		if _, dup := firstIDs[item.ID]; dup {
			t.Fatalf("refresh repeated consumed latest video %q", item.ID)
		}
	}
}

func TestHomeRoutesSerializeConcurrentRefreshes(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/api/home?count=12", "/api/home/latest?count=12"} {
		t.Run(path, func(t *testing.T) {
			_, router, cookie := newHomeTestRouter(t, 24, 24)
			type result struct {
				items []VideoDTO
				err   error
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for range 2 {
				go func() {
					<-start
					rr := doReq(router, http.MethodGet, path, "", cookie)
					if rr.Code != http.StatusOK {
						results <- result{err: fmt.Errorf("status=%d", rr.Code)}
						return
					}
					var items []VideoDTO
					results <- result{items: items, err: json.Unmarshal(rr.Body.Bytes(), &items)}
				}()
			}
			close(start)
			seen := make(map[string]struct{}, 24)
			for range 2 {
				res := <-results
				if res.err != nil || len(res.items) != 12 {
					t.Fatalf("concurrent batch len=%d err=%v", len(res.items), res.err)
				}
				assertUniqueHomeBatch(t, res.items)
				for _, item := range res.items {
					if _, dup := seen[item.ID]; dup {
						t.Fatalf("concurrent refreshes duplicated video %q", item.ID)
					}
					seen[item.ID] = struct{}{}
				}
			}
			if len(seen) != 24 {
				t.Fatalf("unique videos = %d, want 24", len(seen))
			}
		})
	}
}
