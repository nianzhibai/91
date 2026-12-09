package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

func TestAdminYTDLPStatusCookiesAndRetry(t *testing.T) {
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
	c := openRemoteUploadAPICatalog(t)
	svc := ytdlp.NewService(ytdlp.ServiceConfig{Catalog: c, ConfigManager: cfgManager})
	mgr, err := mediaimport.New(mediaimport.Config{Catalog: c, UploadDir: filepath.Join(root, "uploads"), YTDLPSource: svc})
	if err != nil {
		t.Fatal(err)
	}

	admin := &AdminServer{Catalog: c, YTDLP: svc, Imports: mgr}
	r := chi.NewRouter()
	r.Get("/ytdlp/status", admin.handleYTDLPStatus)
	r.Put("/ytdlp/cookies/{domain}", admin.handlePutYTDLPCookie)
	r.Delete("/ytdlp/cookies/{domain}", admin.handleDeleteYTDLPCookie)
	r.Get("/import-jobs", admin.handleImportList)
	r.Post("/import-jobs/{jobId}/retry", admin.handleImportRetry)

	cookieBody := `{"content":"# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t0\tSID\tPRIVATE_COOKIE_SECRET\n"}`
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/ytdlp/cookies/youtube.com", strings.NewReader(cookieBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("save cookie status=%d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "PRIVATE_COOKIE_SECRET") {
		t.Fatal("cookie upload response leaked secret")
	}

	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/ytdlp/status", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "SUPER_SECRET") || strings.Contains(rr.Body.String(), "PRIVATE_COOKIE_SECRET") {
		t.Fatal("ytdlp status leaked proxy or cookie secret")
	}
	var st ytdlp.Status
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil || !st.Enabled || len(st.Cookies) != 1 || st.Cookies[0].Domain != "youtube.com" {
		t.Fatalf("unexpected ytdlp status: %+v err=%v", st, err)
	}

	// Queue and fail a yt-dlp job, verify it appears under both source=telegram and source=ytdlp, then retry it.
	if err := c.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 1, ChatID: 42, MessageID: 1, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://x.com/u/status/1"},
		"ytdlp-retry-1", "X", 100,
	); err != nil {
		t.Fatal(err)
	}
	if err := c.FailRemoteUploadJob(ctx, "ytdlp-retry-1", "临时错误"); err != nil {
		t.Fatal(err)
	}

	for _, source := range []string{"telegram", "ytdlp"} {
		rr = httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/import-jobs?source="+source, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("source=%s status=%d body=%s", source, rr.Code, rr.Body.String())
		}
		var jobs []ImportJobDTO
		if err := json.Unmarshal(rr.Body.Bytes(), &jobs); err != nil || len(jobs) != 1 || !jobs[0].CanRetry || jobs[0].SenderID != "42" {
			t.Fatalf("source=%s jobs=%+v err=%v", source, jobs, err)
		}
	}

	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/import-jobs/ytdlp-retry-1/retry", nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("retry status=%d body=%s", rr.Code, rr.Body.String())
	}
	job, err := c.GetRemoteUploadJob(ctx, "ytdlp-retry-1")
	if err != nil || job.State != catalog.RemoteUploadQueued {
		t.Fatalf("retried job state=%+v err=%v", job, err)
	}

	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/ytdlp/cookies/youtube.com", nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete cookie status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAdminYTDLPUpdateEndpoints(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\nytdlp:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "2099.01.01",
			"html_url": "https://github.com/yt-dlp/yt-dlp/releases/tag/2099.01.01",
			"assets":   []map[string]string{},
		})
	}))
	defer releaseSrv.Close()

	svc := ytdlp.NewService(ytdlp.ServiceConfig{
		ConfigManager: cfgManager,
		ReleaseAPIURL: releaseSrv.URL,
		HTTPClient:    releaseSrv.Client(),
	})
	admin := &AdminServer{YTDLP: svc}
	r := chi.NewRouter()
	r.Get("/ytdlp/update/check", admin.handleYTDLPCheckUpdate)
	r.Post("/ytdlp/update", admin.handleYTDLPUpdate)

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/ytdlp/update/check", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("check update status=%d body=%s", rr.Code, rr.Body.String())
	}
	var check ytdlp.UpdateCheck
	if err := json.Unmarshal(rr.Body.Bytes(), &check); err != nil || check.LatestVersion != "2099.01.01" || !check.HasUpdate {
		t.Fatalf("unexpected check update response: %+v err=%v", check, err)
	}

	rr = httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/ytdlp/update", nil))
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when release lacks binary/checksum assets, got %d %s", rr.Code, rr.Body.String())
	}
}
