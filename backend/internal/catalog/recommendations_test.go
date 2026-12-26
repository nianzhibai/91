package catalog

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func recommendationItemIDs(items []*RecommendationItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && item.Summary != nil {
			ids = append(ids, item.Summary.ID)
		}
	}
	return ids
}

func TestRecallRecommendationsByTagsAndHydrateTags(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	seedTestVideos(t, cat,
		&Video{ID: "current", Tags: []string{"shared", "second"}, ThumbnailURL: "/thumb/current", PublishedAt: now},
		&Video{ID: "shared-ready-new", Tags: []string{"shared"}, ThumbnailURL: "/thumb/srn", PublishedAt: now.Add(-time.Minute)},
		&Video{ID: "second-ready", Tags: []string{"second"}, ThumbnailURL: "/thumb/sr", PublishedAt: now.Add(-2 * time.Minute)},
		&Video{ID: "shared-pending", Tags: []string{"shared"}, PublishedAt: now.Add(-3 * time.Minute)},
		&Video{ID: "unrelated-ready", Tags: []string{"other"}, ThumbnailURL: "/thumb/u", PublishedAt: now.Add(time.Minute)},
		&Video{ID: "hidden-shared", FileID: "hidden-shared", Tags: []string{"shared"}, ThumbnailURL: "/thumb/h", PublishedAt: now.Add(2 * time.Minute)},
	)
	_ = cat.MarkInvalidSizeSources(ctx, "drive", []string{"hidden-shared"})

	ready, err := cat.RecallRecommendationsByTags(ctx, []string{"shared", "SECOND", "shared", ""}, []string{"current", "current", ""}, true, 10, 0, nil, RecallUserFilter{})
	if err != nil || !slices.Equal(recommendationItemIDs(ready), []string{"shared-ready-new", "second-ready"}) {
		t.Fatalf("ready tag recall = %v err=%v", recommendationItemIDs(ready), err)
	}
	if none, err := cat.RecallRecommendationsByTags(ctx, []string{"shared"}, nil, false, 0, 0, nil, RecallUserFilter{}); err != nil || none != nil {
		t.Fatalf("zero limit = %v err=%v", none, err)
	}

	// HydrateRecommendationItemTags chunks >200 IDs and hydrates duplicate pointers sharing an ID.
	const total = 230
	items := make([]*RecommendationItem, 0, total+1)
	for i := range total {
		id := fmt.Sprintf("v-%03d", i)
		seedTestVideos(t, cat, &Video{ID: id, Tags: []string{fmt.Sprintf("tag-%03d", i)}, PublishedAt: now})
		items = append(items, &RecommendationItem{Summary: &VideoSummary{ID: id}})
	}
	dupItem := &RecommendationItem{Summary: &VideoSummary{ID: "v-000"}}
	items = append(items, dupItem)

	if err := cat.HydrateRecommendationItemTags(ctx, items); err != nil {
		t.Fatal(err)
	}
	for i := range total {
		if want := fmt.Sprintf("tag-%03d", i); !slices.Equal(items[i].Tags, []string{want}) {
			t.Fatalf("item %d tags = %v, want [%s]", i, items[i].Tags, want)
		}
	}
	if !slices.Equal(dupItem.Tags, []string{"tag-000"}) {
		t.Fatalf("duplicate item tags = %v, want [tag-000]", dupItem.Tags)
	}
}

func TestRecallRecommendationsHandlesLargeExcludeLists(t *testing.T) {
	t.Parallel()
	if got := recommendationScanLimit(10, 2500, maxRecommendationStreamScanCap); got != 2510 {
		t.Fatalf("stream scan limit = %d, want 2510", got)
	}
	if got := recommendationScanLimit(10, 2500, maxRecommendationSortScanCap); got != maxRecommendationSortScanCap {
		t.Fatalf("sort scan limit = %d, want %d", got, maxRecommendationSortScanCap)
	}

	cat, ctx := openTestCatalog(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const excludedCount, survivingCount = 2100, 5

	tx, err := cat.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO videos (id, drive_id, file_id, title, author, duration_seconds, thumbnail_url, badges, tags, published_at, created_at, updated_at, hidden)
VALUES (?, 'd1', ?, ?, 'AuthorX', 30, '/p/thumb/x', '[]', '[]', ?, ?, ?, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	excludeIDs := make([]string, 0, excludedCount)
	for i := range excludedCount + survivingCount {
		id := fmt.Sprintf("v-%04d", i)
		pubMS := now.Add(-time.Duration(i) * time.Second).UnixMilli()
		if _, err := stmt.ExecContext(ctx, id, id, id, pubMS, pubMS, pubMS); err != nil {
			t.Fatal(err)
		}
		if i < excludedCount {
			excludeIDs = append(excludeIDs, id)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	gotLatest, err := cat.RecallRecommendationsHotAndLatest(ctx, excludeIDs, 0, survivingCount, RecallUserFilter{})
	if err != nil || len(gotLatest) != survivingCount || gotLatest[0].Summary.ID != fmt.Sprintf("v-%04d", excludedCount) {
		t.Fatalf("latest recall = %v err=%v", recommendationItemIDs(gotLatest), err)
	}
	gotAuthor, err := cat.RecallRecommendationsByAuthor(ctx, "AuthorX", excludeIDs, true, survivingCount, rand.New(rand.NewPCG(7, 8)), RecallUserFilter{})
	if err != nil || len(gotAuthor) != survivingCount {
		t.Fatalf("author recall = %v err=%v", recommendationItemIDs(gotAuthor), err)
	}
}

func TestRecallRecommendationsBySiblingDirectoryStartsFromAdjacentDirectories(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	for season := 1; season <= 9; season++ {
		for ep := 1; ep <= 5; ep++ {
			id := fmt.Sprintf("s%02de%02d", season, ep)
			seedTestVideos(t, cat, &Video{
				ID: id, DriveID: "drive-1", FileID: id, ParentID: fmt.Sprintf("dir-s%02d", season),
				AncestorDirNames: []string{"Root", "Shows", fmt.Sprintf("Season%02d", season)},
				ThumbnailURL:     "/thumb/" + id, PublishedAt: now.Add(-time.Duration(season*10+ep) * time.Minute),
			})
		}
	}
	dirsOf := func(items []*RecommendationItem) map[string]int {
		m := map[string]int{}
		for _, it := range items {
			m[it.DirPath]++
		}
		return m
	}

	// Anchored at Season08, limit 16 reaches nearest Seasons 09/07/06/05 — never anchor or distant Season01.
	items, err := cat.RecallRecommendationsBySiblingDirectory(ctx, "drive-1", "dir-s08", "Shows", "Shows/Season08", []string{"s08e01"}, true, 16)
	if err != nil {
		t.Fatal(err)
	}
	dirs := dirsOf(items)
	for _, want := range []string{"Shows/Season07", "Shows/Season09", "Shows/Season06", "Shows/Season05"} {
		if dirs[want] == 0 {
			t.Fatalf("sibling dirs = %v, missing %s", dirs, want)
		}
	}
	if dirs["Shows/Season08"] != 0 || dirs["Shows/Season01"] != 0 {
		t.Fatalf("sibling dirs = %v, unexpected anchor/Season01", dirs)
	}

	// Without anchor, walks forward from Season01..Season03.
	items, err = cat.RecallRecommendationsBySiblingDirectory(ctx, "drive-1", "", "Shows", "", nil, true, 8)
	if err != nil {
		t.Fatal(err)
	}
	if dirs = dirsOf(items); len(dirs) != 3 || dirs["Shows/Season01"] == 0 || dirs["Shows/Season03"] == 0 {
		t.Fatalf("anchorless dirs = %v", dirs)
	}
}

func TestRecallRecommendationsMultiChannelAndOldCatalogReach(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	seedTestVideos(t, cat,
		&Video{ID: "old-rare", DriveID: "drive-1", ParentID: "dir-old", AncestorDirNames: []string{"Root", "Archive", "OldSeason"}, Author: "Alice", Tags: []string{"shared", "rare"}, ThumbnailURL: "/thumb/old", PublishedAt: now.AddDate(-2, 0, 0), CreatedAt: now.AddDate(-2, 0, 0)},
		&Video{ID: "sibling-s2", DriveID: "drive-1", ParentID: "dir-s2", AncestorDirNames: []string{"Root", "Shows", "Season2"}, Author: "Carol", Tags: []string{"other"}, ThumbnailURL: "/thumb/s2", PublishedAt: now.Add(-2 * time.Hour)},
		&Video{ID: "same-s1", DriveID: "drive-1", ParentID: "dir-s1", AncestorDirNames: []string{"Root", "Shows", "Season1"}, Author: "Alice", Tags: []string{"shared"}, ThumbnailURL: "/thumb/s1", PublishedAt: now.Add(-time.Hour)},
	)
	for i := range 60 {
		id := fmt.Sprintf("newer-%02d", i)
		seedTestVideos(t, cat, &Video{ID: id, DriveID: "drive-1", ParentID: fmt.Sprintf("dir-%02d", i), Author: "Other", Tags: []string{"shared"}, ThumbnailURL: "/thumb/" + id, PublishedAt: now.Add(-time.Duration(i+1) * time.Minute)})
	}

	rng := rand.New(rand.NewPCG(7, 11))
	if got, err := cat.RecallRecommendationsByTags(ctx, []string{"rare"}, nil, true, 12, 12, rng, RecallUserFilter{}); err != nil || !slices.Equal(recommendationItemIDs(got), []string{"old-rare"}) {
		t.Fatalf("rare recall = %v err=%v", recommendationItemIDs(got), err)
	}
	if got, err := cat.RecallRecommendationsByAuthor(ctx, "alice", []string{"same-s1"}, true, 10, rng, RecallUserFilter{}); err != nil || !slices.Equal(recommendationItemIDs(got), []string{"old-rare"}) {
		t.Fatalf("author recall = %v err=%v", recommendationItemIDs(got), err)
	}
	if got, err := cat.RecallRecommendationsBySiblingDirectory(ctx, "drive-1", "dir-s1", "Shows", "Shows/Season1", nil, true, 10); err != nil || !slices.Equal(recommendationItemIDs(got), []string{"sibling-s2"}) {
		t.Fatalf("sibling recall = %v err=%v", recommendationItemIDs(got), err)
	}
	reachedOld := false
	for range 40 {
		items, err := cat.RecallRecommendationsRandom(ctx, nil, true, 12, rng)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(recommendationItemIDs(items), "old-rare") {
			reachedOld = true
			break
		}
	}
	if !reachedOld {
		t.Fatal("RecallRecommendationsRandom never reached 2-year-old video")
	}
	if counts, taggedVideos, err := cat.DirectoryTagCounts(ctx, "drive-1", "dir-old"); err != nil || counts["shared"] != 1 || counts["rare"] != 1 || taggedVideos != 1 {
		t.Fatalf("DirectoryTagCounts = %v/%d err=%v", counts, taggedVideos, err)
	}
}
