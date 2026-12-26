package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestVideoURLMappingAndVersioning(t *testing.T) {
	t.Parallel()
	updated := time.UnixMilli(1778863000123)
	v := &catalog.Video{
		ID:                 "wopan-drive-fid/with space",
		DriveID:            "drive-1",
		FileID:             "fid/with space",
		Title:              "Video",
		ThumbnailURL:       "/p/thumb/wopan-drive-fid/with space",
		ThumbnailUpdatedAt: updated,
		PreviewUpdatedAt:   updated,
		UpdatedAt:          updated,
	}

	dto := mapVideo(v, true)
	if dto.Href != "/video/wopan-drive-fid%2Fwith%20space" ||
		dto.PreviewSrc != "/p/preview/wopan-drive-fid%2Fwith%20space?v=1778863000123" ||
		dto.Thumbnail != "/p/thumb/wopan-drive-fid%2Fwith%20space?v=1778863000123" {
		t.Fatalf("escaped dto = %+v", dto)
	}
	if disabled := mapVideo(v, false); disabled.PreviewSrc != "" || disabled.Thumbnail != dto.Thumbnail {
		t.Fatalf("disabled preview dto = %+v", disabled)
	}
	if got := videoSource(v); got != "/p/stream/drive-1/fid%2Fwith%20space" {
		t.Fatalf("direct video source = %q", got)
	}
	if got := videoSource(&catalog.Video{ID: "video-1", DriveID: localUploadDriveID, FileID: "upload-1.mp4"}); got != "/p/upload/video-1" {
		t.Fatalf("local upload source = %q", got)
	}
	if got := previewSrc("video-1", time.Time{}, true); got != "/p/preview/video-1" {
		t.Fatalf("unversioned previewSrc = %q", got)
	}
	if got := thumbnailURL(&catalog.Video{ID: "v", ThumbnailURL: "https://thumb.example/v.jpg", ThumbnailUpdatedAt: updated}); got != "https://thumb.example/v.jpg" {
		t.Fatalf("remote thumbnailURL = %q", got)
	}
	if got := thumbnailURL(&catalog.Video{ID: "v", ThumbnailUpdatedAt: updated}); got != "" {
		t.Fatalf("pending thumbnailURL = %q", got)
	}
	if got := shortsBackgroundPosterURL("/p/thumb/v?v=123"); got != "/p/thumb/v?v=123&variant=shorts-bg" {
		t.Fatalf("versioned shorts-bg = %q", got)
	}
	if got := shortsBackgroundPosterURL("/p/thumb/v"); got != "/p/thumb/v?variant=shorts-bg" {
		t.Fatalf("unversioned shorts-bg = %q", got)
	}
	if got := shortsBackgroundPosterURL("https://thumb.example/v.jpg"); got != "" {
		t.Fatalf("remote shorts-bg = %q", got)
	}
}

func TestHandleVideoDetailRoutingErrorsAndHide(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()
	if err := cat.UpsertDrive(ctx, &catalog.Drive{
		ID: "drive-od", Kind: "onedrive", Name: "Personal", RootID: "root", Status: "ok", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	seedVideo(t, cat, &catalog.Video{ID: "wopan-drive-fid/with space", DriveID: "drive-od", FileID: "fid/with space", Ext: "mp4"})
	seedVideo(t, cat, &catalog.Video{ID: "old-dup", DriveID: "drive-od", FileID: "old", CreatedAt: now})
	seedVideo(t, cat, &catalog.Video{ID: "canonical", DriveID: "drive-od", FileID: "canonical", CreatedAt: now.Add(time.Second)})
	if err := cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "old-dup", CanonicalVideoID: "canonical"}}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Catalog: cat}
	router := chi.NewRouter()
	router.Get("/api/video/{id}", srv.handleVideoDetail)

	rr := doReq(router, http.MethodGet, "/api/video/wopan-drive-fid%2Fwith%20space", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("escaped detail = %d %s", rr.Code, rr.Body.String())
	}
	got := mustDecode[VideoDetailDTO](t, rr)
	if got.ID != "wopan-drive-fid/with space" || got.SourceLabel != "OneDrive" || got.MediaType != "video/mp4" {
		t.Fatalf("escaped detail = %+v", got)
	}

	rr = doReq(router, http.MethodGet, "/api/video/old-dup", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("duplicate detail = %d %s", rr.Code, rr.Body.String())
	}
	if resolved := mustDecode[VideoDetailDTO](t, rr); resolved.ID != "canonical" || resolved.Href != "/video/canonical" {
		t.Fatalf("resolved duplicate = %+v", resolved)
	}

	// Hide removes video from public list and detail.
	hideRR := doHandler(srv.handleHideVideo, requestWithVideoID(http.MethodPost, "/admin/api/videos/canonical/hide", "canonical", nil))
	if hideRR.Code != http.StatusOK {
		t.Fatalf("hide = %d %s", hideRR.Code, hideRR.Body.String())
	}
	if rr = doReq(router, http.MethodGet, "/api/video/canonical", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("hidden detail = %d, want 404", rr.Code)
	}
	listRR := doHandler(srv.handleList, httptest.NewRequest(http.MethodGet, "/api/list?page=1&size=24", nil))
	listed := mustDecode[VideoListDTO](t, listRR)
	if listed.Total != 1 || listed.Items[0].ID != "wopan-drive-fid/with space" {
		t.Fatalf("list after hide = %+v", listed)
	}

	// Closed catalog fails closed with 503 without leaking DB internals.
	closedCat, err := catalog.Open(t.TempDir() + "/closed.db")
	if err != nil {
		t.Fatal(err)
	}
	_ = closedCat.Close()
	errRR := doHandler((&Server{Catalog: closedCat}).handleVideoDetail, requestWithVideoID(http.MethodGet, "/api/video/x", "x", nil))
	if errRR.Code != http.StatusServiceUnavailable || strings.Contains(errRR.Body.String(), "database") || strings.Contains(errRR.Body.String(), "interrupted") {
		t.Fatalf("closed catalog = %d %q", errRR.Code, errRR.Body.String())
	}
}

func TestPlaybackSourceLabelsFollowLocalAndMigratedStorage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	srv := &Server{Catalog: cat}
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "cloud", Kind: "onedrive", Name: "My Drive", Status: "ok", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"local-upload-normal", "local-upload-telegram", "shared-telegram"} {
		v := &catalog.Video{ID: id, DriveID: localUploadDriveID, FileID: id + ".mp4", FileName: id + ".mp4", Title: id, Ext: "mp4"}
		if id == "shared-telegram" {
			v.DriveID = catalog.TelegramLocalDriveID
		} else if id == "local-upload-telegram" {
			v.Tags = []string{"TG"}
		}
		seedVideo(t, cat, v)

		check := func(wantLabel, wantSrc string) {
			t.Helper()
			rr := doHandler(srv.handleVideoDetail, requestWithVideoID(http.MethodGet, "/api/video/"+id, id, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("detail %s: %d %s", id, rr.Code, rr.Body.String())
			}
			got := mustDecode[VideoDetailDTO](t, rr)
			if got.SourceLabel != wantLabel || got.VideoSrc != wantSrc {
				t.Fatalf("detail %s label/src = %q/%q, want %q/%q", id, got.SourceLabel, got.VideoSrc, wantLabel, wantSrc)
			}
			saved, err := cat.GetVideo(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if shared := srv.mapSharedVideoDetail(ctx, saved, "share"); shared.SourceLabel != wantLabel {
				t.Fatalf("shared label = %q, want %q", shared.SourceLabel, wantLabel)
			}
			for _, item := range srv.mapShortsItems(ctx, []*catalog.Video{saved}, nil) {
				if item.SourceLabel != wantLabel {
					t.Fatalf("shorts label = %q, want %q", item.SourceLabel, wantLabel)
				}
			}
		}

		if id == "shared-telegram" {
			check("本地存储", "/p/stream/telegram-local/"+v.FileID)
			if _, err := srv.availableVideo(ctx, id); err != nil {
				t.Fatalf("shared video unavailable: %v", err)
			}
		} else {
			check("本地存储", "/p/upload/"+id)
		}
		if err := cat.MigrateVideoToDrive(ctx, id, catalog.VideoDriveMigration{DriveID: "cloud", FileID: "remote-" + id}); err != nil {
			t.Fatal(err)
		}
		check("OneDrive", "/p/stream/cloud/remote-"+id)
	}
}

func TestVideoCollectionSummaryAndNaturalOrder(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	for _, item := range []struct{ id, fileName, title string }{
		{"ep-10", "Lesson 10.mp4", "Lesson 10"},
		{"ep-2", "Lesson 2.mp4", "Lesson 2"},
		{"ep-1", "Lesson 1.mp4", "Lesson 1"},
	} {
		seedVideo(t, cat, &catalog.Video{
			ID: item.id, DriveID: "drive-a", FileName: item.fileName, Title: item.title,
			ParentID: "folder-a", DirName: "Data Structures",
		})
	}
	for _, id := range []string{"loose-1", "loose-2"} {
		seedVideo(t, cat, &catalog.Video{ID: id, DriveID: "drive-a", FileName: id + ".mp4"})
	}

	srv := &Server{Catalog: cat}
	detail := mustDecode[VideoDetailDTO](t, doHandler(srv.handleVideoDetail, requestWithVideoID(http.MethodGet, "/api/video/ep-2", "ep-2", nil)))
	if !detail.CollectionCandidate {
		t.Fatal("directory video should be a collection candidate")
	}
	looseDetail := mustDecode[VideoDetailDTO](t, doHandler(srv.handleVideoDetail, requestWithVideoID(http.MethodGet, "/api/video/loose-1", "loose-1", nil)))
	if looseDetail.CollectionCandidate {
		t.Fatal("empty parent ID must not be a collection candidate")
	}

	summary := mustDecode[VideoCollectionSummary](t, doHandler(srv.handleVideoCollectionSummary, requestWithVideoID(http.MethodGet, "/api/video/ep-2/collection/summary", "ep-2", nil)))
	if summary.Name != "Data Structures" || summary.Total != 3 || summary.CurrentIndex != 2 {
		t.Fatalf("summary = %+v", summary)
	}
	looseSummary := mustDecode[VideoCollectionSummary](t, doHandler(srv.handleVideoCollectionSummary, requestWithVideoID(http.MethodGet, "/api/video/loose-1/collection/summary", "loose-1", nil)))
	if looseSummary.Total != 0 || looseSummary.CurrentIndex != 0 || looseSummary.Name != "" {
		t.Fatalf("loose summary = %+v", looseSummary)
	}

	rr := doHandler(srv.handleVideoCollection, requestWithVideoID(http.MethodGet, "/api/video/ep-2/collection", "ep-2", nil))
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), `"previewSrc"`) {
		t.Fatalf("compact collection = %d %s", rr.Code, rr.Body.String())
	}
	col := mustDecode[VideoCollectionDTO](t, rr)
	want := []string{"ep-1", "ep-2", "ep-10"}
	if col.Total != 3 || col.CurrentIndex != 2 || len(col.Items) != 3 {
		t.Fatalf("collection = %+v", col)
	}
	for i, id := range want {
		if col.Items[i].ID != id {
			t.Fatalf("collection[%d] = %q, want %q", i, col.Items[i].ID, id)
		}
	}

	previewCol := mustDecode[VideoCollectionDTO](t, doHandler(srv.handleVideoCollection, requestWithVideoID(http.MethodGet, "/api/video/ep-2/collection?preview=1", "ep-2", nil)))
	for i, id := range want {
		if got := previewCol.Items[i].PreviewSrc; got == nil || *got != "/p/preview/"+id {
			t.Fatalf("preview collection[%d] = %v", i, got)
		}
	}

	srv.PreviewEnabled = func() bool { return false }
	disabled := mustDecode[struct{ Items []map[string]any }](t, doHandler(srv.handleVideoCollection, requestWithVideoID(http.MethodGet, "/api/video/ep-2/collection?preview=1", "ep-2", nil)))
	if len(disabled.Items) != len(want) {
		t.Fatalf("disabled preview items = %d", len(disabled.Items))
	}
	for i, item := range disabled.Items {
		if src, ok := item["previewSrc"].(string); !ok || src != "" {
			t.Fatalf("disabled preview[%d] = %#v, want empty string", i, item["previewSrc"])
		}
	}
}

func TestTelegramImportsUseDirectoryCollectionRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	for i, dir := range []string{"海边旅行-a1b2", "海边旅行-a1b2", "另一组-c3d4", "", ""} {
		id := "episode-" + strconv.Itoa(i+1)
		if err := cat.AcceptTelegramUpdate(ctx,
			catalog.TelegramReceipt{BotID: 123, ChatID: 42, SenderID: 42, MessageID: int64(i + 1), UpdateID: int64(i + 1)},
			&catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: id, UniqueID: id, Size: 5},
			id, id, 100,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: id + ".media", JobID: id, Directory: dir}); err != nil {
			t.Fatal(err)
		}
		if err := cat.TransitionRemoteUploadJob(ctx, id, catalog.RemoteUploadQueued, catalog.RemoteUploadSaving); err != nil {
			t.Fatal(err)
		}
		if err := cat.FinalizeRemoteUpload(ctx, id, &catalog.Video{ID: id, DriveID: catalog.TelegramLocalDriveID, FileID: id + ".media", FileName: id + ".mp4", Title: id, Size: 5}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	srv := &Server{Catalog: cat}
	col := mustDecode[VideoCollectionDTO](t, doHandler(srv.handleVideoCollection, requestWithVideoID(http.MethodGet, "/api/video/episode-1/collection", "episode-1", nil)))
	if col.Name != "海边旅行-a1b2" || col.Total != 2 || len(col.Items) != 2 || col.Items[0].ID != "episode-1" || col.Items[1].ID != "episode-2" {
		t.Fatalf("telegram dir collection = %+v", col)
	}
	summary := mustDecode[VideoCollectionSummary](t, doHandler(srv.handleVideoCollectionSummary, requestWithVideoID(http.MethodGet, "/api/video/episode-1/collection/summary", "episode-1", nil)))
	if summary.Total != 2 || summary.Name != col.Name {
		t.Fatalf("telegram summary = %+v", summary)
	}
	rootCol := mustDecode[VideoCollectionDTO](t, doHandler(srv.handleVideoCollection, requestWithVideoID(http.MethodGet, "/api/video/episode-4/collection", "episode-4", nil)))
	if rootCol.Name != "library" || rootCol.Total != 2 || rootCol.Items[0].ID != "episode-4" || rootCol.Items[1].ID != "episode-5" {
		t.Fatalf("telegram root collection = %+v", rootCol)
	}
}

func TestHandleListReadyThumbnailsCountAndLegacyCategory(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	now := time.Now()
	for i := 0; i < 6; i++ {
		seedVideo(t, cat, &catalog.Video{ID: "pending-" + strconv.Itoa(i), PublishedAt: now.Add(time.Duration(i) * time.Minute)})
	}
	for i := 0; i < 4; i++ {
		id := "ready-" + strconv.Itoa(i)
		seedVideo(t, cat, &catalog.Video{ID: id, ThumbnailURL: "https://thumb.example/" + id + ".jpg", PublishedAt: now.Add(-time.Duration(i+1) * time.Hour)})
	}

	srv := &Server{Catalog: cat}
	rr := doHandler(srv.handleList, httptest.NewRequest(http.MethodGet, "/api/list?page=1&size=4&sort=latest&cat=ignored", nil))
	if rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list = %d headers=%v body=%s", rr.Code, rr.Header(), rr.Body.String())
	}
	var raw struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw.Total != 10 || len(raw.Items) != 4 {
		t.Fatalf("total/items = %d/%d, want 10/4", raw.Total, len(raw.Items))
	}
	for _, item := range raw.Items {
		if _, hasCat := item["category"]; hasCat {
			t.Fatalf("list exposed retired category: %v", item)
		}
		if id, _ := item["id"].(string); !strings.HasPrefix(id, "ready-") {
			t.Fatalf("expected ready thumbnail first, got %q", id)
		}
	}

	noCountRR := doHandler(srv.handleList, httptest.NewRequest(http.MethodGet, "/api/list?page=1&size=4&sort=latest&count=false", nil))
	noCount := mustDecode[VideoListDTO](t, noCountRR)
	if noCountRR.Code != http.StatusOK || noCount.Total != 0 || len(noCount.Items) != 4 {
		t.Fatalf("count=false = %d %+v", noCountRR.Code, noCount)
	}
}

func TestSearchMatchDirectoryGlobalSwitchAppliesLive(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	now := time.Now()
	seedVideo(t, cat, &catalog.Video{ID: "dir-1", FileName: "ep1.mp4", Title: "第1集", ParentID: "trip", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"}, PublishedAt: now})
	seedVideo(t, cat, &catalog.Video{ID: "dir-2", FileName: "ep2.mp4", Title: "第2集", ParentID: "trip", DirName: "2025", AncestorDirNames: []string{"片库", "旅行", "2025"}, PublishedAt: now.Add(-time.Second)})
	seedVideo(t, cat, &catalog.Video{ID: "title-match", FileName: "vlog.mp4", Title: "旅行日记", PublishedAt: now.Add(-2 * time.Second)})

	admin, _ := newConfigAPIForTest(t, "")
	admin.Catalog = cat
	srv := &Server{Catalog: cat, SearchMatchDirectory: func() bool { return admin.ConfigManager.LiveSettings().SearchMatchDirectory }}

	assertTotals := func(want int) {
		t.Helper()
		list := mustDecode[VideoListDTO](t, doHandler(srv.handleList, httptest.NewRequest(http.MethodGet, "/api/list?q=旅行&sort=relevance", nil)))
		feed := mustDecode[videoFeedResponse](t, doHandler(srv.handleVideoFeed, httptest.NewRequest(http.MethodGet, "/api/feed?kind=listing&q=旅行&sort=relevance&count=1", nil)))
		adm := mustDecode[struct{ Total int }](t, doHandler(admin.handleAdminListVideos, httptest.NewRequest(http.MethodGet, "/admin/api/videos?keyword=旅行", nil)))
		if list.Total != want || feed.Total != want || adm.Total != want {
			t.Fatalf("totals list=%d feed=%d admin=%d, want %d", list.Total, feed.Total, adm.Total, want)
		}
	}

	assertTotals(1)
	if res, err := admin.ConfigManager.ReplaceYAML([]byte("search:\n  match_directory: true\n"), ""); err != nil || res.RestartRequired || !res.Settings.SearchMatchDirectory {
		t.Fatalf("enable: res=%+v err=%v", res, err)
	}
	assertTotals(3)
	if res, err := admin.ConfigManager.ReplaceYAML([]byte("search:\n  match_directory: false\n"), ""); err != nil || res.RestartRequired || res.Settings.SearchMatchDirectory {
		t.Fatalf("disable: res=%+v err=%v", res, err)
	}
	assertTotals(1)
}

func TestPublicTagsPoolAndCacheInvalidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "v1", FileName: "clip.mp4", Title: "clip"})
	for _, label := range []string{"清纯", "科幻"} {
		if _, err := cat.CreateTagAndClassify(ctx, label, "user"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cat.EnsureCrawlerTag(ctx, "爬虫来源"); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Catalog: cat}
	readTags := func() []TagDTO {
		t.Helper()
		rr := doHandler(srv.handleTags, httptest.NewRequest(http.MethodGet, "/api/tags", nil))
		if rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("tags = %d hdr=%v", rr.Code, rr.Header())
		}
		return mustDecode[[]TagDTO](t, rr)
	}

	// Prime cache (miss + hit both use no-store).
	initial := readTags()
	_ = readTags()
	countOf := func(tags []TagDTO, label string) (int, bool) {
		for _, tag := range tags {
			if tag.Label == label {
				return tag.Count, true
			}
		}
		return 0, false
	}
	if cnt, ok := countOf(initial, "科幻"); !ok || cnt != 0 {
		t.Fatalf("initial tags = %+v", initial)
	}

	// PUT /admin/api/videos/{id}/tags invalidates tag cache immediately.
	putRR := doHandler(srv.handleUpdateVideoTags, requestWithVideoID(http.MethodPut, "/admin/api/videos/v1/tags", "v1", strings.NewReader(`{"tags":["科幻"]}`)))
	if putRR.Code != http.StatusOK {
		t.Fatalf("update tags = %d %s", putRR.Code, putRR.Body.String())
	}
	if cnt, ok := countOf(readTags(), "科幻"); !ok || cnt != 1 {
		t.Fatalf("tags after update did not invalidate cache")
	}

	// Manual InvalidateTagCache publishes catalog tag deletion immediately.
	tags, _ := cat.ListTags(ctx)
	for _, tag := range tags {
		if tag.Label == "清纯" {
			_, _ = cat.DeleteTag(ctx, tag.ID)
		}
	}
	srv.InvalidateTagCache()
	if _, ok := countOf(readTags(), "清纯"); ok {
		t.Fatal("deleted tag still cached after InvalidateTagCache")
	}

	// Upload tags endpoint exposes only managed user choices (no crawler tags).
	uploadRR := doHandler(srv.handleUploadTags, httptest.NewRequest(http.MethodGet, "/admin/api/upload/tags", nil))
	if uploadRR.Code != http.StatusOK || uploadRR.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("upload tags = %d hdr=%v", uploadRR.Code, uploadRR.Header())
	}
	uploadTags := mustDecode[[]TagDTO](t, uploadRR)
	var labels []string
	for _, tag := range uploadTags {
		labels = append(labels, tag.Label)
	}
	if !slices.Contains(labels, "科幻") || slices.Contains(labels, "爬虫来源") {
		t.Fatalf("upload tag labels = %v", labels)
	}
}

func TestUpdateVideoTagsValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "v1"})
	if _, err := cat.CreateTagAndClassify(ctx, "清纯", "user"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Catalog: cat}
	if rr := doHandler(srv.handleUpdateVideoTags, requestWithVideoID(http.MethodPut, "/admin/api/videos/v1/tags", "v1", strings.NewReader(`{"tags":["不存在"]}`))); rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown tag = %d, want 400", rr.Code)
	}
	if rr := doHandler(srv.handleUpdateVideoTags, requestWithVideoID(http.MethodPut, "/admin/api/videos/v1/tags", "v1", strings.NewReader(`{"tags":["清纯"]}`))); rr.Code != http.StatusOK {
		t.Fatalf("valid tag = %d %s", rr.Code, rr.Body.String())
	}
	got, err := cat.GetVideo(ctx, "v1")
	if err != nil || !slices.Equal(got.Tags, []string{"清纯"}) {
		t.Fatalf("saved tags = %v err=%v", got, err)
	}
}
