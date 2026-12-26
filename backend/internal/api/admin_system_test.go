package api

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/frontend"
	"github.com/nianzhibai/91/backend/internal/httpapi"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

func TestHandleCheckUpdate(t *testing.T) {
	t.Parallel()
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			http.Error(w, "missing user agent", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tag_name": "v0.2.0",
			"html_url": "https://github.com/nianzhibai/91/releases/tag/v0.2.0",
			"body":     "## Changes",
		})
	}))
	t.Cleanup(releaseSrv.Close)

	versionFile := filepath.Join(t.TempDir(), ".version")
	if err := os.WriteFile(versionFile, []byte("v0.1.0\n2026-05-29\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, imgVer, fileVer, wantCurrent string
		wantUpdate                         bool
	}{
		{"new release from file", "", versionFile, "v0.1.0", true},
		{"image version overrides file", "v0.2.0", versionFile, "v0.2.0", false},
		{"new release from image", "v0.1.0", "", "v0.1.0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := doHandler((&AdminServer{VersionFilePath: tc.fileVer, ImageVersion: tc.imgVer, ReleaseAPIURL: releaseSrv.URL}).handleCheckUpdate,
				httptest.NewRequest(http.MethodGet, "/admin/api/update/check", nil))
			got := mustDecode[updateCheckDTO](t, rr)
			if rr.Code != http.StatusOK || got.CurrentVersion != tc.wantCurrent || got.LatestVersion != "v0.2.0" ||
				got.HasUpdate != tc.wantUpdate || got.ReleaseURL == "" || got.ReleaseNotes != "## Changes" {
				t.Fatalf("got = %+v (status=%d)", got, rr.Code)
			}
		})
	}
}

func frontendArchive(t *testing.T, name, version string) []byte {
	t.Helper()
	manifest := frontend.Manifest{FormatVersion: 1, Name: name, Version: version, APIMin: "2.0.0", APIMax: "3.0.0"}
	meta, _ := json.Marshal(manifest)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for file, body := range map[string]string{
		"frontend.json": string(meta),
		"index.html":    `<script src="` + manifest.BaseURL() + `assets/app.js"></script>`,
		"assets/app.js": name + version,
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, body)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestFrontendManagementAddsSwitchesUploadsAndUpdates(t *testing.T) {
	versions := map[string][]byte{"1.2.0": frontendArchive(t, "test-web", "1.2.0"), "1.3.0": frontendArchive(t, "test-web", "1.3.0")}
	origTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origTransport })
	latest, failDownload := "1.2.0", false
	var requests []string
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.String())
		var body string
		switch r.URL.String() {
		case "https://api.github.com/repos/community/web/releases/latest":
			body = `{"tag_name":"v` + latest + `","assets":[{"name":"frontend.tar.gz","browser_download_url":"https://github.com/archive"},{"name":"frontend.tar.gz.sha256","browser_download_url":"https://github.com/checksum"}]}`
		case "https://github.com/checksum":
			body = fmt.Sprintf("%x  %s", sha256.Sum256(versions[latest]), frontend.ArchiveName)
		case "https://github.com/archive":
			if failDownload {
				return nil, errors.New("download failed")
			}
			body = string(versions[latest])
		default:
			t.Errorf("unexpected release request: %s", r.URL)
			body = "{}"
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	manager, err := frontend.New(t.TempDir(), "", httpapi.Version)
	if err != nil {
		t.Fatal(err)
	}
	server := &AdminServer{Frontend: manager}
	active := func(items []frontend.Frontend) string {
		for _, item := range items {
			if item.Active {
				return item.Name + "@" + item.Version
			}
		}
		return ""
	}
	call := func(fn http.HandlerFunc, method, path string, body io.Reader) (int, []frontend.Frontend) {
		t.Helper()
		rr := doHandler(fn, httptest.NewRequest(method, path, body))
		if rr.Code != http.StatusOK {
			return rr.Code, nil
		}
		if rr.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s missing no-store", method, path)
		}
		return rr.Code, mustDecode[FrontendList](t, rr).Frontends
	}

	code, list := call(server.handleFrontendInstall, http.MethodPost, "/admin/api/frontend/install", strings.NewReader(`{"repository":"https://github.com/community/web.git"}`))
	if code != http.StatusOK || active(list) != "test-web@1.2.0" || list[0].Repository != "https://github.com/community/web" {
		t.Fatalf("install = %d %+v", code, list)
	}
	for _, invalid := range []string{`{"repository":"community/web"}`, `{"repository":"https://github.com/community/web","version":"v1.0.0"}`, `{}`} {
		if c, _ := call(server.handleFrontendInstall, http.MethodPost, "/admin/api/frontend/install", strings.NewReader(invalid)); c != http.StatusBadRequest {
			t.Fatalf("accepted %s: %d", invalid, c)
		}
	}

	code, list = call(server.handleFrontendUpload, http.MethodPost, "/admin/api/frontend/upload", bytes.NewReader(frontendArchive(t, "local", "0.1.0")))
	if code != http.StatusOK || active(list) != "local@0.1.0" || len(list) != 2 {
		t.Fatalf("upload = %d %+v", code, list)
	}
	if c, _ := call(server.handleFrontendUpload, http.MethodPost, "/admin/api/frontend/upload", strings.NewReader("bad")); c != http.StatusBadRequest {
		t.Fatalf("bad upload = %d", c)
	}

	before := len(requests)
	code, list = call(server.handleFrontendActivate, http.MethodPost, "/admin/api/frontend/activate", strings.NewReader(`{"id":"test-web@1.2.0"}`))
	if code != http.StatusOK || active(list) != "test-web@1.2.0" || len(requests) != before {
		t.Fatalf("offline activate = %d reqs=%v", code, requests[before:])
	}
	if c, _ := call(server.handleFrontendActivate, http.MethodPost, "/admin/api/frontend/activate", strings.NewReader(`{"id":"missing@1.0.0"}`)); c != http.StatusBadRequest {
		t.Fatalf("missing activate = %d", c)
	}

	latest = "1.3.0"
	updRR := doHandler(server.handleFrontendUpdates, httptest.NewRequest(http.MethodGet, "/admin/api/frontend/updates", nil))
	if updRR.Code != http.StatusOK || strings.TrimSpace(updRR.Body.String()) != `{"updates":[{"name":"test-web","version":"1.3.0"}]}` {
		t.Fatalf("updates = %d %s", updRR.Code, updRR.Body.String())
	}

	failDownload = true
	if c, _ := call(server.handleFrontendInstall, http.MethodPost, "/admin/api/frontend/install", strings.NewReader(`{"repository":"https://github.com/community/web"}`)); c != http.StatusBadRequest {
		t.Fatalf("failed download = %d", c)
	}
	if _, list = call(server.handleFrontendList, http.MethodGet, "/admin/api/frontend", nil); active(list) != "test-web@1.2.0" {
		t.Fatalf("failed download changed active: %+v", list)
	}
	failDownload = false
	if code, list = call(server.handleFrontendInstall, http.MethodPost, "/admin/api/frontend/install", strings.NewReader(`{"repository":"https://github.com/community/web"}`)); code != http.StatusOK || active(list) != "test-web@1.3.0" {
		t.Fatalf("update = %d %+v", code, list)
	}
}

func TestAdminYTDLPStatusCookiesRetryAndUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\nytdlp:\n  enabled: true\n  proxy: http://user:SUPER_SECRET@proxy.example:7890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "2099.01.01",
			"html_url": "https://github.com/yt-dlp/yt-dlp/releases/tag/2099.01.01",
			"assets":   []map[string]string{},
		})
	}))
	defer releaseSrv.Close()

	cat := openTestCatalog(t)
	svc := ytdlp.NewService(ytdlp.ServiceConfig{Catalog: cat, ConfigManager: cfgManager, ReleaseAPIURL: releaseSrv.URL, HTTPClient: releaseSrv.Client()})
	mgr, err := mediaimport.New(mediaimport.Config{Catalog: cat, UploadDir: filepath.Join(root, "uploads"), YTDLPSource: svc})
	if err != nil {
		t.Fatal(err)
	}

	admin := &AdminServer{Catalog: cat, YTDLP: svc, Imports: mgr}
	r := chi.NewRouter()
	r.Get("/ytdlp/status", admin.handleYTDLPStatus)
	r.Put("/ytdlp/cookies/{domain}", admin.handlePutYTDLPCookie)
	r.Delete("/ytdlp/cookies/{domain}", admin.handleDeleteYTDLPCookie)
	r.Get("/ytdlp/update/check", admin.handleYTDLPCheckUpdate)
	r.Post("/ytdlp/update", admin.handleYTDLPUpdate)
	r.Get("/import-jobs", admin.handleImportList)
	r.Post("/import-jobs/{jobId}/retry", admin.handleImportRetry)

	cookieBody := `{"content":"# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\tPRIVATE_COOKIE_SECRET\n"}`
	if rr := doReq(r, http.MethodPut, "/ytdlp/cookies/youtube.com", cookieBody); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "PRIVATE_COOKIE_SECRET") {
		t.Fatalf("save cookie = %d %s", rr.Code, rr.Body.String())
	}
	statusRR := doReq(r, http.MethodGet, "/ytdlp/status", "")
	if st := mustDecode[ytdlp.Status](t, statusRR); statusRR.Code != http.StatusOK || !st.Enabled || len(st.Cookies) != 1 ||
		strings.Contains(statusRR.Body.String(), "SUPER_SECRET") || strings.Contains(statusRR.Body.String(), "PRIVATE_COOKIE_SECRET") {
		t.Fatalf("status = %d %+v", statusRR.Code, st)
	}

	// Failed yt-dlp job appears under both telegram and ytdlp filters and can be retried.
	if err := cat.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 1, ChatID: 42, MessageID: 1, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://x.com/u/status/1"},
		"ytdlp-retry-1", "X", 100,
	); err != nil {
		t.Fatal(err)
	}
	_ = cat.FailRemoteUploadJob(ctx, "ytdlp-retry-1", "transient")
	for _, src := range []string{"telegram", "ytdlp"} {
		jobs := mustDecode[[]ImportJobDTO](t, doReq(r, http.MethodGet, "/import-jobs?source="+src, ""))
		if len(jobs) != 1 || !jobs[0].CanRetry || jobs[0].SenderID != "42" {
			t.Fatalf("source=%s jobs=%+v", src, jobs)
		}
	}
	if rr := doReq(r, http.MethodPost, "/import-jobs/ytdlp-retry-1/retry", ""); rr.Code != http.StatusNoContent {
		t.Fatalf("retry = %d", rr.Code)
	}
	if job, err := cat.GetRemoteUploadJob(ctx, "ytdlp-retry-1"); err != nil || job.State != catalog.RemoteUploadQueued {
		t.Fatalf("retried job = %+v err=%v", job, err)
	}
	if rr := doReq(r, http.MethodDelete, "/ytdlp/cookies/youtube.com", ""); rr.Code != http.StatusNoContent {
		t.Fatalf("delete cookie = %d", rr.Code)
	}

	// Update check succeeds; update without release assets returns 502.
	checkRR := doReq(r, http.MethodGet, "/ytdlp/update/check", "")
	if chk := mustDecode[ytdlp.UpdateCheck](t, checkRR); checkRR.Code != http.StatusOK || chk.LatestVersion != "2099.01.01" || !chk.HasUpdate {
		t.Fatalf("update check = %d %+v", checkRR.Code, chk)
	}
	if rr := doReq(r, http.MethodPost, "/ytdlp/update", ""); rr.Code != http.StatusBadGateway {
		t.Fatalf("update without assets = %d, want 502", rr.Code)
	}
}

func newAdminLogsTestStore(t *testing.T) *applog.Store {
	t.Helper()
	store, err := applog.Open(applog.StoreConfig{
		Directory: t.TempDir(), MaxTotalSizeBytes: 4 << 20, RetentionDays: 14,
		LevelFunc: func() applog.Level { return applog.LevelInfo },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestHandleLogsQueryMetaExportAndClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newAdminLogsTestStore(t)
	appendRec := func(rec applog.Record) {
		t.Helper()
		if _, err := store.Append(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	appendRec(applog.Record{Source: applog.SourceApp, Level: applog.LevelInfo, Component: "scan", DriveID: "d1", Message: "ready"})
	appendRec(applog.Record{Source: applog.SourceApp, Level: applog.LevelError, Component: "scan", DriveID: "d1", Message: "failed first"})
	appendRec(applog.Record{Source: applog.SourceHTTP, Level: applog.LevelError, HTTP: &applog.HTTPRecord{Method: applog.MethodPOST, Path: "/api/drives", Status: 502, DurationMs: 1200}})
	appendRec(applog.Record{Source: applog.SourceApp, Level: applog.LevelError, Component: "scan", DriveID: "d1", Message: "failed latest"})
	appendRec(applog.Record{Source: applog.SourceApp, Level: applog.LevelError, Component: applog.ComponentMedia, DriveID: "d1", Message: "media failed"})

	srv := &AdminServer{Logs: store}
	rr := doHandler(srv.handleLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs?source=app&level=error&component=scan&driveId=d1&q=failed&limit=1", nil))
	if snap := mustDecode[applog.Snapshot](t, rr); rr.Code != http.StatusOK || rr.Header().Get("Cache-Control") != "no-store" ||
		!snap.HasMore || len(snap.Entries) != 1 || snap.Entries[0].Message != "failed latest" || snap.NextBefore == 0 {
		t.Fatalf("filtered logs = %d %+v", rr.Code, snap)
	}

	// Comma-separated component filter including legacy alias "preview" -> media.
	multiSnap := mustDecode[applog.Snapshot](t, doHandler(srv.handleLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs?source=app&level=error&component=scan,preview", nil)))
	if len(multiSnap.Entries) != 3 {
		t.Fatalf("multi-component entries = %d, want 3", len(multiSnap.Entries))
	}
	httpSnap := mustDecode[applog.Snapshot](t, doHandler(srv.handleLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs?source=http&method=POST&status=5xx&minDurationMs=1000", nil)))
	if len(httpSnap.Entries) != 1 || httpSnap.Entries[0].HTTP.Status != 502 {
		t.Fatalf("http filter = %+v", httpSnap)
	}

	// Meta + text/JSONL export + clear.
	meta := mustDecode[applog.Meta](t, doHandler(srv.handleLogsMeta, httptest.NewRequest(http.MethodGet, "/admin/api/logs/meta", nil)))
	if meta.TotalCount != 5 || meta.Level != applog.LevelInfo {
		t.Fatalf("meta = %+v", meta)
	}
	textRR := doHandler(srv.handleExportLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs/export?level=error&format=text", nil))
	if textRR.Code != http.StatusOK || !strings.Contains(textRR.Header().Get("Content-Disposition"), "runtime-logs.log") || strings.Count(textRR.Body.String(), "failed") != 3 {
		t.Fatalf("text export = %d hdr=%q body=%s", textRR.Code, textRR.Header().Get("Content-Disposition"), textRR.Body.String())
	}
	jsonlRR := doHandler(srv.handleExportLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs/export?format=jsonl", nil))
	if jsonlRR.Code != http.StatusOK || !strings.Contains(jsonlRR.Header().Get("Content-Disposition"), "runtime-logs.jsonl") || len(strings.Split(strings.TrimSpace(jsonlRR.Body.String()), "\n")) != 5 {
		t.Fatalf("jsonl export = %d body=%s", jsonlRR.Code, jsonlRR.Body.String())
	}
	if clrRR := doHandler(srv.handleClearLogs, httptest.NewRequest(http.MethodDelete, "/admin/api/logs", nil)); clrRR.Code != http.StatusOK {
		t.Fatalf("clear = %d", clrRR.Code)
	}
	if after, _ := store.Query(ctx, applog.Query{Limit: 10}); len(after.Entries) != 0 {
		t.Fatalf("logs remain after clear: %+v", after)
	}
}

func TestHandleLogStreamSSEAndResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newAdminLogsTestStore(t)
	_, _ = store.Append(ctx, applog.Record{Level: applog.LevelError, Component: "scan", Message: "first"})
	id2, _ := store.Append(ctx, applog.Record{Level: applog.LevelError, Component: "scan", Message: "catch-up"})

	server := httptest.NewServer(http.HandlerFunc((&AdminServer{Logs: store}).handleLogStream))
	defer server.Close()

	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, server.URL+"?level=error&component=scan", nil)
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE headers = %d %v", resp.StatusCode, resp.Header)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		store.Submit(applog.Record{Level: applog.LevelInfo, Component: "scan", Message: "filtered"})
		store.Submit(applog.Record{Level: applog.LevelError, Component: "scan", Message: "live-event"})
	}()

	scanner := bufio.NewScanner(resp.Body)
	if !scanner.Scan() || scanner.Text() != ": connected" {
		t.Fatalf("first SSE frame = %q err=%v", scanner.Text(), scanner.Err())
	}
	var received []applog.Record
	for scanner.Scan() {
		if line := scanner.Text(); strings.HasPrefix(line, "data: ") {
			var rec applog.Record
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &rec); err != nil {
				t.Fatal(err)
			}
			received = append(received, rec)
			if len(received) == 2 {
				break
			}
		}
	}
	if len(received) != 2 || received[0].ID != id2 || received[0].Message != "catch-up" || received[1].Message != "live-event" {
		t.Fatalf("SSE events = %+v", received)
	}
}

func TestHandleLogsValidationUnavailableAndWriteErr(t *testing.T) {
	if rr := doHandler((&AdminServer{}).handleLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs", nil)); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil store = %d, want 503", rr.Code)
	}
	store := newAdminLogsTestStore(t)
	srv := &AdminServer{Logs: store}
	for _, q := range []string{"?limit=0", "?limit=5001", "?before=5&after=1", "?source=fs", "?level=verbose", "?method=TRACE", "?status=999", "?from=invalid", "?from=2026-09-10T00:00:00Z&to=2026-09-09T00:00:00Z", "?q=" + strings.Repeat("x", 201)} {
		if rr := doHandler(srv.handleLogs, httptest.NewRequest(http.MethodGet, "/admin/api/logs"+q, nil)); rr.Code != http.StatusBadRequest {
			t.Fatalf("query %s = %d, want 400", q, rr.Code)
		}
	}

	rt, err := applog.OpenRuntime(applog.RuntimeConfig{Directory: t.TempDir(), Level: applog.LevelInfo, ConsoleWriter: &bytes.Buffer{}, FileEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	prev := slog.Default()
	slog.SetDefault(rt.Logger())
	defer slog.SetDefault(prev)

	r := httptest.NewRequest(http.MethodGet, "/admin/api/drives", nil)
	r = r.WithContext(applog.WithFields(r.Context(), applog.Fields{RequestID: "request-1"}))
	writeErr(httptest.NewRecorder(), r, http.StatusInternalServerError, errors.New("database is locked"))
	res, err := rt.Store().Query(context.Background(), applog.Query{Levels: []applog.Level{applog.LevelError}, Limit: 10})
	if err != nil || len(res.Entries) != 1 || res.Entries[0].Error != "database is locked" || res.Entries[0].RequestID != "request-1" {
		t.Fatalf("writeErr log = %+v err=%v", res, err)
	}
}
