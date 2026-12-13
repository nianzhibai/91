package recommend

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestUserProfileScoring(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("positive only and never penalizes topics", func(t *testing.T) {
		videos := map[string]Candidate{
			"liked":    {ID: "liked", Author: "Alice", DriveID: "d", ParentID: "p1", Tags: []string{"anime", "scifi"}},
			"skipped":  {ID: "skipped", Author: "Alice", DriveID: "d", ParentID: "p1", Tags: []string{"anime"}},
			"disliked": {ID: "disliked", Author: "Alice", DriveID: "d", ParentID: "p1", Tags: []string{"anime"}},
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
			t.Fatalf("expected positive affinity: tags=%v authors=%v", profile.TagWeights, profile.AuthorWeights)
		}
		if _, ok := profile.DislikedIDs["disliked"]; !ok {
			t.Fatal("disliked video missing from suppression set")
		}
		skipOnly := BuildUserProfile(UserSignalSnapshot{
			Events:    []WatchEvent{{VideoID: "skipped", Kind: WatchEventSkip, CreatedAt: now}},
			Reactions: []ReactionEvent{{VideoID: "disliked", Disliked: true, UpdatedAt: now}},
			Videos:    videos,
		}, now)
		if skipOnly.HasPositiveSignals() {
			t.Fatalf("skip/dislike-only snapshot should have no topic weights: %+v", skipOnly)
		}
	})

	t.Run("detail events do not consume shorts boost budget", func(t *testing.T) {
		videos := map[string]Candidate{
			"detail-v": {ID: "detail-v", Tags: []string{"longform"}},
			"shorts-v": {ID: "shorts-v", Tags: []string{"shortform"}},
		}
		events := make([]WatchEvent, 0, 13)
		for range 12 {
			events = append(events, WatchEvent{
				VideoID: "detail-v", Source: WatchEventSourceDetail,
				Kind: WatchEventComplete, LoopCount: 3, CreatedAt: now,
			})
		}
		events = append(events, WatchEvent{
			VideoID: "shorts-v", Source: WatchEventSourceShorts,
			Kind: WatchEventComplete, CreatedAt: now,
		})
		profile := BuildUserProfile(UserSignalSnapshot{Events: events, Videos: videos}, now)
		if got, want := profile.TagWeights["longform"], 12*detailCompleteWeight; math.Abs(got-want) > 1e-9 {
			t.Fatalf("detail tag weight = %v, want %v", got, want)
		}
		if got, want := profile.TagWeights["shortform"], shortsCompleteWeight*shortsShortTermBoost; math.Abs(got-want) > 1e-9 {
			t.Fatalf("shorts tag weight = %v, want %v", got, want)
		}
	})

	t.Run("top tags ranked by IDF-weighted interest", func(t *testing.T) {
		profile := UserProfile{TagWeights: map[string]float64{"broad": 10, "niche": 4}}
		stats := TagStats{TotalVideos: 1000, DocFreq: map[string]int{"Broad": 600, "niche": 4}}
		if got := profile.TopTags(2, stats); !slices.Equal(got, []string{"niche", "broad"}) {
			t.Fatalf("TopTags(2) = %v, want [niche broad]", got)
		}
	})
}

func TestPickShortsBatch(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("cold start preserves order and soft cooldown relaxes", func(t *testing.T) {
		explore := []Candidate{
			{ID: "e1", PublishedAt: now}, {ID: "e2", PublishedAt: now}, {ID: "e3", PublishedAt: now},
			{ID: "e4", PublishedAt: now}, {ID: "e5", PublishedAt: now},
		}
		got := PickShortsBatch(ShortsBatchRequest{Explore: explore, Now: now, Limit: 5}, rand.New(rand.NewPCG(1, 2)))
		if ids := scoredIDs(got); !slices.Equal(ids, []string{"e1", "e2", "e3", "e4", "e5"}) {
			t.Fatalf("cold-start order = %v", ids)
		}

		relaxed := PickShortsBatch(ShortsBatchRequest{
			Explore:      []Candidate{{ID: "tail-1", PublishedAt: now}, {ID: "fresh-1", PublishedAt: now}, {ID: "fresh-2", PublishedAt: now}},
			SoftCooldown: map[string]struct{}{"tail-1": {}},
			Now:          now,
			Limit:        3,
		}, rand.New(rand.NewPCG(1, 2)))
		if ids := scoredIDs(relaxed); !slices.Equal(ids, []string{"fresh-1", "fresh-2", "tail-1"}) {
			t.Fatalf("soft cooldown order = %v", ids)
		}
	})

	t.Run("series continuation hard dir cap and explore slot", func(t *testing.T) {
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
			Events:    []WatchEvent{{VideoID: "ep1", Kind: WatchEventComplete, CreatedAt: now.Add(-time.Minute)}},
			Reactions: []ReactionEvent{{VideoID: "disliked-item", Disliked: true, UpdatedAt: now}},
			Videos:    map[string]Candidate{"ep1": after},
		}, now)
		candidates := append(slices.Clone(peers),
			Candidate{ID: "disliked-item", DriveID: "d1", ParentID: "other-1", Author: "DirectorA", Tags: []string{"show"}, Likes: 100, PublishedAt: now},
			Candidate{ID: "other-tag-1", DriveID: "d1", ParentID: "other-2", Author: "AuthorB", Tags: []string{"show"}, PublishedAt: now},
			Candidate{ID: "other-tag-2", DriveID: "d1", ParentID: "other-3", Author: "AuthorC", Tags: []string{"show"}, PublishedAt: now},
		)
		explore := []Candidate{
			{ID: "old-explore-1", DriveID: "d2", ParentID: "ex-1", Author: "AuthorX", Tags: []string{"vintage"}, PublishedAt: now.AddDate(-3, 0, 0)},
			{ID: "old-explore-2", DriveID: "d2", ParentID: "ex-2", Author: "AuthorY", Tags: []string{"vintage"}, PublishedAt: now.AddDate(-3, 0, 0)},
		}

		got := PickShortsBatch(ShortsBatchRequest{
			Profile: profile, After: &after,
			AfterDirProfile: DirProfile{Semantic: true, TopShare: 1.0, Series: true},
			AfterDirPeers:   peers, Candidates: candidates, Explore: explore,
			TagStats: TagStats{TotalVideos: 1000, DocFreq: map[string]int{"show": 10, "vintage": 50}},
			Now:      now, Limit: 5,
		}, rand.New(rand.NewPCG(5, 6)))

		ids := scoredIDs(got)
		if len(ids) != 5 || slices.Contains(ids, "disliked-item") {
			t.Fatalf("unexpected picked batch: %v", ids)
		}
		if ids[0] != "ep2" || ids[1] != "ep3" || got[2].Candidate.ParentID == "series-dir" {
			t.Fatalf("series continuation ordering violated: %v", ids)
		}
		sameDir, exploreCount := 0, 0
		for _, item := range got {
			if item.Candidate.ParentID == "series-dir" {
				sameDir++
			}
			if item.IsExplore {
				exploreCount++
			}
		}
		if sameDir > 2 || exploreCount < 1 {
			t.Fatalf("diversity/explore violated: sameDir=%d explore=%d ids=%v", sameDir, exploreCount, ids)
		}
	})
}
