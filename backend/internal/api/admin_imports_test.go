package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

type fakeRemoteUploadService struct {
	createInput mediaimport.CreateInput
	createJob   *catalog.RemoteUploadJob
	createErr   error
	listLimit   int
	listJobs    []*catalog.RemoteUploadJob
	cancelID    string
	cancelJob   *catalog.RemoteUploadJob
	cancelErr   error
}

func (f *fakeRemoteUploadService) Create(_ context.Context, in mediaimport.CreateInput) (*catalog.RemoteUploadJob, error) {
	f.createInput = in
	return f.createJob, f.createErr
}
func (f *fakeRemoteUploadService) List(_ context.Context, limit int) ([]*catalog.RemoteUploadJob, error) {
	f.listLimit = limit
	return f.listJobs, nil
}
func (f *fakeRemoteUploadService) Cancel(_ context.Context, id string) (*catalog.RemoteUploadJob, error) {
	f.cancelID = id
	return f.cancelJob, f.cancelErr
}

func TestAdminTelegramVideoFilterSurvivesCloudMigrationAndIgnoresTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_, _ = cat.TelegramPaused(ctx, 123)
	for i := int64(1); i <= 2; i++ {
		id := fmt.Sprintf("tg-%d", i)
		_ = cat.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: i, MessageID: i, ChatID: 42, SenderID: 42}, &catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: id, UniqueID: id, Size: 5}, id, id, 100)
		_ = cat.TransitionRemoteUploadJob(ctx, id, catalog.RemoteUploadQueued, catalog.RemoteUploadSaving)
		_ = cat.FinalizeRemoteUpload(ctx, id, &catalog.Video{ID: id, DriveID: "local-upload", FileID: id + ".mp4", FileName: id + ".mp4", Title: id, Size: 5}, nil, nil)
	}
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "cloud", Name: "Cloud", Kind: "webdav", RootID: "/", Status: "ok"})
	_ = cat.MigrateVideoToDrive(ctx, "tg-2", catalog.VideoDriveMigration{DriveID: "cloud", FileID: "remote-file"})
	tag, _ := cat.EnsureTag(ctx, "TG", "user")
	_, _ = cat.DeleteTag(ctx, tag.ID)
	seedVideo(t, cat, &catalog.Video{ID: "ordinary", DriveID: "local-upload", FileID: "ord.mp4", Tags: []string{"TG"}, Size: 5})

	a := &AdminServer{Catalog: cat}
	for _, tc := range []struct {
		query        string
		total, count int
		wantID       string
	}{
		{"sourceKind=telegram", 2, 2, ""},
		{"sourceKind=telegram&driveId=local-upload", 1, 1, "tg-1"},
		{"sourceKind=telegram&driveId=cloud", 1, 1, "tg-2"},
		{"sourceKind=telegram&keyword=tg-2", 1, 1, "tg-2"},
		{"sourceKind=telegram&size=1&page=2", 2, 1, ""},
		{"sourceKind=telegram&keyword=ordinary", 0, 0, ""},
	} {
		rr := doHandler(a.handleAdminListVideos, httptest.NewRequest(http.MethodGet, "/admin/api/videos?"+tc.query, nil))
		res := mustDecode[struct {
			Items []catalog.Video `json:"items"`
			Total int             `json:"total"`
		}](t, rr)
		if rr.Code != http.StatusOK || res.Total != tc.total || len(res.Items) != tc.count || (tc.wantID != "" && res.Items[0].ID != tc.wantID) {
			t.Fatalf("%s: %d %+v", tc.query, rr.Code, res)
		}
	}
	if rr := doHandler(a.handleAdminListVideos, httptest.NewRequest(http.MethodGet, "/admin/api/videos?sourceKind=unsupported", nil)); rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown sourceKind = %d, want 400", rr.Code)
	}
}

func TestImportJobsAPIPrivacyFilteringPaginationAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	_, _ = cat.TelegramPaused(ctx, 123)

	// Mix >1 page of active + terminal Telegram jobs and HTTP jobs, including private source fields.
	fixtures := []struct {
		state  string
		active bool
	}{
		{"queued", true}, {"completed", false}, {"downloading", true}, {"failed", false}, {"validating", true}, {"canceled", false}, {"saving", true},
	}
	wantIDs := map[string][]string{}
	var seq int64
	for batch := 0; batch < 6; batch++ {
		for _, fx := range fixtures {
			seq++
			id := fmt.Sprintf("tg-%d", seq)
			src := &catalog.TelegramSource{BotID: 123, SenderID: 42, FileID: "PRIVATE_" + id, UniqueID: "PRIVATE_U_" + id, FileName: "raw.mp4"}
			_ = cat.AcceptTelegramUpdate(ctx, catalog.TelegramReceipt{BotID: 123, UpdateID: seq, MessageID: seq, ChatID: 42, SenderID: 42}, src, id, id, 100)
			if fx.state != catalog.RemoteUploadQueued {
				_ = cat.TransitionRemoteUploadJob(ctx, id, catalog.RemoteUploadQueued, fx.state)
			}
			wantIDs[""] = append(wantIDs[""], id)
			wantIDs[fx.state] = append(wantIDs[fx.state], id)
			if fx.active {
				wantIDs["active"] = append(wantIDs["active"], id)
			}
		}
		_, _ = cat.CreateRemoteUploadJob(ctx, fmt.Sprintf("http-%d", batch), "https://example.com/v.mp4", "ex", "HTTP", nil)
	}

	srv := &AdminServer{Catalog: cat}
	// Privacy + cursor pagination + state filter before pagination.
	for _, filter := range []string{"", "active", "failed"} {
		want := append([]string(nil), wantIDs[filter]...)
		slices.Reverse(want)
		q := url.Values{"source": {"telegram"}, "state": {filter}}
		for offset := 0; ; offset += 30 {
			rr := doHandler(srv.handleImportList, httptest.NewRequest(http.MethodGet, "/admin/api/import-jobs?"+q.Encode(), nil))
			if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "PRIVATE") || strings.Contains(rr.Body.String(), "sourcePayload") {
				t.Fatalf("filter=%q offset=%d: %d %s", filter, offset, rr.Code, rr.Body.String())
			}
			jobs := mustDecode[[]ImportJobDTO](t, rr)
			if wantLen := min(30, len(want)-offset); len(jobs) != wantLen {
				t.Fatalf("filter=%q offset=%d len=%d want=%d", filter, offset, len(jobs), wantLen)
			}
			for i, job := range jobs {
				if job.ID != want[offset+i] || job.SenderID != "42" {
					t.Fatalf("filter=%q idx=%d got=%+v want=%s", filter, offset+i, job, want[offset+i])
				}
			}
			if len(jobs) < 30 {
				break
			}
			q.Set("before", jobs[len(jobs)-1].Sequence)
		}
	}

	// Valid limits & invalid query rejection.
	for _, tc := range []struct {
		limit string
		count int
	}{{"", 30}, {"1", 1}, {"100", len(wantIDs[""])}} {
		jobs := mustDecode[[]ImportJobDTO](t, doHandler(srv.handleImportList, httptest.NewRequest(http.MethodGet, "/admin/api/import-jobs?source=telegram&limit="+tc.limit, nil)))
		if len(jobs) != tc.count {
			t.Fatalf("limit=%q got=%d want=%d", tc.limit, len(jobs), tc.count)
		}
	}
	for _, badQuery := range []string{"state=unknown", "limit=0", "limit=-1", "limit=101", "limit=1.5"} {
		if rr := doHandler(srv.handleImportList, httptest.NewRequest(http.MethodGet, "/admin/api/import-jobs?source=telegram&"+badQuery, nil)); rr.Code != http.StatusBadRequest {
			t.Fatalf("bad query %s = %d, want 400", badQuery, rr.Code)
		}
	}
}

func TestRemoteUploadCreateValidationAndRedaction(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	_, _ = cat.CreateTagAndClassify(context.Background(), "奶子", "user")
	now := time.Now()
	svc := &fakeRemoteUploadService{
		createJob: &catalog.RemoteUploadJob{
			ID: "remote-1", SourceURL: "https://cdn.example/video.mp4?token=secret",
			SourceLabel: "cdn.example/video.mp4", RequestedTitle: "标题", Tags: []string{"奶子"},
			State: catalog.RemoteUploadQueued, CreatedAt: now, UpdatedAt: now,
		},
	}
	srv := &Server{Catalog: cat, RemoteUploads: svc}

	rr := doHandler(srv.handleCreateRemoteUpload, httptest.NewRequest(http.MethodPost, "/admin/api/upload/remote", strings.NewReader(`{"url":"https://cdn.example/video.mp4?token=secret","title":"标题","tags":["奶子"]}`)))
	if rr.Code != http.StatusAccepted || strings.Contains(rr.Body.String(), "token") || strings.Contains(rr.Body.String(), "secret") || strings.Contains(rr.Body.String(), "sourceURL") {
		t.Fatalf("create = %d %s", rr.Code, rr.Body.String())
	}
	if dto := mustDecode[RemoteUploadJobDTO](t, rr); dto.ID != "remote-1" || dto.SourceLabel != "cdn.example/video.mp4" || !dto.CanCancel || svc.createInput.Title != "标题" {
		t.Fatalf("dto=%+v input=%+v", dto, svc.createInput)
	}

	// Rejects unknown fields, unsupported tags, trailing JSON, and oversized body.
	for name, body := range map[string]string{
		"unknown field":   `{"url":"https://example.com/a.mp4","extra":true}`,
		"unsupported tag": `{"url":"https://example.com/a.mp4","tags":["不存在"]}`,
		"trailing JSON":   `{"url":"https://example.com/a.mp4"} {}`,
		"oversized":       `{"url":"https://example.com/` + strings.Repeat("a", maxRemoteUploadRequestBytes) + `.mp4"}`,
	} {
		if r := doHandler(srv.handleCreateRemoteUpload, httptest.NewRequest(http.MethodPost, "/admin/api/upload/remote", strings.NewReader(body))); r.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", name, r.Code)
		}
	}

	// Service error on 500 never exposes upstream URL/token.
	svc.createErr = errors.New(`Get "https://cdn.example/video.mp4?token=secret": dial failed`)
	errRR := doHandler(srv.handleCreateRemoteUpload, httptest.NewRequest(http.MethodPost, "/admin/api/upload/remote", strings.NewReader(`{"url":"https://cdn.example/video.mp4?token=secret"}`)))
	if errRR.Code != http.StatusInternalServerError || strings.Contains(errRR.Body.String(), "token") || strings.Contains(errRR.Body.String(), "secret") {
		t.Fatalf("error redaction = %d %s", errRR.Code, errRR.Body.String())
	}
}

func TestRemoteUploadListAndCancel(t *testing.T) {
	t.Parallel()
	now := time.Now()
	job := &catalog.RemoteUploadJob{ID: "remote-1", SourceLabel: "cdn.example/v.mp4", State: catalog.RemoteUploadDownloading, CreatedAt: now, UpdatedAt: now}
	svc := &fakeRemoteUploadService{listJobs: []*catalog.RemoteUploadJob{job}, cancelJob: job}
	srv := &Server{RemoteUploads: svc}

	if rr := doHandler(srv.handleListRemoteUploads, httptest.NewRequest(http.MethodGet, "/admin/api/upload/remote?limit=7", nil)); rr.Code != http.StatusOK || svc.listLimit != 7 {
		t.Fatalf("list = %d limit=%d", rr.Code, svc.listLimit)
	}
	cancelReq := requestWithRouteParam(http.MethodPost, "/admin/api/upload/remote/remote-1/cancel", "jobId", "remote-1", nil)
	if rr := doHandler(srv.handleCancelRemoteUpload, cancelReq); rr.Code != http.StatusOK || svc.cancelID != "remote-1" {
		t.Fatalf("cancel = %d id=%q", rr.Code, svc.cancelID)
	}
	svc.cancelErr = catalog.ErrRemoteUploadTerminal
	if rr := doHandler(srv.handleCancelRemoteUpload, cancelReq); rr.Code != http.StatusConflict {
		t.Fatalf("terminal cancel = %d, want 409", rr.Code)
	}
	svc.cancelErr = sql.ErrNoRows
	if rr := doHandler(srv.handleCancelRemoteUpload, cancelReq); rr.Code != http.StatusNotFound {
		t.Fatalf("missing cancel = %d, want 404", rr.Code)
	}
}
