package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/recommend"
)

func TestHandleVideoRecommendationsMultiSignalAndOldRareTagReach(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	anchor := &catalog.Video{
		ID:               "anchor",
		DriveID:          "drive-1",
		FileID:           "anchor",
		ParentID:         "dir-s1",
		AncestorDirNames: []string{"Root", "Shows", "Season1"},
		Title:            "Anchor Video",
		Author:           "Alice",
		Tags:             []string{"broad", "niche"},
		ThumbnailURL:     "https://thumb.example/anchor.jpg",
		PublishedAt:      now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	// Two-year-old video outside the latest 60 items, sharing the rare tag and author.
	oldRareMatch := &catalog.Video{
		ID:               "old-rare-match",
		DriveID:          "drive-1",
		FileID:           "old-rare-match",
		ParentID:         "dir-archive",
		AncestorDirNames: []string{"Root", "Archive", "Old"},
		Title:            "Old Rare Match",
		Author:           "Alice",
		Tags:             []string{"broad", "niche"},
		ThumbnailURL:     "https://thumb.example/old-rare.jpg",
		Likes:            8,
		PublishedAt:      now.AddDate(-2, 0, 0),
		CreatedAt:        now.AddDate(-2, 0, 0),
		UpdatedAt:        now,
	}
	// Sibling directory video (Shows/Season2) with no shared tags.
	siblingMatch := &catalog.Video{
		ID:               "sibling-season2",
		DriveID:          "drive-1",
		FileID:           "sibling-season2",
		ParentID:         "dir-s2",
		AncestorDirNames: []string{"Root", "Shows", "Season2"},
		Title:            "Season 2 Ep 1",
		Author:           "Alice",
		Tags:             []string{"niche"},
		ThumbnailURL:     "https://thumb.example/s2.jpg",
		PublishedAt:      now.Add(-2 * time.Hour),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	// Same-parent directory episode (already covered by /collection) should be deferred.
	sameParent := &catalog.Video{
		ID:               "same-parent-ep2",
		DriveID:          "drive-1",
		FileID:           "same-parent-ep2",
		ParentID:         "dir-s1",
		AncestorDirNames: []string{"Root", "Shows", "Season1"},
		Title:            "Season 1 Ep 2",
		Author:           "Alice",
		Tags:             []string{"broad", "niche"},
		ThumbnailURL:     "https://thumb.example/s1e2.jpg",
		PublishedAt:      now.Add(-time.Minute),
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	for _, v := range []*catalog.Video{anchor, oldRareMatch, siblingMatch, sameParent} {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	// Seed 60 newer videos with only the broad tag so the old rare video is well
	// past the former 48-item latest window.
	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("broad-new-%02d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID:           id,
			DriveID:      "drive-1",
			FileID:       id,
			ParentID:     fmt.Sprintf("dir-broad-%02d", i),
			Title:        "Broad " + id,
			Author:       fmt.Sprintf("Author-%02d", i),
			Tags:         []string{"broad"},
			ThumbnailURL: "https://thumb.example/" + id + ".jpg",
			PublishedAt:  now.Add(-time.Duration(i+2) * time.Minute),
			CreatedAt:    now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	server := &Server{Catalog: cat}
	req := requestWithVideoID(http.MethodGet, "/api/video/anchor/recommendations", "anchor", strings.NewReader(""))
	rr := httptest.NewRecorder()
	server.handleVideoRecommendations(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var got []VideoCardDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("recommendations = %d, want 6", len(got))
	}

	gotIDs := make(map[string]bool, len(got))
	for _, item := range got {
		if gotIDs[item.ID] {
			t.Fatalf("duplicate recommendation %q in %#v", item.ID, got)
		}
		gotIDs[item.ID] = true
	}
	if gotIDs["anchor"] {
		t.Fatal("recommendations must not include anchor video")
	}
	if !gotIDs["old-rare-match"] {
		t.Fatalf("expected 2-year-old rare-tag/same-author video to be recommended; got=%#v", got)
	}
	if !gotIDs["sibling-season2"] {
		t.Fatalf("expected sibling-directory/rare-tag video to be recommended; got=%#v", got)
	}
	if gotIDs["same-parent-ep2"] {
		t.Fatalf("same-parent collection video should be deferred when cross-directory candidates exist; got=%#v", got)
	}
}

func TestHandleVideoRecommendationsFallsBackToSameParentWhenSmallLibrary(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("ep-%d", i)
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID:           id,
			DriveID:      "drive-1",
			FileID:       id,
			ParentID:     "only-dir",
			Title:        "Series " + id,
			Tags:         []string{"series"},
			ThumbnailURL: "https://thumb.example/" + id + ".jpg",
			PublishedAt:  now.Add(-time.Duration(i) * time.Minute),
			CreatedAt:    now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	server := &Server{Catalog: cat}
	req := requestWithVideoID(http.MethodGet, "/api/video/ep-0/recommendations", "ep-0", strings.NewReader(""))
	rr := httptest.NewRecorder()
	server.handleVideoRecommendations(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var got []VideoCardDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("recommendations = %d, want 3 fallback items from same directory", len(got))
	}
}

func TestRecommendationTagStatsCacheIsIndependentOfPublicTagCache(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	seed := func(id string, tags []string) {
		t.Helper()
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: id, DriveID: "d", FileID: id, Title: id, Tags: tags,
			PublishedAt: clock, CreatedAt: clock, UpdatedAt: clock,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	seed("v1", []string{"alpha"})
	seed("v2", []string{"alpha"})

	srv := &Server{
		Catalog:       cat,
		shortsFeedNow: func() time.Time { return clock },
	}
	stats1, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil {
		t.Fatalf("initial cachedRecommendationTagStats: %v", err)
	}
	if stats1.TotalVideos != 2 || stats1.DocFreq["alpha"] != 2 {
		t.Fatalf("initial stats = %+v, want total=2 alpha=2", stats1)
	}

	// Add 3 more videos and refresh /api/tags independently.
	seed("v3", []string{"alpha"})
	seed("v4", []string{"beta"})
	seed("v5", []string{"beta"})

	tagsRR := httptest.NewRecorder()
	srv.handleTags(tagsRR, httptest.NewRequest(http.MethodGet, "/api/tags", nil))
	if tagsRR.Code != http.StatusOK {
		t.Fatalf("handleTags status = %d body=%s", tagsRR.Code, tagsRR.Body.String())
	}

	// After recommendCache's own TTL expires, tagStats refreshes atomically
	// regardless of /api/tags cache state.
	clock = clock.Add(recommendTagStatsTTL + time.Second)
	stats2, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil {
		t.Fatalf("refreshed cachedRecommendationTagStats: %v", err)
	}
	if stats2.TotalVideos != 5 || stats2.DocFreq["alpha"] != 3 || stats2.DocFreq["beta"] != 2 {
		t.Fatalf("refreshed stats = %+v, want total=5 alpha=3 beta=2", stats2)
	}

	// Explicit InvalidateTagCache clears both public and recommendation caches immediately.
	seed("v6", []string{"gamma"})
	srv.InvalidateTagCache()
	stats3, err := srv.cachedRecommendationTagStats(ctx)
	if err != nil {
		t.Fatalf("invalidated cachedRecommendationTagStats: %v", err)
	}
	if stats3.TotalVideos != 6 || stats3.DocFreq["gamma"] != 1 {
		t.Fatalf("invalidated stats = %+v, want total=6 gamma=1", stats3)
	}
}

func TestFilterBroadRecallTagsSkipsUbiquitousTagsUnlessAllBroad(t *testing.T) {
	stats := recommend.TagStats{
		TotalVideos: 1000,
		DocFreq: map[string]int{
			"niche": 20,
			"mid":   200,
			"broad": 600,
			"huge":  900,
		},
	}
	// Narrow tags exist -> broad (>40%) tags are dropped from recall.
	got := filterBroadRecallTags(sortTagsByRarity([]string{"huge", "broad", "mid", "niche"}, stats), stats)
	if len(got) != 2 || got[0] != "niche" || got[1] != "mid" {
		t.Fatalf("filterBroadRecallTags(mixed) = %v, want [niche mid]", got)
	}
	// Only broad tags -> keep the rarest one so recall still has a signal.
	allBroad := filterBroadRecallTags(sortTagsByRarity([]string{"huge", "broad"}, stats), stats)
	if len(allBroad) != 1 || allBroad[0] != "broad" {
		t.Fatalf("filterBroadRecallTags(all broad) = %v, want [broad]", allBroad)
	}
}
