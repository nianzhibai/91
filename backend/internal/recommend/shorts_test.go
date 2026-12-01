package recommend

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestBuildUserProfileIsPositiveOnlyAndNeverPenalizesTopicsOnSkipOrDislike(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	videos := map[string]Candidate{
		"liked": {
			ID: "liked", Author: "Alice", DriveID: "d", ParentID: "p1",
			Tags: []string{"anime", "scifi"},
		},
		"skipped": {
			ID: "skipped", Author: "Alice", DriveID: "d", ParentID: "p1",
			Tags: []string{"anime"},
		},
		"disliked": {
			ID: "disliked", Author: "Alice", DriveID: "d", ParentID: "p1",
			Tags: []string{"anime"},
		},
	}

	profile := BuildUserProfile(UserSignalSnapshot{
		Events: []WatchEvent{
			{VideoID: "skipped", Kind: WatchEventSkip, CreatedAt: now.Add(-time.Hour)},
			{VideoID: "liked", Kind: WatchEventComplete, LoopCount: 2, CreatedAt: now.Add(-2 * time.Hour)},
		},
		Reactions: []ReactionEvent{
			{VideoID: "liked", Liked: true, UpdatedAt: now.Add(-time.Hour)},
			{VideoID: "disliked", Disliked: true, UpdatedAt: now.Add(-30 * time.Minute)},
		},
		Videos: videos,
	}, now)

	if profile.TagWeights["anime"] <= 0 || profile.AuthorWeights["alice"] <= 0 {
		t.Fatalf("expected positive tag and author affinity: tags=%v authors=%v", profile.TagWeights, profile.AuthorWeights)
	}
	if _, ok := profile.RecentWatched["skipped"]; !ok {
		t.Fatal("skipped video should still enter recent cooldown set")
	}
	if _, ok := profile.DislikedIDs["disliked"]; !ok {
		t.Fatal("disliked video should enter individual suppression set")
	}

	// Verify skipping/disliking alone produces zero negative topic weights.
	skipOnly := BuildUserProfile(UserSignalSnapshot{
		Events: []WatchEvent{
			{VideoID: "skipped", Kind: WatchEventSkip, CreatedAt: now},
		},
		Reactions: []ReactionEvent{
			{VideoID: "disliked", Disliked: true, UpdatedAt: now},
		},
		Videos: videos,
	}, now)
	if skipOnly.HasPositiveSignals() {
		t.Fatalf("skip/dislike-only snapshot should have no topic weights: %+v", skipOnly)
	}
}

func TestUserProfileTopTagsRanksByIDFWeightedInterest(t *testing.T) {
	profile := UserProfile{TagWeights: map[string]float64{"broad": 10, "niche": 4}}
	stats := TagStats{TotalVideos: 1000, DocFreq: map[string]int{"Broad": 600, "niche": 4}}

	// Raw weight favors "broad", but 4 x IDF(niche) outweighs 10 x IDF(broad).
	if got := profile.TopTags(1, stats); len(got) != 1 || got[0] != "niche" {
		t.Fatalf("TopTags(1) = %v, want [niche]", got)
	}
	if got := profile.TopTags(2, stats); len(got) != 2 || got[0] != "niche" || got[1] != "broad" {
		t.Fatalf("TopTags(2) = %v, want [niche broad]", got)
	}
}

func TestPickShortsBatchColdStartPreservesSFB1Order(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	explore := []Candidate{
		{ID: "e1", PublishedAt: now},
		{ID: "e2", PublishedAt: now},
		{ID: "e3", PublishedAt: now},
		{ID: "e4", PublishedAt: now},
		{ID: "e5", PublishedAt: now},
	}
	got := PickShortsBatch(ShortsBatchRequest{
		Explore: explore,
		Now:     now,
		Limit:   5,
	}, rand.New(rand.NewPCG(1, 2)))

	ids := scoredIDs(got)
	want := []string{"e1", "e2", "e3", "e4", "e5"}
	for i := range want {
		if len(ids) <= i || ids[i] != want[i] {
			t.Fatalf("cold-start order = %v, want %v", ids, want)
		}
	}
}

func TestPickShortsBatchSeriesContinuationHardDirCapAndExploreSlot(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	after := Candidate{
		ID: "ep1", DriveID: "d1", ParentID: "series-dir",
		FileName: "Show_1.mp4", Author: "DirectorA", Tags: []string{"show"},
		PublishedAt: now, CreatedAt: now,
	}
	peers := []Candidate{
		{ID: "ep2", DriveID: "d1", ParentID: "series-dir", FileName: "Show_2.mp4", Author: "DirectorA", Tags: []string{"show"}, PublishedAt: now, CreatedAt: now},
		{ID: "ep3", DriveID: "d1", ParentID: "series-dir", FileName: "Show_3.mp4", Author: "DirectorA", Tags: []string{"show"}, PublishedAt: now, CreatedAt: now},
		{ID: "ep4", DriveID: "d1", ParentID: "series-dir", FileName: "Show_4.mp4", Author: "DirectorA", Tags: []string{"show"}, PublishedAt: now, CreatedAt: now},
		{ID: "ep5", DriveID: "d1", ParentID: "series-dir", FileName: "Show_5.mp4", Author: "DirectorA", Tags: []string{"show"}, PublishedAt: now, CreatedAt: now},
	}

	profile := BuildUserProfile(UserSignalSnapshot{
		Events: []WatchEvent{
			{VideoID: "ep1", Kind: WatchEventComplete, CreatedAt: now.Add(-time.Minute)},
		},
		Reactions: []ReactionEvent{
			{VideoID: "disliked-item", Disliked: true, UpdatedAt: now},
		},
		Videos: map[string]Candidate{"ep1": after},
	}, now)

	candidates := append([]Candidate(nil), peers...)
	candidates = append(candidates,
		Candidate{ID: "disliked-item", DriveID: "d1", ParentID: "other-1", Author: "DirectorA", Tags: []string{"show"}, Likes: 100, PublishedAt: now},
		Candidate{ID: "other-tag-1", DriveID: "d1", ParentID: "other-2", Author: "AuthorB", Tags: []string{"show"}, PublishedAt: now},
		Candidate{ID: "other-tag-2", DriveID: "d1", ParentID: "other-3", Author: "AuthorC", Tags: []string{"show"}, PublishedAt: now},
	)
	explore := []Candidate{
		{ID: "old-explore-1", DriveID: "d2", ParentID: "ex-1", Author: "AuthorX", Tags: []string{"vintage"}, PublishedAt: now.AddDate(-3, 0, 0)},
		{ID: "old-explore-2", DriveID: "d2", ParentID: "ex-2", Author: "AuthorY", Tags: []string{"vintage"}, PublishedAt: now.AddDate(-3, 0, 0)},
	}

	got := PickShortsBatch(ShortsBatchRequest{
		Profile:         profile,
		After:           &after,
		AfterDirProfile: DirProfile{Semantic: true, TopShare: 1.0, Series: true},
		AfterDirPeers:   peers,
		Candidates:      candidates,
		Explore:         explore,
		TagStats:        TagStats{TotalVideos: 1000, DocFreq: map[string]int{"show": 10, "vintage": 50}},
		Now:             now,
		Limit:           5,
	}, rand.New(rand.NewPCG(5, 6)))

	ids := scoredIDs(got)
	if len(ids) != 5 {
		t.Fatalf("picked = %v, want 5", ids)
	}
	if containsID(ids, "disliked-item") {
		t.Fatalf("individually disliked video must be suppressed: %v", ids)
	}
	if !containsID(ids, "ep2") || !containsID(ids, "ep3") {
		t.Fatalf("expected natural next episodes ep2 & ep3 in batch: %v", ids)
	}
	if ids[0] != "ep2" || ids[1] != "ep3" {
		t.Fatalf("series continuation prefix must remain contiguous in natural order: %v", ids)
	}
	if got[2].Candidate.ParentID == "series-dir" {
		t.Fatalf("item immediately after series prefix should leave the series directory: %v", ids)
	}

	sameDirCount := 0
	exploreCount := 0
	for _, item := range got {
		if item.Candidate.ParentID == "series-dir" {
			sameDirCount++
		}
		if item.IsExplore {
			exploreCount++
		}
	}
	if sameDirCount > 2 {
		t.Fatalf("same-directory hard cap violated: count=%d items=%v", sameDirCount, ids)
	}
	if exploreCount < 1 {
		t.Fatalf("expected at least 1 reserved explore slot: items=%v", ids)
	}
}
