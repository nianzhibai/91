package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestRecallRecommendationsByTagsBoundsAndCombinesTagFilters(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	videos := []*Video{
		{
			ID: "current", DriveID: "drive", FileID: "current", Title: "Current",
			Tags: []string{"shared", "second"}, ThumbnailURL: "/thumb/current",
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "shared-ready-new", DriveID: "drive", FileID: "shared-ready-new", Title: "Shared ready new",
			Tags: []string{"shared"}, ThumbnailURL: "/thumb/shared-ready-new",
			PublishedAt: now.Add(-time.Minute), CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "second-ready", DriveID: "drive", FileID: "second-ready", Title: "Second ready",
			Tags: []string{"second"}, ThumbnailURL: "/thumb/second-ready",
			PublishedAt: now.Add(-2 * time.Minute), CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "shared-pending", DriveID: "drive", FileID: "shared-pending", Title: "Shared pending",
			Tags:        []string{"shared"},
			PublishedAt: now.Add(-3 * time.Minute), CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "unrelated-ready", DriveID: "drive", FileID: "unrelated-ready", Title: "Unrelated ready",
			Tags: []string{"other"}, ThumbnailURL: "/thumb/unrelated-ready",
			PublishedAt: now.Add(time.Minute), CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "hidden-shared", DriveID: "drive", FileID: "hidden-shared", Title: "Hidden shared",
			Tags: []string{"shared"}, ThumbnailURL: "/thumb/hidden-shared",
			PublishedAt: now.Add(2 * time.Minute), CreatedAt: now, UpdatedAt: now,
		},
	}
	for _, video := range videos {
		if err := cat.UpsertVideo(ctx, video); err != nil {
			t.Fatalf("seed %s: %v", video.ID, err)
		}
	}
	if err := cat.MarkInvalidSizeSources(ctx, "drive", []string{"hidden-shared"}); err != nil {
		t.Fatalf("hide tagged candidate: %v", err)
	}

	ready, err := cat.RecallRecommendationsByTags(
		ctx,
		[]string{"shared", "SECOND", "shared", ""},
		[]string{"current", "current", ""},
		true,
		10,
		0,
		nil,
		RecallUserFilter{},
	)
	if err != nil {
		t.Fatalf("recall ready tag candidates: %v", err)
	}
	if len(ready) != 2 || ready[0].Summary.ID != "shared-ready-new" || ready[1].Summary.ID != "second-ready" {
		t.Fatalf("ready tag candidates = %#v", recommendationItemIDs(ready))
	}

	allTagged, err := cat.RecallRecommendationsByTags(
		ctx,
		[]string{"shared", "second"},
		[]string{"current"},
		false,
		2,
		0,
		nil,
		RecallUserFilter{},
	)
	if err != nil {
		t.Fatalf("recall bounded tag candidates: %v", err)
	}
	if len(allTagged) != 2 || allTagged[0].Summary.ID != "shared-ready-new" || allTagged[1].Summary.ID != "second-ready" {
		t.Fatalf("bounded tag candidates = %#v", recommendationItemIDs(allTagged))
	}

	none, err := cat.RecallRecommendationsByTags(ctx, []string{"shared"}, nil, false, 0, 0, nil, RecallUserFilter{})
	if err != nil {
		t.Fatalf("recall zero candidates: %v", err)
	}
	if none != nil {
		t.Fatalf("zero limit candidates = %#v, want nil", none)
	}
}

func TestHydrateRecommendationItemTagsChunksLargeBatches(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	const total = 230 // spans multiple 200-item SQL IN chunks
	items := make([]*RecommendationItem, 0, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("v-%03d", i)
		tag := fmt.Sprintf("tag-%03d", i)
		if err := cat.UpsertVideo(ctx, &Video{
			ID: id, DriveID: "d", FileID: id, Title: id, Tags: []string{tag},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
		items = append(items, &RecommendationItem{
			Summary: &VideoSummary{ID: id},
		})
	}

	if err := cat.HydrateRecommendationItemTags(ctx, items); err != nil {
		t.Fatalf("HydrateRecommendationItemTags: %v", err)
	}
	for i, item := range items {
		want := fmt.Sprintf("tag-%03d", i)
		if len(item.Tags) != 1 || item.Tags[0] != want {
			t.Fatalf("item %d tags = %v, want [%s]", i, item.Tags, want)
		}
	}
}

func TestHydrateRecommendationItemTagsFillsEveryItemSharingAnID(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	if err := cat.UpsertVideo(ctx, &Video{
		ID: "v", DriveID: "d", FileID: "v", Title: "v", Tags: []string{"projected"},
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed video: %v", err)
	}

	// Two recall channels returning the same video yield distinct items.
	first := &RecommendationItem{Summary: &VideoSummary{ID: "v"}}
	second := &RecommendationItem{Summary: &VideoSummary{ID: "v"}}
	if err := cat.HydrateRecommendationItemTags(ctx, []*RecommendationItem{first, second}); err != nil {
		t.Fatalf("HydrateRecommendationItemTags: %v", err)
	}
	for name, item := range map[string]*RecommendationItem{"first": first, "second": second} {
		if len(item.Tags) != 1 || item.Tags[0] != "projected" {
			t.Fatalf("%s item tags = %v, want [projected]", name, item.Tags)
		}
	}
}

func TestRecommendationRecallQueriesUsePartialIndexes(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	explainSQL := func(query string, args ...any) string {
		rows, err := cat.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatalf("scan explain: %v", err)
			}
			details = append(details, detail)
		}
		return strings.Join(details, " | ")
	}
	explain := func(where []string, args []any) string {
		return explainSQL(latestRecommendationItemsSQL(strings.Join(where, " AND ")), append(args, 10)...)
	}

	// Each rowid bound must read one end of the rowid B-tree, not scan videos.
	if plan := explainSQL(recommendationRowIDBoundsSQL); strings.Contains(plan, "SCAN videos") {
		t.Fatalf("rowid bounds plan scans videos: %s", plan)
	}

	// Exact and broad tag recall lookups must drive from idx_video_tags_tag with no TEMP B-TREE sort.
	userFilter := RecallUserFilter{UserID: 1, ExcludeSeen: true, ExcludeDisliked: true}
	tagSQL, tagArgs := tagRecallExactByIDsSQL([]int64{1, 2}, true, userFilter)
	if plan := explainSQL(tagSQL, tagArgs...); !strings.Contains(plan, "USING INDEX idx_video_tags_tag") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("exact tag recall IDs plan = %s", plan)
	}
	if plan := explainSQL(broadTagRowIDBoundsSQL, int64(1), int64(1)); !strings.Contains(plan, "USING COVERING INDEX idx_video_tags_tag") {
		t.Fatalf("broad tag rowid bounds plan = %s", plan)
	}
	tailSQL, tailFilterArgs := broadTagRecallTailSQL(true, userFilter)
	tailArgs := append(append([]any{int64(1)}, tailFilterArgs...), 96)
	if plan := explainSQL(tailSQL, tailArgs...); !strings.Contains(plan, "USING INDEX idx_video_tags_tag (tag_id=?)") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("broad tag tail plan = %s", plan)
	}
	windowSQL, windowFilterArgs := broadTagRecallWindowSQL(true, false, userFilter)
	windowArgs := append(append([]any{int64(1), int64(100)}, windowFilterArgs...), 48)
	if plan := explainSQL(windowSQL, windowArgs...); !strings.Contains(plan, "USING INDEX idx_video_tags_tag (tag_id=? AND rowid>?)") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("broad tag window plan = %s", plan)
	}

	// Sibling directory skip-scan must advance via idx_videos_canonical_drive_dirpath without sorting.
	if plan := explainSQL(siblingDirectoryNextDirSQL, "drive", "Anime/", "Anime0"); !strings.Contains(plan, "idx_videos_canonical_drive_dirpath") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("sibling next-dir plan = %s", plan)
	}
	if plan := explainSQL(siblingDirectoryPrevDirSQL, "drive", "Anime/", "Anime/Season5"); !strings.Contains(plan, "idx_videos_canonical_drive_dirpath") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("sibling previous-dir plan = %s", plan)
	}

	for _, readyOnly := range []bool{true, false} {
		where, args := authorRecallFilter("Alice", readyOnly)
		if plan := explain(where, args); !strings.Contains(plan, "USING INDEX idx_videos_canonical_author (author=?)") {
			t.Fatalf("author recall (readyOnly=%v) plan = %s", readyOnly, plan)
		}

		where, args = siblingDirectoryExactFilter("drive", "Anime/Season2", "parent", readyOnly)
		if plan := explain(where, args); !strings.Contains(plan, "USING INDEX idx_videos_canonical_drive_dirpath (drive_id=? AND dir_path=?)") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("sibling directory exact recall (readyOnly=%v) plan = %s", readyOnly, plan)
		}
	}
}

func TestRecallAuthorAndHotLatestHandleLargeExcludeListsInGo(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("v-%03d", i)
		if err := cat.UpsertVideo(ctx, &Video{
			ID:           id,
			DriveID:      "drive-1",
			FileID:       id,
			ParentID:     "dir-a",
			Title:        id,
			Author:       "Alice",
			Likes:        30 - i,
			ThumbnailURL: "/p/thumb/" + id,
			PublishedAt:  now.Add(-time.Duration(i) * time.Minute),
			CreatedAt:    now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// Build a huge exclude list (> 1500 entries) covering the top 25 videos plus
	// 1500 synthetic disliked IDs; Go-side streaming filtering must never hit
	// SQL NOT IN parameter limits and must still surface the remaining 5 items.
	excludeIDs := make([]string, 0, 1525)
	for i := 0; i < 25; i++ {
		excludeIDs = append(excludeIDs, fmt.Sprintf("v-%03d", i))
	}
	for i := 0; i < 1500; i++ {
		excludeIDs = append(excludeIDs, fmt.Sprintf("disliked-other-%04d", i))
	}

	rng := rand.New(rand.NewPCG(7, 8))
	authorItems, err := cat.RecallRecommendationsByAuthor(ctx, "Alice", excludeIDs, true, 10, rng, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsByAuthor with 1525 excludes: %v", err)
	}
	if len(authorItems) != 5 {
		t.Fatalf("author items = %v (len=%d), want 5 remaining unexcluded videos", recommendationItemIDs(authorItems), len(authorItems))
	}

	hotLatest, err := cat.RecallRecommendationsHotAndLatest(ctx, excludeIDs, 5, 5, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsHotAndLatest with 1525 excludes: %v", err)
	}
	if len(hotLatest) != 5 {
		t.Fatalf("hot/latest items = %v (len=%d), want 5 remaining unexcluded videos", recommendationItemIDs(hotLatest), len(hotLatest))
	}
	for _, item := range append(authorItems, hotLatest...) {
		if item.Summary.ID < "v-025" {
			t.Fatalf("excluded item leaked into recall: %s", item.Summary.ID)
		}
	}
}

func TestRecallRecommendationsBySiblingDirectoryStartsFromAdjacentDirectories(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	for season := 1; season <= 9; season++ {
		for episode := 1; episode <= 5; episode++ {
			id := fmt.Sprintf("s%02de%02d", season, episode)
			if err := cat.UpsertVideo(ctx, &Video{
				ID: id, DriveID: "drive-1", FileID: id,
				ParentID:         fmt.Sprintf("dir-s%02d", season),
				AncestorDirNames: []string{"Root", "Shows", fmt.Sprintf("Season%02d", season)},
				Title:            id, ThumbnailURL: "/thumb/" + id,
				PublishedAt: now.Add(-time.Duration(season*10+episode) * time.Minute),
				CreatedAt:   now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}
	}

	dirsOf := func(items []*RecommendationItem) map[string]int {
		dirs := map[string]int{}
		for _, item := range items {
			dirs[item.DirPath]++
		}
		return dirs
	}

	// Limit 16 at 4 per directory reaches the four nearest directories:
	// Season09 after Season08, then Season07, Season06 and Season05 once the
	// forward side runs out — never the alphabetically first seasons.
	items, err := cat.RecallRecommendationsBySiblingDirectory(
		ctx, "drive-1", "dir-s08", "Shows", "Shows/Season08", []string{"s08e01"}, true, 16,
	)
	if err != nil {
		t.Fatalf("RecallRecommendationsBySiblingDirectory: %v", err)
	}
	dirs := dirsOf(items)
	for _, want := range []string{"Shows/Season07", "Shows/Season09", "Shows/Season06", "Shows/Season05"} {
		if dirs[want] == 0 {
			t.Fatalf("sibling dirs = %v, want %s", dirs, want)
		}
	}
	if dirs["Shows/Season08"] != 0 || dirs["Shows/Season01"] != 0 {
		t.Fatalf("sibling dirs = %v, want neither the anchor directory nor distant Season01", dirs)
	}

	// Without an anchor directory the scan walks forward from the prefix start:
	// limit 8 at 3 per directory covers Season01 through Season03.
	items, err = cat.RecallRecommendationsBySiblingDirectory(ctx, "drive-1", "", "Shows", "", nil, true, 8)
	if err != nil {
		t.Fatalf("RecallRecommendationsBySiblingDirectory(no anchor): %v", err)
	}
	if dirs := dirsOf(items); len(dirs) != 3 || dirs["Shows/Season01"] == 0 || dirs["Shows/Season02"] == 0 || dirs["Shows/Season03"] == 0 {
		t.Fatalf("anchorless sibling dirs = %v, want Season01 through Season03", dirs)
	}
}

func TestRecallRecommendationsMultiChannelAndOldCatalogReach(t *testing.T) {
	ctx := context.Background()
	cat, err := Open(t.TempDir() + "/catalog.db")
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Seed an older back-catalog video beyond the latest 60 items, plus 60 newer items.
	oldTagged := &Video{
		ID:               "old-rare-match",
		DriveID:          "drive-1",
		FileID:           "old-rare-match",
		ParentID:         "dir-old",
		AncestorDirNames: []string{"Root", "Archive", "OldSeason"},
		Title:            "Old rare match",
		Author:           "Alice",
		Tags:             []string{"shared", "rare"},
		ThumbnailURL:     "/thumb/old-rare-match",
		PublishedAt:      now.AddDate(-2, 0, 0),
		CreatedAt:        now.AddDate(-2, 0, 0),
		UpdatedAt:        now,
	}
	if err := cat.UpsertVideo(ctx, oldTagged); err != nil {
		t.Fatalf("seed old tagged: %v", err)
	}

	sibling := &Video{
		ID:               "sibling-season2",
		DriveID:          "drive-1",
		FileID:           "sibling-season2",
		ParentID:         "dir-s2",
		AncestorDirNames: []string{"Root", "Shows", "Season2"},
		Title:            "Season 2 Ep 1",
		Author:           "Carol",
		Tags:             []string{"other"},
		ThumbnailURL:     "/thumb/sibling-season2",
		PublishedAt:      now.Add(-2 * time.Hour),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	sameDir := &Video{
		ID:               "same-dir-season1",
		DriveID:          "drive-1",
		FileID:           "same-dir-season1",
		ParentID:         "dir-s1",
		AncestorDirNames: []string{"Root", "Shows", "Season1"},
		Title:            "Season 1 Ep 2",
		Author:           "Alice",
		Tags:             []string{"shared"},
		ThumbnailURL:     "/thumb/same-dir-season1",
		PublishedAt:      now.Add(-time.Hour),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	for _, v := range []*Video{sibling, sameDir} {
		if err := cat.UpsertVideo(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("newer-%02d", i)
		if err := cat.UpsertVideo(ctx, &Video{
			ID:           id,
			DriveID:      "drive-1",
			FileID:       id,
			ParentID:     fmt.Sprintf("dir-%02d", i),
			Title:        "Newer " + id,
			Author:       "OtherAuthor",
			Tags:         []string{"shared"},
			ThumbnailURL: "/thumb/" + id,
			PublishedAt:  now.Add(-time.Duration(i+1) * time.Minute),
			CreatedAt:    now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	rng := rand.New(rand.NewPCG(7, 11))

	// 1) Rare tag recall finds the 2-year-old video immediately.
	rareItems, err := cat.RecallRecommendationsByTags(ctx, []string{"rare"}, nil, true, 12, 12, rng, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsByTags(rare): %v", err)
	}
	if len(rareItems) != 1 || rareItems[0].Summary.ID != "old-rare-match" {
		t.Fatalf("rare recall = %v, want [old-rare-match]", recommendationItemIDs(rareItems))
	}

	// 2) Author recall finds Alice's old and new videos (case-insensitive).
	authorItems, err := cat.RecallRecommendationsByAuthor(ctx, "alice", []string{"same-dir-season1"}, true, 10, rng, RecallUserFilter{})
	if err != nil {
		t.Fatalf("RecallRecommendationsByAuthor: %v", err)
	}
	if len(authorItems) != 1 || authorItems[0].Summary.ID != "old-rare-match" {
		t.Fatalf("author recall = %v, want [old-rare-match]", recommendationItemIDs(authorItems))
	}

	// 3) Sibling directory recall finds Shows/Season2 while excluding Shows/Season1 (same parent_id / dir_path).
	siblingItems, err := cat.RecallRecommendationsBySiblingDirectory(
		ctx, "drive-1", "dir-s1", "Shows", "Shows/Season1", nil, true, 10,
	)
	if err != nil {
		t.Fatalf("RecallRecommendationsBySiblingDirectory: %v", err)
	}
	if len(siblingItems) != 1 || siblingItems[0].Summary.ID != "sibling-season2" {
		t.Fatalf("sibling recall = %v, want [sibling-season2]", recommendationItemIDs(siblingItems))
	}

	// 4) Random recall samples across rowids and reaches old back-catalog items over repeated draws.
	seenRandom := map[string]struct{}{}
	for attempt := 0; attempt < 40; attempt++ {
		randomItems, err := cat.RecallRecommendationsRandom(ctx, nil, true, 12, rng)
		if err != nil {
			t.Fatalf("RecallRecommendationsRandom: %v", err)
		}
		for _, item := range randomItems {
			seenRandom[item.Summary.ID] = struct{}{}
		}
		if _, ok := seenRandom["old-rare-match"]; ok {
			break
		}
	}
	if _, ok := seenRandom["old-rare-match"]; !ok {
		t.Fatalf("RecallRecommendationsRandom never reached old back-catalog item (seenCount=%d)", len(seenRandom))
	}

	// 5) DirectoryTagCounts aggregates visible tag frequencies and distinct tagged video count for directory profiling.
	counts, taggedVideos, err := cat.DirectoryTagCounts(ctx, "drive-1", "dir-old")
	if err != nil {
		t.Fatalf("DirectoryTagCounts: %v", err)
	}
	if counts["shared"] != 1 || counts["rare"] != 1 || taggedVideos != 1 {
		t.Fatalf("DirectoryTagCounts = (%#v, %d), want (shared=1 rare=1, taggedVideos=1)", counts, taggedVideos)
	}
}

func recommendationItemIDs(items []*RecommendationItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && item.Summary != nil {
			ids = append(ids, item.Summary.ID)
		}
	}
	return ids
}
