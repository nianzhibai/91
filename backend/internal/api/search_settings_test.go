package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestSearchMatchDirectoryGlobalSwitchAppliesLiveAcrossPublicAndAdminSearch(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	now := time.Now()
	for _, video := range []*catalog.Video{
		{
			ID: "dir-only-1", DriveID: "drive", FileID: "dir-only-1",
			FileName: "ep1.mp4", Title: "第1集",
			ParentID: "trip-2025", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"},
			PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "dir-only-2", DriveID: "drive", FileID: "dir-only-2",
			FileName: "ep2.mp4", Title: "第2集",
			ParentID: "trip-2025", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"},
			PublishedAt: now.Add(-time.Second), CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "title-match", DriveID: "drive", FileID: "title-match",
			FileName: "vlog.mp4", Title: "旅行日记",
			PublishedAt: now.Add(-2 * time.Second), CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := cat.UpsertVideo(ctx, video); err != nil {
			t.Fatalf("seed %s: %v", video.ID, err)
		}
	}

	admin, _ := newConfigAPIForTest(t, "")
	admin.Catalog = cat
	server := &Server{
		Catalog: cat,
		SearchMatchDirectory: func() bool {
			return admin.ConfigManager.LiveSettings().SearchMatchDirectory
		},
	}

	assertListTotal := func(want int) {
		t.Helper()
		rr := httptest.NewRecorder()
		server.handleList(rr, httptest.NewRequest(http.MethodGet, "/api/list?q=旅行&sort=relevance", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("list status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp VideoListDTO
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Total != want {
			t.Fatalf("/api/list total = %d, want %d", resp.Total, want)
		}
	}

	assertFeedTotal := func(want int) {
		t.Helper()
		rr := httptest.NewRecorder()
		server.handleVideoFeed(rr, httptest.NewRequest(http.MethodGet, "/api/feed?kind=listing&q=旅行&sort=relevance&count=1", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("feed status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp videoFeedResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Total != want {
			t.Fatalf("/api/feed total = %d, want %d", resp.Total, want)
		}
	}

	assertAdminTotal := func(want int) {
		t.Helper()
		rr := httptest.NewRecorder()
		admin.handleAdminListVideos(rr, httptest.NewRequest(http.MethodGet, "/admin/api/videos?keyword=旅行", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("admin list status=%d body=%s", rr.Code, rr.Body.String())
		}
		var resp struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Total != want {
			t.Fatalf("/admin/api/videos total = %d, want %d", resp.Total, want)
		}
	}

	// Default is off: only title-match matches "旅行".
	assertListTotal(1)
	assertFeedTotal(1)
	assertAdminTotal(1)

	// Enabling search.match_directory takes effect immediately without restart,
	// including invalidating/separating the cached feed snapshot key.
	res, err := admin.ConfigManager.ReplaceYAML([]byte("search:\n  match_directory: true\n"), "")
	if err != nil || res.RestartRequired || !res.Settings.SearchMatchDirectory {
		t.Fatalf("enable search.match_directory: res=%+v err=%v", res, err)
	}
	assertListTotal(3)
	assertFeedTotal(3)
	assertAdminTotal(3)

	// Disabling it again restores name-only search immediately.
	res, err = admin.ConfigManager.ReplaceYAML([]byte("search:\n  match_directory: false\n"), "")
	if err != nil || res.RestartRequired || res.Settings.SearchMatchDirectory {
		t.Fatalf("disable search.match_directory: res=%+v err=%v", res, err)
	}
	assertListTotal(1)
	assertFeedTotal(1)
	assertAdminTotal(1)
}
