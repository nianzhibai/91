package recommend

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestClassifyDirectory(t *testing.T) {
	if prof := ClassifyDirectory(nil, 0); !prof.Semantic || prof.TopShare != 1 {
		t.Fatalf("empty directory profile = %+v, want semantic=true topShare=1", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"anime": 4, "scifi": 3, "short": 3}, 10); !prof.Semantic || prof.TopShare != 0.4 {
		t.Fatalf("topShare=0.40 profile = %+v, want semantic=true topShare=0.4", prof)
	}
	// A cohesive series folder where every episode carries 3+ identical tags
	// must stay semantic rather than being diluted by total tag assignments.
	if prof := ClassifyDirectory(map[string]int{"anime": 10, "4k": 10, "series-a": 10}, 10); !prof.Semantic || prof.TopShare != 1 {
		t.Fatalf("multi-tag cohesive folder profile = %+v, want semantic=true topShare=1", prof)
	}
	if prof := ClassifyDirectory(map[string]int{"a": 3, "b": 3, "c": 3, "d": 1}, 10); prof.Semantic {
		t.Fatalf("mixed dump folder profile = %+v, want semantic=false", prof)
	}
	// Multi-tag mixed download folder (10 videos, 2 tags each, max dominant coverage 3/10).
	if prof := ClassifyDirectory(map[string]int{"a": 3, "b": 3, "c": 3, "d": 3, "e": 3, "f": 3, "g": 2}, 10); prof.Semantic {
		t.Fatalf("multi-tag mixed dump folder profile = %+v, want semantic=false", prof)
	}
}

func TestSeriesDetectionAndNaturalNext(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []Candidate{
		{ID: "ep10", FileName: "MySeries_10.mp4", CreatedAt: base},
		{ID: "ep2", FileName: "MySeries_2.mp4", CreatedAt: base},
		{ID: "ep1", FileName: "MySeries_1.mp4", CreatedAt: base},
		{ID: "ep3", FileName: "MySeries_3.mp4", CreatedAt: base},
	}
	if !IsSeries(items) {
		t.Fatal("expected series detection for 4 matching stems")
	}
	if IsSeries(items[:2]) {
		t.Fatal("expected fewer than 3 items not to be detected as a series")
	}
	if stem := SeriesStem("12345.mp4", ""); stem != "" {
		t.Fatalf("numeric-only filename stem = %q, want empty", stem)
	}

	next := NextInSeries(items[1], items, map[string]struct{}{"ep3": {}}, 2)
	if len(next) != 2 || next[0].ID != "ep10" || next[1].ID != "ep1" {
		t.Fatalf("NextInSeries after ep2 (excluding ep3) = %+v, want [ep10, ep1]", candidateIDs(next))
	}
}

func TestSeriesMatchUsesSeriesPrefixNotGenericFileNameStems(t *testing.T) {
	// Unrelated files in different folders share generic stems ("ep", "se",
	// "vid", "第集"); they must not score as the same series.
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

	a := Candidate{ID: "a", FileName: "SSIS-001.mp4", SeriesPrefix: "SSIS"}
	b := Candidate{ID: "b", FileName: "ssis-777.mp4", SeriesPrefix: "ssis"}
	if got := SeriesMatch(a, b); got != 1 {
		t.Fatalf("SeriesMatch(shared prefix) = %v, want 1", got)
	}
}

func TestTagIDFWeightsRareTagsAboveBroadTags(t *testing.T) {
	stats := NormalizeTagStats(TagStats{
		TotalVideos: 1000,
		DocFreq: map[string]int{
			"broad": 500,
			"rare":  5,
		},
	})
	anchor := []string{"broad", "rare"}
	broadOnly := TagSimilarity(anchor, []string{"broad"}, stats)
	rareOnly := TagSimilarity(anchor, []string{"rare"}, stats)
	both := TagSimilarity(anchor, []string{"broad", "rare"}, stats)

	if rareOnly <= broadOnly {
		t.Fatalf("expected rare tag similarity (%v) > broad tag similarity (%v)", rareOnly, broadOnly)
	}
	if both <= rareOnly {
		t.Fatalf("expected matching both tags (%v) > matching rare only (%v)", both, rareOnly)
	}
}

func TestDirectoryRelationDistinguishesSiblingAndSameParent(t *testing.T) {
	anchor := Candidate{ID: "a", DriveID: "d1", ParentID: "p-s1", DirPath: "Anime/Season1"}
	sameParent := Candidate{ID: "b", DriveID: "d1", ParentID: "p-s1", DirPath: "Anime/Season1"}
	sibling := Candidate{ID: "c", DriveID: "d1", ParentID: "p-s2", DirPath: "Anime/Season2"}
	cousin := Candidate{ID: "d", DriveID: "d1", ParentID: "p-ova", DirPath: "Anime/Specials/OVA"}
	otherDrive := Candidate{ID: "e", DriveID: "d2", ParentID: "p-s2", DirPath: "Anime/Season2"}

	if !SameParentDirectory(anchor, sameParent) {
		t.Fatal("expected SameParentDirectory to be true")
	}
	if score := DirectoryRelation(anchor, sameParent); score != 0 {
		t.Fatalf("same-parent directory relation = %v, want 0", score)
	}
	if score := DirectoryRelation(anchor, sibling); score != 1.0 {
		t.Fatalf("sibling directory relation = %v, want 1.0", score)
	}
	if score := DirectoryRelation(anchor, cousin); score != 0.45 {
		t.Fatalf("same-top-tree directory relation = %v, want 0.45", score)
	}
	if score := DirectoryRelation(anchor, otherDrive); score != 0 {
		t.Fatalf("cross-drive directory relation = %v, want 0", score)
	}
}

func TestPickRelatedRanksByIDFAuthorSiblingAndPreservesExploreSlot(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	anchor := Candidate{
		ID:             "anchor",
		Title:          "SSIS-001 Demo",
		Author:         "Alice",
		DriveID:        "d1",
		ParentID:       "dir-s1",
		DirPath:        "Shows/Season1",
		Tags:           []string{"broad", "niche"},
		SeriesPrefix:   "SSIS",
		ThumbnailReady: true,
		PublishedAt:    now,
	}
	stats := TagStats{
		TotalVideos: 1000,
		DocFreq: map[string]int{
			"broad": 600,
			"niche": 4,
		},
	}

	candidates := []Candidate{
		{
			ID: "old-niche-author", Author: "Alice", DriveID: "d1", ParentID: "dir-old",
			Tags: []string{"niche", "broad"}, ThumbnailReady: true,
			PublishedAt: now.AddDate(-2, 0, 0), // old catalog item should still win
		},
		{
			ID: "niche-only", Author: "Bob", DriveID: "d1", ParentID: "dir-b",
			Tags: []string{"niche"}, ThumbnailReady: true,
			PublishedAt: now.AddDate(0, -6, 0),
		},
		{
			ID: "sibling-dir", Author: "Carol", DriveID: "d1", ParentID: "dir-s2",
			DirPath: "Shows/Season2", ThumbnailReady: true,
			PublishedAt: now.AddDate(0, -1, 0),
		},
		{
			ID: "broad-disliked", Author: "Dave", DriveID: "d1", ParentID: "dir-d",
			Tags: []string{"broad"}, Dislikes: 20, ThumbnailReady: true,
			PublishedAt: now,
		},
		{
			ID: "broad-liked", Author: "Eve", DriveID: "d1", ParentID: "dir-e",
			Tags: []string{"broad"}, Likes: 15, ThumbnailReady: true,
			PublishedAt: now,
		},
		{
			ID: "same-parent-episode", Author: "Alice", DriveID: "d1", ParentID: "dir-s1",
			DirPath: "Shows/Season1", Tags: []string{"niche", "broad"}, ThumbnailReady: true,
			PublishedAt: now,
		},
	}
	explore := []Candidate{
		{ID: "explore-1", Author: "X1", DriveID: "d2", ParentID: "ex1", ThumbnailReady: true, PublishedAt: now.AddDate(-1, 0, 0)},
		{ID: "explore-2", Author: "X2", DriveID: "d2", ParentID: "ex2", ThumbnailReady: true, PublishedAt: now.AddDate(-1, 0, 0)},
		{ID: "explore-disliked", Author: "X3", DriveID: "d2", ParentID: "ex3", Dislikes: 10, ThumbnailReady: true, PublishedAt: now},
	}

	got := PickRelated(RelatedRequest{
		Anchor:     anchor,
		Candidates: candidates,
		Explore:    explore,
		TagStats:   stats,
		Now:        now,
		Limit:      6,
	}, rand.New(rand.NewPCG(1, 2)))

	if len(got) != 6 {
		t.Fatalf("picked = %d, want 6", len(got))
	}
	ids := scoredIDs(got)
	if containsID(ids, "anchor") {
		t.Fatalf("picked contains anchor: %v", ids)
	}
	if containsID(ids, "same-parent-episode") {
		t.Fatalf("same-parent video should be deferred behind cross-directory candidates: %v", ids)
	}
	if !containsID(ids, "old-niche-author") || !containsID(ids, "niche-only") {
		t.Fatalf("expected old rare-tag candidates to be selected: %v", ids)
	}
	exploreCount := 0
	for _, item := range got {
		if item.IsExplore {
			exploreCount++
		}
	}
	if exploreCount != 2 {
		t.Fatalf("explore slots = %d, want 2; items=%v", exploreCount, ids)
	}
	if containsID(ids, "explore-disliked") {
		t.Fatalf("heavily disliked video should not take primary explore slot: %v", ids)
	}
}

func TestPickRelatedPrioritizesReadyThumbnailsAndEnforcesDiversityCaps(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	anchor := Candidate{
		ID: "anchor", Author: "Alice", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now,
	}
	candidates := []Candidate{
		{ID: "alice-1", Author: "Alice", DriveID: "d", ParentID: "p1", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "alice-2", Author: "Alice", DriveID: "d", ParentID: "p2", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "alice-3", Author: "Alice", DriveID: "d", ParentID: "p3", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "bob-1", Author: "Bob", DriveID: "d", ParentID: "p4", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "carol-1", Author: "Carol", DriveID: "d", ParentID: "p5", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "dave-1", Author: "Dave", DriveID: "d", ParentID: "p6", Tags: []string{"t1"}, ThumbnailReady: true, PublishedAt: now},
		{ID: "pending-high", Author: "Alice", DriveID: "d", ParentID: "p7", Tags: []string{"t1"}, Likes: 99, ThumbnailReady: false, PublishedAt: now},
	}

	got := PickRelated(RelatedRequest{
		Anchor:     anchor,
		Candidates: candidates,
		Now:        now,
		Limit:      6,
	}, rand.New(rand.NewPCG(3, 4)))

	if len(got) != 6 {
		t.Fatalf("picked = %d, want 6", len(got))
	}
	aliceCount := 0
	for _, item := range got {
		if !item.Candidate.ThumbnailReady {
			t.Fatalf("pending thumbnail %q selected while 6 ready candidates existed", item.Candidate.ID)
		}
		if item.Candidate.Author == "Alice" {
			aliceCount++
		}
	}
	// 5 distinct slots (alice x2 + bob + carol + dave) + 1 fallback alice-3 to fill 6.
	if aliceCount != 3 {
		t.Fatalf("alice count = %d, want 3 when only 6 ready items exist", aliceCount)
	}
	// Verify spreadAdjacent kept non-Alice cards between Alice cards.
	for i := 1; i < len(got); i++ {
		if got[i-1].Candidate.Author == "Alice" && got[i].Candidate.Author == "Alice" {
			t.Fatalf("adjacent Alice cards not spread apart: %v", scoredIDs(got))
		}
	}
}

func candidateIDs(items []Candidate) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.ID
	}
	return out
}

func scoredIDs(items []ScoredCandidate) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.Candidate.ID
	}
	return out
}

func containsID(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}
