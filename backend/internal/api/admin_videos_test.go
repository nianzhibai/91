package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func TestAdminUpdateVideoMetadataValidationAndCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_, _ = cat.EnsureTag(ctx, "Alice", "user")
	seedVideo(t, cat, &catalog.Video{
		ID: "v1", FileName: "clip.mp4", Title: "clip",
		ThumbnailURL: "/p/thumb/v1", ThumbnailSource: catalog.ThumbnailGenerated,
	})
	admin := &AdminServer{Catalog: cat}
	put := func(body string) *httptest.ResponseRecorder {
		return doHandler(admin.handleUpdateVideo, requestWithVideoID(http.MethodPut, "/admin/api/videos/v1", "v1", strings.NewReader(body)))
	}

	// Read-only title and overlong author are rejected.
	if rr := put(`{"title":"changed"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("read-only title = %d, want 400", rr.Code)
	}
	if rr := put(`{"author":"` + strings.Repeat("a", maxAdminVideoAuthorBytes+1) + `"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("overlong author = %d, want 400", rr.Code)
	}

	// Setting author trims whitespace & refreshes auto tags; omitting author preserves it.
	rr := put(`{"author":"  Alice  "}`)
	if dto := mustDecode[adminVideoDTO](t, rr); rr.Code != http.StatusOK || dto.Author != "Alice" || len(dto.Tags) != 1 || dto.Tags[0] != "Alice" {
		t.Fatalf("set author = %d %+v", rr.Code, dto)
	}
	if rr := put(`{"badges":["featured"],"thumbnail":"https://covers.example/a.jpg"}`); rr.Code != http.StatusOK {
		t.Fatalf("update badges/cover = %d %s", rr.Code, rr.Body.String())
	}
	got, _ := cat.GetVideo(ctx, "v1")
	if got.Author != "Alice" || len(got.Badges) != 1 || got.Badges[0] != "featured" ||
		got.ThumbnailURL != "https://covers.example/a.jpg" || got.ThumbnailSource != catalog.ThumbnailCustom || got.GeneratesThumbnail() {
		t.Fatalf("after update = %+v", got)
	}

	// Clearing author removes auto tags derived only from that author.
	if rr := put(`{"author":"   "}`); rr.Code != http.StatusOK {
		t.Fatalf("clear author = %d", rr.Code)
	}
	if got, _ = cat.GetVideo(ctx, "v1"); got.Author != "" || len(got.Tags) != 0 {
		t.Fatalf("after clear = %+v", got)
	}
}

func TestAdminDeleteVideoOptionsAndConflict(t *testing.T) {
	t.Parallel()
	var gotOpts catalog.VideoDeletionOptions
	srv := &AdminServer{
		OnDeleteVideo: func(_ context.Context, id string, opts catalog.VideoDeletionOptions) (DeleteVideoResult, error) {
			if id != "v1" {
				t.Fatalf("id = %q", id)
			}
			gotOpts = opts
			return DeleteVideoResult{OK: true, DeletedSource: opts.DeleteSource}, nil
		},
	}

	// Default omits deleteSource -> false.
	if rr := doHandler(srv.handleDeleteVideo, requestWithVideoID(http.MethodDelete, "/admin/api/videos/v1", "v1", nil)); rr.Code != http.StatusOK || gotOpts.DeleteSource {
		t.Fatalf("default delete = %d opts=%+v", rr.Code, gotOpts)
	}
	// Explicit options forwarded.
	rr := doHandler(srv.handleDeleteVideo, requestWithVideoID(http.MethodDelete, "/admin/api/videos/v1", "v1", strings.NewReader(`{"deleteSource":true,"includeDuplicates":false,"groupRevision":"shown"}`)))
	if res := mustDecode[DeleteVideoResult](t, rr); rr.Code != http.StatusOK || !res.DeletedSource ||
		!gotOpts.DeleteSource || gotOpts.IncludeDuplicates == nil || *gotOpts.IncludeDuplicates || gotOpts.GroupRevision != "shown" {
		t.Fatalf("explicit delete = %d res=%+v opts=%+v", rr.Code, res, gotOpts)
	}
	// Source in use maps to 409 Conflict.
	srv.OnDeleteVideo = func(context.Context, string, catalog.VideoDeletionOptions) (DeleteVideoResult, error) {
		return DeleteVideoResult{}, catalog.ErrVideoSourceInUse
	}
	if rr := doHandler(srv.handleDeleteVideo, requestWithVideoID(http.MethodDelete, "/admin/api/videos/v1", "v1", strings.NewReader(`{"deleteSource":true}`))); rr.Code != http.StatusConflict {
		t.Fatalf("source in use = %d, want 409", rr.Code)
	}
}

func TestAdminVideoDeletionPreviewAndExecution(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	seed := func(id, drive string) {
		seedVideo(t, cat, &catalog.Video{ID: id, DriveID: drive, FileID: "file", ContentHash: "hash", FileName: "clip.mp4"})
	}
	seed("a", "one")
	seed("alias", "one")

	removed := 0
	admin := AdminServer{Catalog: cat, OnDeleteVideo: func(ctx context.Context, id string, opts catalog.VideoDeletionOptions) (DeleteVideoResult, error) {
		err := cat.DeleteVideoGroup(ctx, id, opts, time.Time{}, func(context.Context, *catalog.Video, bool) error { removed++; return nil }, nil)
		return DeleteVideoResult{OK: err == nil, DeletedSource: err == nil}, err
	}}
	r := chi.NewRouter()
	r.Get("/videos/{id}/deletion-preview", admin.handleVideoDeletionPreview)
	r.Delete("/videos/{id}", admin.handleDeleteVideo)

	preview := func() catalog.VideoDeletionPreview {
		t.Helper()
		w := doReq(r, http.MethodGet, "/videos/a/deletion-preview", "")
		res := mustDecode[catalog.VideoDeletionPreview](t, w)
		if w.Code != http.StatusOK || res.GroupRevision == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("preview = %d %s", w.Code, w.Body.String())
		}
		return res
	}

	single := preview()
	if single.RequiresConfirmation || len(single.Sources) != 1 {
		t.Fatalf("single preview = %+v", single)
	}
	seed("dup", "two")
	multi := preview()
	if !multi.RequiresConfirmation || len(multi.Sources) != 2 {
		t.Fatalf("multi preview = %+v", multi)
	}
	for _, body := range []string{`{"deleteSource":true}`, `{"deleteSource":true,"includeDuplicates":true}`, `{"deleteSource":true,"groupRevision":"` + multi.GroupRevision + `"}`} {
		if w := doReq(r, http.MethodDelete, "/videos/a", body); w.Code != http.StatusBadRequest {
			t.Fatalf("incomplete delete %s = %d, want 400", body, w.Code)
		}
	}
	stale := doReq(r, http.MethodDelete, "/videos/a", `{"deleteSource":true,"groupRevision":"`+single.GroupRevision+`"}`)
	if stale.Code != http.StatusConflict || mustDecode[map[string]string](t, stale)["code"] != "deletion_scope_changed" || removed != 0 {
		t.Fatalf("stale delete = %d %s removed=%d", stale.Code, stale.Body.String(), removed)
	}
	if w := doReq(r, http.MethodDelete, "/videos/a", `{"deleteSource":true,"includeDuplicates":true,"groupRevision":"`+multi.GroupRevision+`"}`); w.Code != http.StatusOK || removed != 2 {
		t.Fatalf("confirmed delete = %d removed=%d", w.Code, removed)
	}
	if w := doReq(r, http.MethodGet, "/videos/a/deletion-preview", ""); w.Code != http.StatusNotFound {
		t.Fatalf("post-delete preview = %d, want 404", w.Code)
	}
}

func TestRemoveBlacklistRestoreSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	now := time.Now()

	// 1) Merged duplicate cannot be restored via blacklist (404).
	seedVideo(t, cat, &catalog.Video{ID: "canon", DriveID: "remote", FileID: "canon.mp4"})
	seedVideo(t, cat, &catalog.Video{ID: "merged", DriveID: "remote", FileID: "merged.mp4"})
	_ = cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "merged", CanonicalVideoID: "canon"}})
	if rr := doHandler((&AdminServer{Catalog: cat}).handleRemoveBlacklist, requestWithRouteParam(http.MethodDelete, "/admin/api/blacklist/merged", "id", "merged", nil)); rr.Code != http.StatusNotFound {
		t.Fatalf("merged restore = %d, want 404", rr.Code)
	}

	// 2) Local upload restores immediately when source exists, and rejects (409) when missing.
	seedVideo(t, cat, &catalog.Video{ID: "local-ok", DriveID: "local-upload", FileID: "ok.mp4", FileName: "ok.mp4"})
	seedVideo(t, cat, &catalog.Video{ID: "local-missing", DriveID: "local-upload", FileID: "gone.mp4", FileName: "gone.mp4"})
	seedVideo(t, cat, &catalog.Video{ID: "remote-1", DriveID: "remote", FileID: "r.mp4", FileName: "r.mp4"})
	for _, id := range []string{"local-ok", "local-missing", "remote-1"} {
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, id, catalog.DeleteVideoTombstoneOptions{})
	}

	srv := &AdminServer{
		Catalog: cat,
		OnRemoveBlacklist: func(ctx context.Context, id string) error {
			_, err := cat.RestoreDeletedVideo(ctx, id, func(driveID, fileID string) (catalog.DeletedVideoSourceInfo, error) {
				if driveID == "remote" {
					t.Fatal("scannable remote drive should skip source check")
				}
				if fileID == "gone.mp4" {
					return catalog.DeletedVideoSourceInfo{}, errors.New("no such file")
				}
				return catalog.DeletedVideoSourceInfo{Size: 1024, ModTime: now}, nil
			})
			return err
		},
	}

	if rr := doHandler(srv.handleRemoveBlacklist, requestWithRouteParam(http.MethodDelete, "/admin/api/blacklist/local-ok", "id", "local-ok", nil)); rr.Code != http.StatusOK {
		t.Fatalf("restore local-ok = %d %s", rr.Code, rr.Body.String())
	}
	if _, err := cat.GetVideo(ctx, "local-ok"); err != nil {
		t.Fatalf("local-ok not restored: %v", err)
	}
	if stats, _ := cat.CountDriveAssetStats(ctx); stats.Teasers["local-upload"].Pending != 1 {
		t.Fatalf("pending teasers = %d, want 1", stats.Teasers["local-upload"].Pending)
	}

	if rr := doHandler(srv.handleRemoveBlacklist, requestWithRouteParam(http.MethodDelete, "/admin/api/blacklist/local-missing", "id", "local-missing", nil)); rr.Code != http.StatusConflict {
		t.Fatalf("restore local-missing = %d, want 409", rr.Code)
	}
	if del, _ := cat.IsVideoDeleted(ctx, "local-missing"); !del {
		t.Fatal("tombstone removed despite missing source")
	}

	// 3) Scannable remote drive removes tombstone without recreating video immediately.
	if rr := doHandler(srv.handleRemoveBlacklist, requestWithRouteParam(http.MethodDelete, "/admin/api/blacklist/remote-1", "id", "remote-1", nil)); rr.Code != http.StatusOK {
		t.Fatalf("restore remote-1 = %d", rr.Code)
	}
	if del, _ := cat.IsVideoDeleted(ctx, "remote-1"); del {
		t.Fatal("remote tombstone not removed")
	}
	if _, err := cat.GetVideo(ctx, "remote-1"); err == nil {
		t.Fatal("remote restore should wait for next scan")
	}
}

func TestStartBlacklistSourceDeleteValidationAndDispatch(t *testing.T) {
	t.Parallel()
	var gotReq BlacklistSourceDeleteRequest
	calls := 0
	srv := &AdminServer{
		OnStartBlacklistSourceDelete: func(req BlacklistSourceDeleteRequest) bool {
			calls++
			gotReq = req
			return true
		},
		GetBlacklistSourceDeleteStatus: func() BlacklistSourceDeleteStatus {
			return BlacklistSourceDeleteStatus{State: "running", Running: true, Total: 12, Processed: 3}
		},
	}

	// Empty request requires explicit confirmation.
	if rr := doHandler(srv.handleStartBlacklistSourceDelete, httptest.NewRequest(http.MethodPost, "/admin/api/blacklist/source-delete", strings.NewReader(`{}`))); rr.Code != http.StatusBadRequest || calls != 0 {
		t.Fatalf("empty request = %d calls=%d", rr.Code, calls)
	}
	// Delete all sources.
	rr := doHandler(srv.handleStartBlacklistSourceDelete, httptest.NewRequest(http.MethodPost, "/admin/api/blacklist/source-delete", strings.NewReader(`{"deleteAllSources":true}`)))
	res := mustDecode[struct {
		Accepted bool                        `json:"accepted"`
		Status   BlacklistSourceDeleteStatus `json:"status"`
	}](t, rr)
	if rr.Code != http.StatusAccepted || !res.Accepted || !res.Status.Running || !gotReq.DeleteAllSources {
		t.Fatalf("delete all = %d %+v req=%+v", rr.Code, res, gotReq)
	}
	// Explicit IDs trimmed and deduplicated.
	rr = doHandler(srv.handleStartBlacklistSourceDelete, httptest.NewRequest(http.MethodPost, "/admin/api/blacklist/source-delete", strings.NewReader(`{"ids":[" a ","","b","a"]}`)))
	if rr.Code != http.StatusAccepted || gotReq.DeleteAllSources || len(gotReq.IDs) != 2 || gotReq.IDs[0] != "a" || gotReq.IDs[1] != "b" {
		t.Fatalf("explicit ids = %d req=%+v", rr.Code, gotReq)
	}
}

func TestAdminListVideosFiltersPaginationAndMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	t1 := time.Date(2026, time.July, 10, 23, 30, 0, 0, time.Local)
	t2 := time.Date(2026, time.July, 11, 0, 30, 0, 0, time.Local)
	seedVideo(t, cat, &catalog.Video{ID: "c1", DriveID: "cloud-a", DurationSeconds: 5 * 60, PreviewStatus: "ready", PublishedAt: t1, CreatedAt: t1})
	seedVideo(t, cat, &catalog.Video{ID: "c2", DriveID: "cloud-a", DurationSeconds: 15 * 60, PreviewStatus: "ready", PublishedAt: t2, CreatedAt: t2})
	seedVideo(t, cat, &catalog.Video{ID: "up-1", DriveID: "local-upload", PublishedAt: t1})
	seedVideo(t, cat, &catalog.Video{ID: "up-2", DriveID: "local-upload", PublishedAt: t1.Add(-time.Second)})
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "s1", "imported", "c1", "", 0)
	_ = cat.MarkCrawlerSourceSeen(ctx, "scriptcrawler", "crawler-a", "s2", "imported", "c2", "", 0)
	_, _ = cat.EnsureTag(ctx, "src-tag", "user")
	_, _ = cat.AddVideoTagAssignments(ctx, "c1", []catalog.TagAssignment{{Label: "src-tag", Source: "crawler", Evidence: "ev"}})

	admin := &AdminServer{
		Catalog:                      cat,
		GetPreviewGenerationVideoIDs: func() map[string]bool { return map[string]bool{"c1": true} },
	}
	type listResp struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
		Page  int              `json:"page"`
		Size  int              `json:"size"`
	}

	// Advanced filters + active preview override + tagSources/tagEvidence + no category field.
	adv := mustDecode[listResp](t, doHandler(admin.handleAdminListVideos, httptest.NewRequest(http.MethodGet, "/admin/api/videos?driveId=cloud-a&crawlerId=crawler-a&createdFrom=2026-07-10&createdTo=2026-07-10&durationMinMinutes=4&durationMaxMinutes=6", nil)))
	if adv.Total != 1 || len(adv.Items) != 1 || adv.Items[0]["id"] != "c1" || adv.Items[0]["previewStatus"] != "generating" {
		t.Fatalf("advanced filter = %+v", adv)
	}
	if _, hasCat := adv.Items[0]["category"]; hasCat {
		t.Fatal("admin list exposed retired category")
	}
	if sources, _ := adv.Items[0]["tagSources"].(map[string]any); sources["src-tag"] != "crawler" {
		t.Fatalf("tagSources = %v", adv.Items[0]["tagSources"])
	}

	// Uploads source filter + pagination.
	ups := mustDecode[listResp](t, doHandler(admin.handleAdminListVideos, httptest.NewRequest(http.MethodGet, "/admin/api/videos?driveId=local-upload&page=2&size=1", nil)))
	if ups.Total != 2 || ups.Page != 2 || ups.Size != 1 || len(ups.Items) != 1 || ups.Items[0]["id"] != "up-2" {
		t.Fatalf("uploads pagination = %+v", ups)
	}
}

func TestAdminListVideosRejectsInvalidFilters(t *testing.T) {
	t.Parallel()
	admin := &AdminServer{Catalog: openTestCatalog(t)}
	tomorrow := time.Now().In(time.Local).AddDate(0, 0, 1).Format(adminVideoDateLayout)
	for _, target := range []string{
		"/admin/api/videos?createdFrom=2026/07/10",
		"/admin/api/videos?createdFrom=" + tomorrow,
		"/admin/api/videos?createdTo=" + tomorrow,
		"/admin/api/videos?durationMinMinutes=10&durationMaxMinutes=5",
		"/admin/api/videos?durationMinMinutes=1.5",
	} {
		if rr := doHandler(admin.handleAdminListVideos, httptest.NewRequest(http.MethodGet, target, nil)); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", target, rr.Code)
		}
	}
}

func TestAdminTagCRUDClassificationAndJobStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "v1", Title: "清纯短发"})
	seedVideo(t, cat, &catalog.Video{ID: "v2", Title: "custom matching phrase"})

	admin := &AdminServer{
		Catalog:         cat,
		OnStartTagRetag: func() bool { return true },
		GetTagJobStatus: func() TagJobStatus {
			return TagJobStatus{State: "running", Running: true, Kind: "retag", Total: 10, Processed: 4}
		},
	}

	// Create classifies existing matching video.
	createRR := doHandler(admin.handleCreateTag, httptest.NewRequest(http.MethodPost, "/admin/api/tags", strings.NewReader(`{"label":"清纯"}`)))
	if got := mustDecode[struct {
		Label      string `json:"label"`
		Classified int    `json:"classified"`
	}](t, createRR); createRR.Code != http.StatusOK || got.Label != "清纯" || got.Classified != 1 {
		t.Fatalf("create tag = %d %+v", createRR.Code, got)
	}
	if v, _ := cat.GetVideo(ctx, "v1"); len(v.Tags) != 1 || v.Tags[0] != "清纯" {
		t.Fatalf("v1 tags = %v", v.Tags)
	}

	// Update match rules classifies then unclassifies when rules change.
	tags, _ := cat.ListTags(ctx)
	tagIDStr := strconv.FormatInt(tags[0].ID, 10)
	if rr := doHandler(admin.handleUpdateTag, requestWithRouteParam(http.MethodPut, "/admin/api/tags/"+tagIDStr, "id", tagIDStr, strings.NewReader(`{"matchRules":{"keywords":["custom matching phrase"]}}`))); rr.Code != http.StatusOK {
		t.Fatalf("update tag = %d %s", rr.Code, rr.Body.String())
	}
	if v, _ := cat.GetVideo(ctx, "v2"); len(v.Tags) != 1 || v.Tags[0] != "清纯" {
		t.Fatalf("v2 after rule match = %v", v.Tags)
	}
	_ = doHandler(admin.handleUpdateTag, requestWithRouteParam(http.MethodPut, "/admin/api/tags/"+tagIDStr, "id", tagIDStr, strings.NewReader(`{"matchRules":{"keywords":["other"]}}`)))
	if v, _ := cat.GetVideo(ctx, "v2"); len(v.Tags) != 0 {
		t.Fatalf("v2 after rule removal = %v", v.Tags)
	}

	// Delete removes tag from videos.
	if rr := doHandler(admin.handleDeleteTag, requestWithRouteParam(http.MethodDelete, "/admin/api/tags/"+tagIDStr, "id", tagIDStr, nil)); rr.Code != http.StatusOK {
		t.Fatalf("delete tag = %d", rr.Code)
	}
	if v, _ := cat.GetVideo(ctx, "v1"); len(v.Tags) != 0 {
		t.Fatalf("v1 tags after delete = %v", v.Tags)
	}

	// Tag job handlers.
	if rr := doHandler(admin.handleStartTagRetag, httptest.NewRequest(http.MethodPost, "/admin/api/tags/retag", nil)); rr.Code != http.StatusAccepted {
		t.Fatalf("retag = %d", rr.Code)
	}
	if rr := doHandler(admin.handleTagJobStatus, httptest.NewRequest(http.MethodGet, "/admin/api/tags/jobs/status", nil)); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"processed":4`) {
		t.Fatalf("tag job status = %d %s", rr.Code, rr.Body.String())
	}
}

func TestAdminMergedVideoRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "a", Size: 100})
	seedVideo(t, cat, &catalog.Video{ID: "b", Size: 100})
	_ = cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: "b", CanonicalVideoID: "a"}})

	calls := 0
	a := AdminServer{Catalog: cat, OnDeleteMergedSource: func(ctx context.Context, id, rev string) error {
		return cat.RemoveMergedVideoSource(ctx, id, rev, func(context.Context, *catalog.Video) error { calls++; return nil })
	}}
	r := chi.NewRouter()
	r.Get("/merged-videos", a.handleMergedVideos)
	r.Get("/merged-videos/{id}", a.handleMergedVideo)
	r.Delete("/merged-videos/{id}/source", a.handleDeleteMergedSource)

	list := mustDecode[catalog.MergedVideoList](t, doReq(r, http.MethodGet, "/merged-videos?canonicalVideoId=a&sourceState=recorded&driveId=drive", ""))
	if list.Total != 1 || list.Items[0].VideoID != "b" {
		t.Fatalf("merged list = %+v", list)
	}
	if w := doReq(r, http.MethodGet, "/merged-videos?sourceState=invalid", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid sourceState = %d", w.Code)
	}
	if w := doReq(r, http.MethodGet, "/merged-videos/a", ""); w.Code != http.StatusNotFound {
		t.Fatalf("non-merged detail = %d", w.Code)
	}
	b := mustDecode[catalog.MergedVideo](t, doReq(r, http.MethodGet, "/merged-videos/b", ""))
	if b.SourceRevision == "" {
		t.Fatal("missing sourceRevision")
	}
	if w := doReq(r, http.MethodDelete, "/merged-videos/b/source", "{}"); w.Code != http.StatusBadRequest {
		t.Fatalf("missing revision = %d", w.Code)
	}
	if w := doReq(r, http.MethodDelete, "/merged-videos/b/source", `{"sourceRevision":"old"}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "source_revision_changed") {
		t.Fatalf("stale revision = %d %s", w.Code, w.Body.String())
	}
	for range 2 {
		if w := doReq(r, http.MethodDelete, "/merged-videos/b/source", `{"sourceRevision":"`+b.SourceRevision+`"}`); w.Code != http.StatusOK {
			t.Fatalf("delete merged source = %d", w.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("source removed %d times, want 1", calls)
	}
}

func TestAdminDuplicateReviewRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	for _, id := range []string{"a", "b", "c"} {
		seedVideo(t, cat, &catalog.Video{ID: id, Title: "title " + id, Size: 100, DurationSeconds: 300})
	}
	review := func(l, r string) dedupe.Review {
		return dedupe.Review{LeftID: l, RightID: r, Match: dedupe.Match{
			Stage: dedupe.StageSignature, Reason: dedupe.ReasonSignature, LeftID: l, RightID: r,
			Signature: &mediasig.Comparison{Verdict: mediasig.VerdictProbable, Windows: 4, MatchedWindows: 2, Frames: 20, MatchedFrames: 10, MedianDistance: 8},
		}}
	}
	_ = cat.ReplaceDuplicateReviews(ctx, []dedupe.Review{review("a", "b"), review("a", "c")})

	a := AdminServer{Catalog: cat, OnMergeDuplicateReview: cat.MergeDuplicateReview}
	r := chi.NewRouter()
	r.Get("/duplicate-reviews", a.handleDuplicateReviews)
	r.Post("/duplicate-reviews/merge", a.handleMergeDuplicateReview)
	r.Post("/duplicate-reviews/dismiss", a.handleDismissDuplicateReview)

	got := mustDecode[duplicateReviewList](t, doReq(r, http.MethodGet, "/duplicate-reviews?page=1&size=10", ""))
	if got.Total != 2 || got.Items[0].Evidence.Verdict != "probable" || got.Items[0].Evidence.MatchedWindows != 2 {
		t.Fatalf("reviews = %+v", got)
	}
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/duplicate-reviews/dismiss", `{"leftVideoId":"a"}`, http.StatusBadRequest},
		{"/duplicate-reviews/dismiss", `{"leftVideoId":"c","rightVideoId":"a"}`, http.StatusOK},
		{"/duplicate-reviews/dismiss", `{"leftVideoId":"a","rightVideoId":"c"}`, http.StatusNotFound},
		{"/duplicate-reviews/merge", `{"keepVideoId":"a","mergeVideoId":"c"}`, http.StatusNotFound},
		{"/duplicate-reviews/merge", `{"keepVideoId":"a"}`, http.StatusBadRequest},
		{"/duplicate-reviews/merge", `{"keepVideoId":"a","mergeVideoId":"b"}`, http.StatusOK},
	} {
		if w := doReq(r, http.MethodPost, tc.path, tc.body); w.Code != tc.want {
			t.Fatalf("%s %s = %d, want %d; body=%s", tc.path, tc.body, w.Code, tc.want, w.Body.String())
		}
	}
	if _, err := cat.GetMergedVideo(ctx, "b"); err != nil {
		t.Fatalf("b not merged: %v", err)
	}
	var after duplicateReviewList
	_ = json.Unmarshal(doReq(r, http.MethodGet, "/duplicate-reviews?page=1&size=10", "").Body.Bytes(), &after)
	if after.Total != 0 {
		t.Fatalf("remaining reviews = %d", after.Total)
	}
}
