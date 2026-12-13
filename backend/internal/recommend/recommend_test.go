package recommend

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestScoringSignals(t *testing.T) {
	// Directory semantic classification (including multi-tag dilution guards).
	if prof := ClassifyDirectory(nil, 0); !prof.Semantic || prof.TopShare != 1 {
		t.Fatalf("empty directory profile = %+v, want semantic=true topShare=1", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"anime": 4, "scifi": 3, "short": 3}, 10); !prof.Semantic || prof.TopShare != 0.4 {
		t.Fatalf("topShare=0.40 profile = %+v, want semantic=true topShare=0.4", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"anime": 10, "4k": 10, "series-a": 10}, 10); !prof.Semantic || prof.TopShare != 1 {
		t.Fatalf("multi-tag cohesive folder profile = %+v, want semantic=true topShare=1", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"a": 3, "b": 3, "c": 3, "d": 1}, 10); prof.Semantic {
		t.Fatalf("mixed dump folder profile = %+v, want semantic=false", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"a": 3, "b": 3, "c": 3, "d": 3, "e": 3, "f": 3, "g": 2}, 10); prof.Semantic {
		t.Fatalf("multi-tag mixed dump folder profile = %+v, want semantic=false", prof)
	}

	// IDF weights rare tags above broad tags.
	stats := NormalizeTagStats(TagStats{TotalVideos: 1000, DocFreq: map[string]int{"broad": 500, "rare": 5}})
	anchorTags := []string{"broad", "rare"}
	broadOnly := TagSimilarity(anchorTags, []string{"broad"}, stats)
	rareOnly := TagSimilarity(anchorTags, []string{"rare"}, stats)
	if rareOnly <= broadOnly || TagSimilarity(anchorTags, anchorTags, stats) <= rareOnly {
		t.Fatalf("unexpected IDF similarity ordering: broad=%v rare=%v", broadOnly, rareOnly)
	}

	// Directory relation distinguishes same-parent, sibling, cousin, and cross-drive.
	anchor := Candidate{ID: "a", DriveID: "d1", ParentID: "p-s1", DirPath: "Anime/Season1"}
	sameParent := Candidate{ID: "b", DriveID: "d1", ParentID: "p-s1", DirPath: "Anime/Season1"}
	sibling := Candidate{ID: "c", DriveID: "d1", ParentID: "p-s2", DirPath: "Anime/Season2"}
	cousin := Candidate{ID: "d", DriveID: "d1", ParentID: "p-ova", DirPath: "Anime/Specials/OVA"}
	otherDrive := Candidate{ID: "e", DriveID: "d2", ParentID: "p-s2", DirPath: "Anime/Season2"}
	if !SameParentDirectory(anchor, sameParent) || DirectoryRelation(anchor, sameParent) != 0 {
		t.Fatal("same-parent directory relation failed")
	}
	if got := DirectoryRelation(anchor, sibling); got != 1.0 {
		t.Fatalf("sibling directory relation = %v, want 1.0", got)
	}
	if got := DirectoryRelation(anchor, cousin); got != 0.45 {
		t.Fatalf("cousin directory relation = %v, want 0.45", got)
	}
	if got := DirectoryRelation(anchor, otherDrive); got != 0 {
		t.Fatalf("cross-drive directory relation = %v, want 0", got)
	}
}

func TestSeriesMatchingAndNext(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []Candidate{
		{ID: "ep10", FileName: "MySeries_10.mp4", CreatedAt: base},
		{ID: "ep2", FileName: "MySeries_2.mp4", CreatedAt: base},
		{ID: "ep1", FileName: "MySeries_1.mp4", CreatedAt: base},
		{ID: "ep3", FileName: "MySeries_3.mp4", CreatedAt: base},
	}
	if !IsSeries(items) || IsSeries(items[:2]) {
		t.Fatal("series threshold detection failed")
	}
	if stem := SeriesStem("12345.mp4", ""); stem != "" {
		t.Fatalf("numeric-only filename stem = %q, want empty", stem)
	}
	next := NextInSeries(items[1], items, map[string]struct{}{"ep3": {}}, 2)
	if len(next) != 2 || next[0].ID != "ep10" || next[1].ID != "ep1" {
		t.Fatalf("NextInSeries = %+v, want [ep10, ep1]", next)
	}

	for _, pair := range [][2]string{
		{"EP01.mp4", "EP07.mp4"},
		{"S01E01.mp4", "S02E04.mkv"},
		{"VID_20260101_120000.mp4", "VID_20250505_090000.mp4"},
		{"第01集.mp4", "第12集.mkv"},
	} {
		a := Candidate{ID: "a", FileName: pair[0], DriveID: "d1", ParentID: "show-a"}
		b := Candidate{ID: "b", FileName: pair[1], DriveID: "d2", ParentID: "show-b"}
		if got := SeriesMatch(a, b); got != 0 {
			t.Fatalf("SeriesMatch(%s, %s) = %v, want 0", pair[0], pair[1], got)
		}
	}
	if got := SeriesMatch(
		Candidate{ID: "a", FileName: "SSIS-001.mp4", SeriesPrefix: "SSIS"},
		Candidate{ID: "b", FileName: "ssis-777.mp4", SeriesPrefix: "ssis"},
	); got != 1 {
		t.Fatalf("SeriesMatch(shared prefix) = %v, want 1", got)
	}
}

func TestPickRelated(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	t.Run("ranks by IDF author sibling and preserves explore slots", func(t *testing.T) {
		anchor := Candidate{
			ID: "anchor", Title: "SSIS-001 Demo", Author: "Alice", DriveID: "d1",
			ParentID: "dir-s1", DirPath: "Shows/Season1", Tags: []string{"broad", "niche"},
			SeriesPrefix: "SSIS", ThumbnailReady: true, PublishedAt: now,
		}
		got := PickRelated(RelatedRequest{
			Anchor: anchor,
			Candidates: []Candidate{
				{ID: "old-niche-author", Author: "Alice", DriveID: "d1", ParentID: "dir-old", Tags: []string{"niche", "broad"}, ThumbnailReady: true, PublishedAt: now.AddDate(-2, 0, 0)},
				{ID: "niche-only", Author: "Bob", DriveID: "d1", ParentID: "dir-b", Tags: []string{"niche"}, ThumbnailReady: true, PublishedAt: now.AddDate(0, -6, 0)},
				{ID: "sibling-dir", Author: "Carol", DriveID: "d1", ParentID: "dir-s2", DirPath: "Shows/Season2", ThumbnailReady: true, PublishedAt: now.AddDate(0, -1, 0)},
				{ID: "broad-disliked", Author: "Dave", DriveID: "d1", ParentID: "dir-d", Tags: []string{"broad"}, Dislikes: 20, ThumbnailReady: true, PublishedAt: now},
				{ID: "broad-liked", Author: "Eve", DriveID: "d1", ParentID: "dir-e", Tags: []string{"broad"}, Likes: 15, ThumbnailReady: true, PublishedAt: now},
				{ID: "same-parent-episode", Author: "Alice", DriveID: "d1", ParentID: "dir-s1", DirPath: "Shows/Season1", Tags: []string{"niche", "broad"}, ThumbnailReady: true, PublishedAt: now},
			},
			Explore: []Candidate{
				{ID: "explore-1", Author: "X1", DriveID: "d2", ParentID: "ex1", ThumbnailReady: true, PublishedAt: now.AddDate(-1, 0, 0)},
				{ID: "explore-2", Author: "X2", DriveID: "d2", ParentID: "ex2", ThumbnailReady: true, PublishedAt: now.AddDate(-1, 0, 0)},
				{ID: "explore-disliked", Author: "X3", DriveID: "d2", ParentID: "ex3", Dislikes: 10, ThumbnailReady: true, PublishedAt: now},
			},
			TagStats: TagStats{TotalVideos: 1000, DocFreq: map[string]int{"broad": 600, "niche": 4}},
			Now:      now,
			Limit:    6,
		}, rand.New(rand.NewPCG(1, 2)))

		ids := scoredIDs(got)
		if len(got) != 6 || slices.Contains(ids, "anchor") || slices.Contains(ids, "same-parent-episode") {
			t.Fatalf("unexpected picked ids: %v", ids)
		}
		if !slices.Contains(ids, "old-niche-author") || !slices.Contains(ids, "niche-only") {
			t.Fatalf("expected old rare-tag candidates: %v", ids)
		}
		exploreCount := 0
		for _, item := range got {
			if item.IsExplore {
				exploreCount++
			}
		}
		if exploreCount != 2 || slices.Contains(ids, "explore-disliked") {
			t.Fatalf("explore slots = %d, ids = %v", exploreCount, ids)
		}
	})

	t.Run("prioritizes ready thumbnails and spreads authors", func(t *testing.T) {
		got := PickRelated(RelatedRequest{
			Anchor: Candidate{ID: "anchor", Author: "Alice", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
			Candidates: []Candidate{
				{ID: "alice-1", Author: "Alice", DriveID: "d", ParentID: "p1", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "alice-2", Author: "Alice", DriveID: "d", ParentID: "p2", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "alice-3", Author: "Alice", DriveID: "d", ParentID: "p3", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "bob-1", Author: "Bob", DriveID: "d", ParentID: "p4", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "carol-1", Author: "Carol", DriveID: "d", ParentID: "p5", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "dave-1", Author: "Dave", DriveID: "d", ParentID: "p6", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
				{ID: "pending-high", Author: "Alice", DriveID: "d", ParentID: "p7", Tags: []string{"t1"}, Likes: 99, ThumbnailReady: false, PublishedAt: now},
			},
			Now:   now,
			Limit: 6,
		}, rand.New(rand.NewPCG(3, 4)))

		if len(got) != 6 {
			t.Fatalf("picked = %d, want 6", len(got))
		}
		aliceCount := 0
		for i, item := range got {
			if !item.Candidate.ThumbnailReady {
				t.Fatalf("pending thumbnail %q selected while ready candidates existed", item.Candidate.ID)
			}
			if item.Candidate.Author == "Alice" {
				aliceCount++
				if i > 0 && got[i-1].Candidate.Author == "Alice" {
					t.Fatalf("adjacent Alice cards not spread apart: %v", scoredIDs(got))
				}
			}
		}
		if aliceCount != 3 {
			t.Fatalf("alice count = %d, want 3", aliceCount)
		}
	})
}

func scoredIDs(items []ScoredCandidate) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Candidate.ID
	}
	return out
}
