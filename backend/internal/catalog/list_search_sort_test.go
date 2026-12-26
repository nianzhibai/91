package catalog

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestListVideosKeywordDirectoryMultiTermAndWildcards(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "trip", FileName: "片段.mp4", Title: "海边剪辑", Author: "alice", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"}},
		&Video{ID: "trip-other", FileName: "vlog.mp4", Title: "2025日本旅行", Author: "bob"},
		&Video{ID: "legacy", FileName: "clip.mp4", Title: "legacy", DirName: "旧目录"},
		&Video{ID: "exact-name", FileName: "www.98T.la@sone-089-4k.mp4", Title: "www.98T.la@sone-089", Author: "4k"},
		&Video{ID: "underscore", FileName: "sone_089.mp4", Title: "underscore"},
		&Video{ID: "dash", FileName: "sone-089.mp4", Title: "dash"},
		&Video{ID: "percent", FileName: "100%.mp4", Title: "percent"},
		&Video{ID: "digits", FileName: "1000.mp4", Title: "digits"},
		&Video{ID: "backslash", FileName: `a\b.mp4`, Title: "backslash"},
	)

	assertMatch := func(keyword, sort string, matchDir bool, want ...string) {
		t.Helper()
		ids, err := cat.ListVideoIDs(ctx, ListParams{Keyword: keyword, MatchDirectory: matchDir, Sort: sort}, 0)
		if err != nil {
			t.Fatalf("list %q (sort=%s matchDir=%v): %v", keyword, sort, matchDir, err)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("keyword %q (sort=%s matchDir=%v) = %v, want %v", keyword, sort, matchDir, ids, want)
		}
	}

	// Filename match & default directory exclusion.
	assertMatch("www.98T.la@sone-089-4k.mp4", SortHot, false, "exact-name")
	assertMatch("旅行/2025/片段", SortHot, false)
	assertMatch("旅行/2025/片段", SortHot, true, "trip")
	assertMatch("旧目录/clip", SortHot, true, "legacy")
	assertMatch("片库", SortHot, true) // scan root name never matches

	// Multi-term search with and without MatchDirectory.
	assertMatch("旅行 2025", SortRelevance, true, "trip-other", "trip")
	assertMatch("旅行 2025", SortRelevance, false, "trip-other")
	assertMatch("  alice   片段 ", SortRelevance, false, "trip")

	// Updating directory metadata refreshes searchable dir_path.
	if err := cat.UpdateVideoMeta(ctx, "trip", VideoMetaPatch{
		DirName: "2026", DirNameSet: true,
		AncestorDirNames: []string{"片库", "出差", "2026"}, AncestorDirNamesSet: true,
	}); err != nil {
		t.Fatal(err)
	}
	assertMatch("旅行", SortHot, true, "trip-other")
	assertMatch("出差/2026", SortHot, true, "trip")

	// SQL LIKE wildcards (_, %, \) match literally in both hot and relevance sort.
	for keyword, want := range map[string]string{
		"_":        "underscore",
		"sone_089": "underscore",
		"100%":     "percent",
		`\`:        "backslash",
	} {
		assertMatch(keyword, SortHot, false, want)
		assertMatch(keyword, SortRelevance, false, want)
	}
}

func TestRelevanceSearchOrderRanksNamesThenGroupsDirectories(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	now := time.Now()
	seed := func(id, fileName, parentID string, likes int, dirs ...string) {
		t.Helper()
		v := &Video{
			ID: id, FileID: id, FileName: fileName, Title: strings.TrimSuffix(fileName, ".mp4"),
			ParentID: parentID, Likes: likes, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		if len(dirs) > 0 {
			v.DirName = dirs[len(dirs)-1]
			v.AncestorDirNames = append([]string{"片库"}, dirs...)
		}
		seedTestVideos(t, cat, v)
	}
	seed("exact", "大三.mp4", "", 1)
	seed("exact-in-dir", "大三.mp4", "junior", 0, "大三")
	seed("partial-hot", "大三上学期.mp4", "", 9)
	seed("partial", "大三下学期.mp4", "", 5)
	seed("ep10", "第10集.mp4", "junior", 100, "大三")
	seed("ep2", "第2集.mp4", "junior", 0, "大三")
	seed("titled", "大三开学.mp4", "junior", 0, "大三")
	seed("finals", "a.mp4", "finals", 0, "大三", "期末")
	seed("nested", "z.mp4", "college", 10, "大学", "大三")
	seed("ancestor-only", "c.mp4", "old-sub", 500, "00_归档", "大三", "备份")
	seed("partial-dir", "b.mp4", "archive-partial", 999, "01_旧归档", "大三合集")
	seed("name-in-partial-dir", "大三花絮.mp4", "archive-partial", 0, "01_旧归档", "大三合集")
	seed("unrelated", "其他.mp4", "", 50)

	want := []string{
		"exact", "exact-in-dir",
		"partial-hot", "partial", "name-in-partial-dir",
		"titled", "ep2", "ep10", "finals",
		"nested", "ancestor-only", "partial-dir",
	}
	if ids, err := cat.ListVideoIDs(ctx, ListParams{Keyword: "大三", MatchDirectory: true, Sort: SortRelevance}, 0); err != nil || !slices.Equal(ids, want) {
		t.Fatalf("relevance ids = %v err=%v, want %v", ids, err, want)
	}

	wantNameOnly := []string{"exact", "exact-in-dir", "partial-hot", "partial", "name-in-partial-dir", "titled"}
	if ids, err := cat.ListVideoIDs(ctx, ListParams{Keyword: "大三", Sort: SortRelevance}, 0); err != nil || !slices.Equal(ids, wantNameOnly) {
		t.Fatalf("name-only ids = %v err=%v, want %v", ids, err, wantNameOnly)
	}

	// Searching with extension still triggers exact name ranking, and pagination slices correctly.
	seed("ext-partial", "新版大三.mp4", "", 99)
	if ids, err := cat.ListVideoIDs(ctx, ListParams{Keyword: "大三.mp4", MatchDirectory: true, Sort: SortRelevance}, 0); err != nil || !slices.Equal(ids, []string{"exact", "exact-in-dir", "ext-partial"}) {
		t.Fatalf("ext ids = %v err=%v", ids, err)
	}
	items, total, err := cat.ListVideos(ctx, ListParams{Keyword: "大三", MatchDirectory: true, Sort: SortRelevance, Page: 2, PageSize: 3})
	if err != nil || total != 13 || len(items) != 3 || items[0].ID != "partial-hot" || items[2].ID != "name-in-partial-dir" {
		t.Fatalf("page 2 = %v total=%d err=%v", items, total, err)
	}

	// Without a keyword, SortRelevance falls back to SortHot.
	hot, _ := cat.ListVideoIDs(ctx, ListParams{Sort: SortHot}, 0)
	fallback, _ := cat.ListVideoIDs(ctx, ListParams{Sort: SortRelevance}, 0)
	if !slices.Equal(fallback, hot) {
		t.Fatalf("empty keyword relevance = %v, want hot %v", fallback, hot)
	}
}

func TestListVideosFiltersAndSortOrders(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	localDate := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 12, 0, 0, 0, time.Local) }

	seedTestVideos(t, cat,
		&Video{ID: "scriptcrawler-crawler-a-source-1", DriveID: "cloud-a", DurationSeconds: 5 * 60, ThumbnailURL: "/p/thumb/a", CreatedAt: localDate(time.July, 10), PublishedAt: localDate(time.June, 1)},
		&Video{ID: "scriptcrawler-crawler-b-source-2", DriveID: "cloud-a", DurationSeconds: 15 * 60, CreatedAt: localDate(time.July, 15), PublishedAt: localDate(time.June, 15)},
		&Video{ID: "manual-video", DriveID: "cloud-b", DurationSeconds: 0, CreatedAt: localDate(time.July, 20), PublishedAt: localDate(time.July, 1)},
	)
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "source-1", "imported", "scriptcrawler-crawler-a-source-1", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "dup", "duplicate", "manual-video", "", 0); err != nil {
		t.Fatal(err)
	}

	assertFilter := func(name string, p ListParams, want ...string) {
		t.Helper()
		p.Page, p.PageSize = 1, 20
		items, total, err := cat.ListVideos(ctx, p)
		if err != nil || total != len(want) {
			t.Fatalf("%s: total=%d err=%v, want %d", name, total, err, len(want))
		}
		got := make([]string, len(items))
		for i, item := range items {
			got[i] = item.ID
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: got %v, want %v", name, got, want)
		}
	}
	assertFilter("drive", ListParams{DriveID: "cloud-a"}, "scriptcrawler-crawler-a-source-1", "scriptcrawler-crawler-b-source-2")
	assertFilter("crawler", ListParams{CrawlerID: "crawler-a"}, "scriptcrawler-crawler-a-source-1")
	assertFilter("created range", ListParams{CreatedAtFrom: time.Date(2026, time.July, 15, 0, 0, 0, 0, time.Local).UnixMilli(), CreatedAtBefore: time.Date(2026, time.July, 20, 0, 0, 0, 0, time.Local).UnixMilli()}, "scriptcrawler-crawler-b-source-2")
	assertFilter("duration range", ListParams{DurationSecondsMin: 10 * 60, DurationSecondsMax: 20 * 60}, "scriptcrawler-crawler-b-source-2")
	assertFilter("duration max excludes unknown", ListParams{DurationSecondsMax: 20 * 60}, "scriptcrawler-crawler-a-source-1", "scriptcrawler-crawler-b-source-2")
	assertFilter("thumbnail ready", ListParams{ThumbnailReadyOnly: true}, "scriptcrawler-crawler-a-source-1")

	// IncrementView records LastViewedAt; SetUserReaction records and clears LastLikedAt.
	uid, err := cat.CreateUser(ctx, "viewer", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.IncrementView(ctx, "manual-video"); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, cat, "manual-video"); v.Views != 1 || v.LastViewedAt.IsZero() {
		t.Fatalf("after IncrementView: views=%d lastViewedAt=%v", v.Views, v.LastViewedAt)
	}
	if _, err := cat.SetUserReaction(ctx, uid, "manual-video", VideoReactionLike); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, cat, "manual-video"); v.Likes != 1 || v.LastLikedAt.IsZero() {
		t.Fatalf("after like: likes=%d lastLikedAt=%v", v.Likes, v.LastLikedAt)
	}
	if _, err := cat.ClearUserLike(ctx, uid, "manual-video"); err != nil {
		t.Fatal(err)
	}
	if v := loadStoredVideo(t, cat, "manual-video"); v.Likes != 0 || !v.LastLikedAt.IsZero() {
		t.Fatalf("after clear like: likes=%d lastLikedAt=%v", v.Likes, v.LastLikedAt)
	}

	// Hot sort orders by likes DESC, last_liked_at DESC, published_at DESC; recent sort by last_viewed_at DESC.
	now := time.Now()
	if _, err := cat.db.ExecContext(ctx, `UPDATE videos SET
		likes = CASE id WHEN 'manual-video' THEN 3 ELSE 2 END,
		last_liked_at = CASE id WHEN 'scriptcrawler-crawler-a-source-1' THEN ? WHEN 'scriptcrawler-crawler-b-source-2' THEN ? ELSE 0 END,
		last_viewed_at = CASE id WHEN 'scriptcrawler-crawler-b-source-2' THEN ? WHEN 'scriptcrawler-crawler-a-source-1' THEN ? ELSE 0 END`,
		now.Add(2*time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli(),
		now.Add(time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	hotIDs, err := cat.ListVideoIDs(ctx, ListParams{Sort: SortHot}, 0)
	if err != nil || !slices.Equal(hotIDs, []string{"manual-video", "scriptcrawler-crawler-a-source-1", "scriptcrawler-crawler-b-source-2"}) {
		t.Fatalf("hot order = %v err=%v", hotIDs, err)
	}
	recentIDs, err := cat.ListVideoIDs(ctx, ListParams{Sort: SortRecent}, 0)
	if err != nil || !slices.Equal(recentIDs, []string{"scriptcrawler-crawler-b-source-2", "scriptcrawler-crawler-a-source-1", "manual-video"}) {
		t.Fatalf("recent order = %v err=%v", recentIDs, err)
	}
}

func TestListVisibleVideosByDirectoryAndNaturalOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		left, right string
		want        int
	}{
		{"episode 2", "episode 10", -1},
		{"episode 02", "episode 2", 1},
		{"Episode 10", "episode 10", 0},
		{"part 12a", "part 12b", -1},
	} {
		got := naturalCompare(tc.left, tc.right)
		if got < 0 {
			got = -1
		} else if got > 0 {
			got = 1
		}
		if got != tc.want {
			t.Fatalf("naturalCompare(%q, %q) = %d, want %d", tc.left, tc.right, got, tc.want)
		}
	}

	cat, ctx := openTestCatalog(t)
	seedTestVideos(t, cat,
		&Video{ID: "ep-1", DriveID: "drive-a", FileID: "ep-1", ParentID: "folder-a", DirName: "Series", FileName: "episode 1.mp4"},
		&Video{ID: "ep-2", DriveID: "drive-a", FileID: "ep-2", ParentID: "folder-a", DirName: "Series", FileName: "episode 2.mp4"},
		&Video{ID: "other-folder", DriveID: "drive-a", FileID: "other-folder", ParentID: "folder-b", FileName: "other.mp4"},
		&Video{ID: "other-drive", DriveID: "drive-b", FileID: "other-drive", ParentID: "folder-a", FileName: "other-drive.mp4"},
		&Video{ID: "loose", DriveID: "drive-a", FileID: "loose", ParentID: "", FileName: "loose.mp4"},
		&Video{ID: "hidden", DriveID: "drive-a", FileID: "hidden", ParentID: "folder-a", FileName: "hidden.mp4"},
	)
	if err := cat.MarkInvalidSizeSources(ctx, "drive-a", []string{"hidden"}); err != nil {
		t.Fatal(err)
	}
	items, err := cat.ListVisibleVideosByDirectory(ctx, "drive-a", "folder-a")
	if err != nil || len(items) != 2 || items[0].ID != "ep-1" || items[1].ID != "ep-2" {
		t.Fatalf("directory items = %v err=%v", items, err)
	}
	orderItems, err := cat.ListVisibleVideoCollectionOrderByDirectory(ctx, "drive-a", "folder-a")
	if err != nil || len(orderItems) != 2 || orderItems[0].DirName != "Series" {
		t.Fatalf("order items = %+v err=%v", orderItems, err)
	}
	if empty, err := cat.ListVisibleVideosByDirectory(ctx, "drive-a", ""); err != nil || len(empty) != 0 {
		t.Fatalf("empty parent returned %v err=%v", empty, err)
	}
}

func TestVisibleVideoSummariesByIDsReturnsOnlyVisibleCardsInSnapshotOrder(t *testing.T) {
	t.Parallel()
	cat, ctx := openTestCatalog(t)
	base := time.UnixMilli(1_800_000_000_000)
	for i, id := range []string{"first", "second", "hidden"} {
		ts := base.Add(time.Duration(i) * time.Minute)
		seedTestVideos(t, cat, &Video{
			ID: id, DriveID: "drive", FileID: "file-" + id, FileName: id + ".mp4",
			Title: "Title " + id, Author: "Author " + id, DurationSeconds: 120 + i,
			ThumbnailURL: "/p/thumb/" + id, ThumbnailUpdatedAt: ts,
			PreviewLocal: "previews/" + id + ".mp4", PreviewStatus: "ready", PreviewUpdatedAt: ts,
			Views: 100 + i, Likes: 40 + i, Badges: []string{"badge-" + id},
			PublishedAt: ts, CreatedAt: ts, UpdatedAt: ts,
		})
	}
	if err := cat.MarkInvalidSizeSources(ctx, "drive", []string{"file-hidden"}); err != nil {
		t.Fatal(err)
	}

	summaries, err := cat.VisibleVideoSummariesByIDs(ctx, []string{"second", "missing", "hidden", "first"})
	if err != nil || len(summaries) != 2 || summaries[0].ID != "second" || summaries[1].ID != "first" {
		t.Fatalf("summaries = %+v err=%v", summaries, err)
	}
	s := summaries[0]
	if s.Title != "Title second" || s.Author != "Author second" || s.DurationSeconds != 121 ||
		s.Views != 101 || s.Likes != 41 || !s.ThumbnailUpdatedAt.Equal(base.Add(time.Minute)) ||
		!reflect.DeepEqual(s.Badges, []string{"badge-second"}) {
		t.Fatalf("second summary = %+v", s)
	}
}
