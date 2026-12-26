package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func fetchShorts(t *testing.T, srv *Server, path string, uid int64) shortsFeedResponse {
	t.Helper()
	rr := doHandler(srv.handleShortsNext, withUser(httptest.NewRequest(http.MethodGet, path, nil), uid))
	if rr.Code != http.StatusOK {
		t.Fatalf("shorts %s = %d %s", path, rr.Code, rr.Body.String())
	}
	return mustDecode[shortsFeedResponse](t, rr)
}

func TestShortsOrderedModesFreezeSortingAndResumeAfterRestart(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string][]string{
		"latest": {"latest", "older-liked", "recent-liked", "a-tie", "b-tie", "most-liked"},
		"hot":    {"most-liked", "recent-liked", "older-liked", "a-tie", "b-tie"},
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			cat := openTestCatalog(t)
			now := time.Now()
			for _, v := range []*catalog.Video{
				{ID: "latest", PublishedAt: now},
				{ID: "older-liked", PublishedAt: now.Add(-30 * time.Minute), Likes: 5, LastLikedAt: now.Add(-time.Hour)},
				{ID: "recent-liked", PublishedAt: now.Add(-time.Hour), Likes: 5, LastLikedAt: now},
				{ID: "a-tie", PublishedAt: now.Add(-2 * time.Hour), Likes: 1},
				{ID: "b-tie", PublishedAt: now.Add(-2 * time.Hour), Likes: 1},
				{ID: "most-liked", PublishedAt: now.Add(-3 * time.Hour), Likes: 9},
				{ID: "hidden", PublishedAt: now.Add(time.Hour), Likes: 100},
			} {
				seedVideo(t, cat, v)
			}
			if err := cat.MarkInvalidSizeSources(ctx, "drive", []string{"hidden"}); err != nil {
				t.Fatal(err)
			}

			first := fetchShorts(t, &Server{Catalog: cat}, "/api/shorts/next?mode="+mode+"&count=2", 0)
			if first.Total != len(want) || first.RoundComplete || first.NextCursor != 2 {
				t.Fatalf("first = %+v", first)
			}
			// Mutate library and likes mid-round, then resume on a fresh Server (simulated restart).
			seedVideo(t, cat, &catalog.Video{ID: "inserted-later", PublishedAt: now.Add(time.Hour), Likes: 99})
			liker := seedUser(t, cat, "liker", "user")
			_, _ = cat.SetUserReaction(ctx, liker, "latest", catalog.VideoReactionLike)

			restarted := &Server{Catalog: cat}
			next := fetchShorts(t, restarted, fmt.Sprintf("/api/shorts/next?mode=%s&count=20&feedToken=%s&cursor=%d", mode, first.FeedToken, first.NextCursor), 0)
			var got []string
			for _, item := range append(first.Items, next.Items...) {
				got = append(got, item.ID)
			}
			if !slices.Equal(got, want) || !next.RoundComplete || next.NextCursor != len(want) {
				t.Fatalf("frozen %s = %v (complete=%v cursor=%d), want %v", mode, got, next.RoundComplete, next.NextCursor, want)
			}
			replayed := fetchShorts(t, restarted, "/api/shorts/next?mode="+mode+"&count=2&feedToken="+first.FeedToken, 0)
			if replayed.Items[0].ID != first.Items[0].ID || replayed.Items[1].ID != first.Items[1].ID {
				t.Fatal("replaying cursor=0 changed order")
			}
		})
	}
}

func TestShortsLatestRoundsCapAt100AndExpireLegacySnapshots(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	srv := &Server{Catalog: cat}

	// Empty library returns empty round with no token.
	if empty := fetchShorts(t, srv, "/api/shorts/next?mode=latest&count=2", 0); len(empty.Items) != 0 || !empty.RoundComplete || empty.FeedToken != "" {
		t.Fatalf("empty = %+v", empty)
	}

	now := time.Now()
	allIDs := make([]string, 0, 105)
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("video-%03d", i)
		v := &catalog.Video{ID: id, PublishedAt: now.Add(-time.Duration(i/2) * time.Minute)}
		if i >= 100 {
			v.ThumbnailURL = "/p/thumb/" + id // older thumbnail must not displace newer
		}
		seedVideo(t, cat, v)
		allIDs = append(allIDs, id)
	}
	seedVideo(t, cat, &catalog.Video{ID: "hidden-newest", Hidden: true, PublishedAt: now.Add(time.Hour)})

	first := fetchShorts(t, srv, "/api/shorts/next?mode=latest&count=20", 0)
	if first.Total != 100 {
		t.Fatalf("latest total = %d, want 100", first.Total)
	}
	seedVideo(t, cat, &catalog.Video{ID: "inserted-later", PublishedAt: now.Add(time.Hour)})

	// Restart resumes bounded 100-item snapshot; next round starts with inserted-later.
	restarted := &Server{Catalog: cat}
	var got []string
	cur := first
	for {
		for _, item := range cur.Items {
			got = append(got, item.ID)
		}
		if cur.RoundComplete {
			break
		}
		cur = fetchShorts(t, restarted, fmt.Sprintf("/api/shorts/next?mode=latest&count=40&feedToken=%s&cursor=%d", first.FeedToken, cur.NextCursor), 0)
	}
	if !slices.Equal(got, allIDs[:100]) {
		t.Fatalf("round mismatch: len=%d first=%q last=%q", len(got), got[0], got[len(got)-1])
	}
	if next := fetchShorts(t, restarted, "/api/shorts/next?mode=latest&count=1", 0); next.Items[0].ID != "inserted-later" || next.Total != 100 {
		t.Fatalf("next round = %+v", next)
	}

	// Legacy >100 full-library snapshots expire with 410 (both memory and persisted).
	legacy := make([]string, 105)
	copy(legacy, allIDs)
	restarted.storeShortsFeed("old-latest", legacy)
	for _, inst := range []*Server{restarted, {Catalog: cat}} {
		if rr := doHandler(inst.handleShortsNext, httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=latest&feedToken=old-latest&cursor=0", nil)); rr.Code != http.StatusGone {
			t.Fatalf("legacy full-library latest = %d, want 410", rr.Code)
		}
	}
}

func TestShortsHotIncludesAllLikedVideosAndSkipsUnliked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	liker := seedUser(t, cat, "hot-liker", "user")

	var want []string
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("video-%03d", i)
		likes := 0
		var lastLiked time.Time
		if i < 102 && i != 20 {
			likes = 1
			if i < 20 {
				lastLiked = now.Add(time.Hour)
			}
			want = append(want, id)
		}
		seedVideo(t, cat, &catalog.Video{ID: id, Likes: likes, LastLikedAt: lastLiked, PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	_, _ = cat.SetUserReaction(ctx, liker, "video-020", catalog.VideoReactionLike)
	seedVideo(t, cat, &catalog.Video{ID: "hidden-liked", Hidden: true, Likes: 200})

	// Hot mode is not capped at 100 (102 liked videos) and skips videos unliked mid-round.
	first := fetchShorts(t, &Server{Catalog: cat}, "/api/shorts/next?mode=hot&count=20", 0)
	if first.Total != 102 || first.RoundComplete {
		t.Fatalf("hot first = %+v", first)
	}
	if _, err := cat.ClearUserLike(ctx, liker, "video-020"); err != nil {
		t.Fatal(err)
	}
	restarted := &Server{Catalog: cat}
	var got []string
	cur := first
	for {
		for _, item := range cur.Items {
			if item.Likes <= 0 {
				t.Fatalf("unliked video returned in hot feed: %+v", item)
			}
			got = append(got, item.ID)
		}
		if cur.RoundComplete {
			break
		}
		cur = fetchShorts(t, restarted, fmt.Sprintf("/api/shorts/next?mode=hot&count=40&feedToken=%s&cursor=%d", first.FeedToken, cur.NextCursor), 0)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("hot round len=%d, want %d", len(got), len(want))
	}

	// Older persisted hot snapshot containing unliked videos skips them cleanly.
	oldIDs := []string{"video-104", "video-103", "video-000", "video-001"}
	restarted.storeShortsFeed("old-hot", oldIDs)
	resumed := fetchShorts(t, &Server{Catalog: cat}, "/api/shorts/next?mode=hot&feedToken=old-hot&count=2", 0)
	if len(resumed.Items) != 2 || resumed.Items[0].ID != "video-000" || resumed.Items[1].ID != "video-001" || !resumed.RoundComplete {
		t.Fatalf("resumed old hot = %+v", resumed)
	}
}

func TestShortsRecommendLightweightSnapshotResumesAndExcludesInserts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	const count = 20
	expected := make(map[string]bool, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("rec-%03d", i)
		expected[id] = true
		seedVideo(t, cat, &catalog.Video{ID: id, PublishedAt: now.Add(-time.Duration(i) * time.Minute)})
	}

	first := fetchShorts(t, &Server{Catalog: cat}, "/api/shorts/next?mode=recommend&count=5", 0)
	if first.Total != count || first.FeedToken == "" || len(first.Items) != 5 {
		t.Fatalf("first recommend = %+v", first)
	}
	persisted, _, err := cat.LoadShortsFeedSnapshot(ctx, first.FeedToken)
	if err != nil || persisted == nil || persisted.RowIDs == nil || len(persisted.RowIDs.Blob) != 8+count*4 {
		t.Fatalf("persisted rowid snapshot = %+v err=%v", persisted, err)
	}

	// Insert new video & hide an already-viewed video; resuming after restart must neither leak nor skip neighbors.
	seedVideo(t, cat, &catalog.Video{ID: "late-insert", PublishedAt: now.Add(time.Hour)})
	if err := cat.MarkInvalidSizeSources(ctx, "drive", []string{first.Items[1].ID}); err != nil {
		t.Fatal(err)
	}
	delete(expected, first.Items[1].ID)

	restarted := &Server{Catalog: cat}
	seen := make(map[string]bool, count)
	var order []string
	cur := first
	for {
		for _, item := range cur.Items {
			if item.ID == "late-insert" || seen[item.ID] {
				t.Fatalf("unexpected item %q in round", item.ID)
			}
			seen[item.ID] = true
			order = append(order, item.ID)
		}
		if cur.RoundComplete {
			break
		}
		cur = fetchShorts(t, restarted, fmt.Sprintf("/api/shorts/next?mode=recommend&count=7&feedToken=%s&cursor=%d", first.FeedToken, cur.NextCursor), 0)
	}
	if len(seen) != count {
		t.Fatalf("visited %d videos, want %d", len(seen), count)
	}
	for id := range expected {
		if !seen[id] {
			t.Fatalf("missing %q from round", id)
		}
	}

	replayed := fetchShorts(t, restarted, "/api/shorts/next?mode=recommend&count=4&feedToken="+first.FeedToken, 0)
	wantReplay := []string{order[0], order[2], order[3], order[4]}
	for i, item := range replayed.Items {
		if item.ID != wantReplay[i] {
			t.Fatalf("replay[%d] = %q, want %q", i, item.ID, wantReplay[i])
		}
	}
}

func TestShortsModeValidationExpiryIsolationAndEviction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	seedVideo(t, cat, &catalog.Video{ID: "v1", Likes: 3, PublishedAt: now})

	// Unsupported mode -> 400.
	if rr := doHandler((&Server{}).handleShortsNext, httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=unknown", nil)); rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown mode = %d, want 400", rr.Code)
	}

	clock := now
	srv := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return clock }}
	first := fetchShorts(t, srv, "/api/shorts/next?mode=latest&count=1", 0)

	// Cross-mode token reuse returns 410 (both in-memory and after restart).
	for _, otherMode := range []string{"hot", "recommend"} {
		for _, inst := range []*Server{srv, {Catalog: cat, shortsFeedNow: func() time.Time { return clock }}} {
			if rr := doHandler(inst.handleShortsNext, httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode="+otherMode+"&feedToken="+first.FeedToken, nil)); rr.Code != http.StatusGone {
				t.Fatalf("cross-mode %s = %d, want 410", otherMode, rr.Code)
			}
		}
	}

	// Expiry returns 410 and prunes persisted snapshot after restart.
	clock = clock.Add(shortsFeedTTL)
	restarted := &Server{Catalog: cat, shortsFeedNow: func() time.Time { return clock }}
	if rr := doHandler(restarted.handleShortsNext, httptest.NewRequest(http.MethodGet, "/api/shorts/next?mode=latest&feedToken="+first.FeedToken+"&cursor=1", nil)); rr.Code != http.StatusGone {
		t.Fatalf("expired token = %d, want 410", rr.Code)
	}
	if ids, _, err := cat.LoadShortsFeed(ctx, first.FeedToken); err != nil || ids != nil {
		t.Fatalf("expired session not pruned: %v err=%v", ids, err)
	}

	// Account-bound recommend session isolation.
	srv.rememberShortsFeed("shared-tok", &catalog.ShortsFeedSnapshot{Mode: "recommend"}, clock)
	alice := srv.shortsRecommendSession("shared-tok", 1, true)
	alice.recordServed("alice-video")
	if srv.shortsRecommendSession("shared-tok", 2, false) != nil {
		t.Fatal("other account saw Alice's session")
	}
	bob := srv.shortsRecommendSession("shared-tok", 2, true)
	if bob == alice || len(bob.servedSet) != 0 || srv.shortsRecommendSession("shared-tok", 1, false) != alice {
		t.Fatal("creating Bob's session compromised Alice's session")
	}

	// LRU eviction keeps shortsFeeds bounded.
	evictSrv := &Server{shortsFeedNow: func() time.Time { return clock }}
	for i := 0; i <= maxShortsFeedSessions; i++ {
		evictSrv.storeShortsFeed("feed-"+strconv.Itoa(i), []string{"v"})
		clock = clock.Add(time.Second)
	}
	if evictSrv.shortsFeeds.len() != maxShortsFeedSessions {
		t.Fatalf("len = %d, want %d", evictSrv.shortsFeeds.len(), maxShortsFeedSessions)
	}
	if _, ok := evictSrv.shortsFeeds.peek("feed-0"); ok {
		t.Fatal("oldest feed not evicted")
	}
}

type apiPrewarmCall struct{ fileID, userAgent string }

type apiPrewarmDrive struct {
	drives.Drive
	calls chan apiPrewarmCall
}

func (d *apiPrewarmDrive) Kind() string               { return "p115" }
func (d *apiPrewarmDrive) ID() string                 { return "drive" }
func (d *apiPrewarmDrive) Init(context.Context) error { return nil }
func (d *apiPrewarmDrive) List(context.Context, string) ([]drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *apiPrewarmDrive) Stat(context.Context, string) (*drives.Entry, error) {
	return nil, drives.ErrNotSupported
}
func (d *apiPrewarmDrive) StreamURL(ctx context.Context, id string) (*drives.StreamLink, error) {
	return d.StreamURLWithHeader(ctx, id, nil)
}
func (d *apiPrewarmDrive) StreamURLWithHeader(_ context.Context, id string, h http.Header) (*drives.StreamLink, error) {
	d.calls <- apiPrewarmCall{fileID: id, userAgent: h.Get("User-Agent")}
	return &drives.StreamLink{URL: "https://cdn.example/" + id, Expires: time.Now().Add(10 * time.Minute)}, nil
}
func (d *apiPrewarmDrive) Upload(context.Context, string, string, io.Reader, int64) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *apiPrewarmDrive) EnsureDir(context.Context, string) (string, error) {
	return "", drives.ErrNotSupported
}
func (d *apiPrewarmDrive) RootID() string { return "root" }

func TestShortsMetadataBitrateAndPrewarm(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "sized", Size: 300 << 20, DurationSeconds: 388})
	seedVideo(t, cat, &catalog.Video{ID: "unsized", Size: 0, DurationSeconds: 0})
	seedVideo(t, cat, &catalog.Video{ID: "size-only", Size: 100 << 20, DurationSeconds: 0})
	seedVideo(t, cat, &catalog.Video{ID: "dur-only", Size: 0, DurationSeconds: 120})

	srv := &Server{Catalog: cat}
	rr := doHandler(srv.handleShortsNext, httptest.NewRequest(http.MethodGet, "/api/shorts/next?count=5", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("shorts = %d %s", rr.Code, rr.Body.String())
	}
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, item := range raw.Items {
		var id string
		_ = json.Unmarshal(item["id"], &id)
		_, hasSize := item["sizeBytes"]
		_, hasDur := item["durationSeconds"]
		want := id == "sized"
		if hasSize != want || hasDur != want {
			t.Fatalf("%s bitrate metadata keys size=%v dur=%v, want %v", id, hasSize, hasDur, want)
		}
	}

	// Prewarm endpoint validation + first-2 cloud target prewarming with User-Agent.
	if bad := doHandler(srv.handleShortsPrewarm, httptest.NewRequest(http.MethodPost, "/api/shorts/prewarm", nil)); bad.Code != http.StatusBadRequest {
		t.Fatalf("empty prewarm = %d, want 400", bad.Code)
	}
	reg := proxy.NewRegistry()
	drv := &apiPrewarmDrive{calls: make(chan apiPrewarmCall, 3)}
	reg.Set("drive", drv)
	srv.Proxy = proxy.New(reg)
	srv.prewarmShortsStreamLinks([]*catalog.Video{
		{ID: "first", DriveID: "drive", FileID: "orig-1"},
		{ID: "second", DriveID: "drive", FileID: "orig-2"},
		{ID: "third", DriveID: "drive", FileID: "orig-3"},
		{ID: "upload", DriveID: localUploadDriveID, FileID: "up.mp4"},
	}, http.Header{"User-Agent": {"Shorts-Browser"}})

	got := make(map[string]string, 2)
	for len(got) < 2 {
		select {
		case c := <-drv.calls:
			got[c.fileID] = c.userAgent
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for prewarm calls: %v", got)
		}
	}
	if got["orig-1"] != "Shorts-Browser" || got["orig-2"] != "Shorts-Browser" || len(got) != 2 {
		t.Fatalf("prewarm calls = %v", got)
	}
	select {
	case extra := <-drv.calls:
		t.Fatalf("unexpected third prewarm call: %+v", extra)
	default:
	}
}
