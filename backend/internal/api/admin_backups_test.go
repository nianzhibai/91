package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
)

type flushRecorder struct {
	*httptest.ResponseRecorder
	flushed bool
}

func (r *flushRecorder) Flush() { r.flushed = true }

func newTestBackupManager(t *testing.T) (*backup.Manager, string) {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{Storage: config.Storage{
		DataDir:         root,
		DBPath:          filepath.Join(root, "91.db"),
		LocalPreviewDir: filepath.Join(root, "previews"),
	}}
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("storage: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := backup.NewManager(backup.Config{Catalog: cat, AppConfig: cfg, ConfigPath: configPath, AppVersion: "v1.0.0"})
	if err != nil {
		_ = cat.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		manager.Close()
		_ = cat.Close()
	})
	return manager, root
}

func TestWriteRestoreAcceptedCompactsLargeManifestBeforeRestart(t *testing.T) {
	t.Parallel()
	response := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	report := backup.ValidationReport{
		Manifest: backup.Manifest{Files: []backup.ManifestFile{
			{Path: "payload/very-large-file-1.mp4", Size: 1},
			{Path: "payload/very-large-file-2.mp4", Size: 2},
		}},
		Warnings: make([]string, maxRestoreResponseMessages+1),
	}

	writeRestoreAccepted(response, true, report)

	if response.Code != http.StatusAccepted || !response.flushed || strings.Contains(response.Body.String(), "very-large-file") {
		t.Fatalf("restore accepted = %d flushed=%v body=%q", response.Code, response.flushed, response.Body.String())
	}
	result := mustDecode[backup.RestoreResult](t, response.ResponseRecorder)
	if len(result.Report.Manifest.Files) != 0 || len(result.Report.Warnings) != maxRestoreResponseMessages {
		t.Fatalf("compacted report = files:%d warnings:%d", len(result.Report.Manifest.Files), len(result.Report.Warnings))
	}
}

func TestBackupDownloadSupportsRangeAndSecurityHeaders(t *testing.T) {
	t.Parallel()
	manager, root := newTestBackupManager(t)
	name := "video-site-91-full-20260730-120000.zip"
	if err := os.WriteFile(filepath.Join(root, "backups", name), []byte("0123456789abcdefghijklmnopqrstuvwxyz"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/admin/api/backups/{id}/download", (&AdminServer{Backups: manager}).handleDownloadBackup)
	req := httptest.NewRequest(http.MethodGet, "/admin/api/backups/video-site-91-full-20260730-120000/download", nil)
	req.Header.Set("Range", "bytes=5-9")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)

	if rr.Code != http.StatusPartialContent || rr.Body.String() != "56789" ||
		rr.Header().Get("Cache-Control") != "no-store" ||
		rr.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rr.Header().Get("Content-Disposition") != `attachment; filename="`+name+`"` {
		t.Fatalf("download = %d body=%q headers=%v", rr.Code, rr.Body.String(), rr.Header())
	}
}

func TestBackupCreateAndRestoreValidation(t *testing.T) {
	t.Parallel()
	manager, _ := newTestBackupManager(t)
	server := &AdminServer{Backups: manager}
	r := chi.NewRouter()
	r.Post("/admin/api/backups", server.handleCreateBackup)
	r.Post("/admin/api/backups/{id}/restore", server.handleRestoreBackup)

	for _, body := range []string{`{}`, `{"userConfig":true}`} {
		if rr := doReq(r, http.MethodPost, "/admin/api/backups", body); rr.Code != http.StatusBadRequest {
			t.Fatalf("invalid create %s = %d, want 400", body, rr.Code)
		}
	}
	// Confirmation alone passes request validation and reaches missing-backup 404 lookup.
	if rr := doReq(r, http.MethodPost, "/admin/api/backups/missing/restore", `{"confirmation":"确认恢复"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("restore missing = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}
