package integration_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func TestRestoredPreviewServesWithRelativeTargetStorageConfig(t *testing.T) {
	for _, scenario := range []struct{ name, sourceDBDir, targetDBDir string }{
		{"default-to-default", "", ""},
		{"default-to-separate", "", "./fast-db"},
		{"separate-to-default", "./source-db", ""},
		{"separate-to-separate", "./source-db", "./fast-db"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			testRestoredPreviewWithDatabaseDirectories(t, scenario.sourceDBDir, scenario.targetDBDir)
		})
	}
}

func testRestoredPreviewWithDatabaseDirectories(t *testing.T, sourceDBDir, targetDBDir string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	// Seed source with legacy video-site.db name to confirm backups restore into 91.db.
	sourceRoot := filepath.Join(root, "source")
	sourceCfg := relativeStorageConfig(sourceDBDir)
	sourceStorage := mustResolveStorage(t, sourceCfg.Storage, sourceRoot)
	sourceStorage.DBPath = filepath.Join(sourceStorage.DBDir, "video-site.db")
	sourceCat, sourceMgr := openBackupNode(t, sourceRoot, sourceCfg, sourceStorage)

	previewRef := "nested/" + mediaasset.PreviewFilename("video-1")
	mustWriteBytes(t, filepath.Join(sourceStorage.LocalPreviewDir, previewRef), []byte("restored-preview"), 0o644)
	now := time.Now()
	if err := sourceCat.UpsertVideo(ctx, &catalog.Video{
		ID: "video-1", DriveID: "drive-1", FileID: "file-1", Title: "Restored video",
		PreviewLocal: previewRef, PreviewStatus: "ready", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(filepath.Dir(sourceStorage.LocalPreviewDir), "crawler-scripts", "demo.py")
	mustWriteBytes(t, scriptPath, []byte("CRAWLER_NAME = 'Restored crawler'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"), 0o600)
	if err := sourceCat.UpsertDrive(ctx, &catalog.Drive{
		ID: "crawler", Kind: "scriptcrawler", Name: "Restored crawler", Credentials: map[string]string{"script_file": "demo.py"},
	}); err != nil {
		t.Fatal(err)
	}

	record := createBackup(t, sourceMgr)
	archive, _, archiveName, err := sourceMgr.OpenBackup(record.ID)
	if err != nil {
		t.Fatal(err)
	}

	targetRoot := filepath.Join(root, "target")
	targetCfg := relativeStorageConfig(targetDBDir)
	targetStorage := mustResolveStorage(t, targetCfg.Storage, targetRoot)
	targetConfigPath := filepath.Join(targetRoot, "config.yaml")
	targetCat, targetMgr := openBackupNode(t, targetRoot, targetCfg, targetStorage)

	targetArchive, err := os.Create(filepath.Join(targetStorage.DataDir, "backups", archiveName))
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(targetArchive, archive)
	_ = targetArchive.Close()
	_ = archive.Close()
	sourceMgr.Close()
	_ = sourceCat.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}

	if _, err := targetMgr.PrepareRestore(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	targetMgr.Close()
	if err := targetCat.Close(); err != nil {
		t.Fatal(err)
	}
	applied, err := backup.ApplyPendingRestore(targetStorage.DataDir)
	if err != nil || applied == nil {
		t.Fatalf("apply pending restore: applied=%v err=%v", applied, err)
	}
	restoredCat, err := catalog.Open(targetStorage.DBPath)
	if err != nil {
		_ = backup.RollbackAppliedRestore(applied, err)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restoredCat.Close() })
	if err := backup.CommitAppliedRestore(applied); err != nil {
		t.Fatal(err)
	}

	restoredVideo, err := restoredCat.GetVideo(ctx, "video-1")
	if err != nil || restoredVideo.PreviewLocal != previewRef {
		t.Fatalf("restored video = %+v, err=%v", restoredVideo, err)
	}
	if changed, err := restoredCat.MigrateManagedPaths(ctx, targetStorage.LocalPreviewDir); err != nil || changed != 0 {
		t.Fatalf("restored portable references changed at startup: changed=%d err=%v", changed, err)
	}
	crawler, err := restoredCat.GetDrive(ctx, "crawler")
	if err != nil || crawler.Credentials["script_file"] != "demo.py" || crawler.Credentials["script_path"] != "" {
		t.Fatalf("restored crawler = %+v, err=%v", crawler, err)
	}
	resolvedScript, err := scriptcrawler.ScriptPath(crawler.Credentials, filepath.Join(filepath.Dir(targetStorage.LocalPreviewDir), "crawler-scripts"))
	if err != nil {
		t.Fatal(err)
	}
	if metadata, err := scriptcrawler.ReadMetadata(resolvedScript); err != nil || metadata.Name != "Restored crawler" {
		t.Fatalf("restored script metadata = %+v, err=%v", metadata, err)
	}
	if restoredFileCfg, err := config.Load(targetConfigPath); err != nil || restoredFileCfg.Storage != targetCfg.Storage {
		t.Fatalf("restored file storage = %+v, err=%v", restoredFileCfg, err)
	}

	const sessionToken = "integration-session"
	userID, err := restoredCat.CreateUser(ctx, "integration-admin", "unused-password-hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := restoredCat.CreateSession(ctx, sessionToken, time.Hour, userID); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	(&api.Server{
		Catalog: restoredCat, Proxy: proxy.New(proxy.NewRegistry()), LocalDir: targetStorage.LocalPreviewDir,
	}).RegisterRoutes(router, &auth.Authenticator{Catalog: restoredCat})
	req := httptest.NewRequest(http.MethodGet, "/p/preview/video-1", nil)
	req.AddCookie(&http.Cookie{Name: "vs_admin", Value: sessionToken})
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK || resp.Body.String() != "restored-preview" {
		t.Fatalf("preview status=%d body=%q", resp.Code, resp.Body.String())
	}

	if targetDBDir != "" {
		for _, name := range []string{"backups", ".backup-snapshots", ".restore-staging", "previews"} {
			if _, err := os.Stat(filepath.Join(targetStorage.DBDir, name)); !os.IsNotExist(err) {
				t.Fatalf("restore placed non-database data in db_dir: %s (%v)", name, err)
			}
		}
		if _, err := os.Stat(filepath.Join(targetStorage.DataDir, "91.db")); !os.IsNotExist(err) {
			t.Fatalf("restore created database outside db_dir: %v", err)
		}
	}
}

func openBackupNode(t *testing.T, root string, cfg *config.Config, storage config.Storage) (*catalog.Catalog, *backup.Manager) {
	t.Helper()
	configPath := filepath.Join(root, "config.yaml")
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteBytes(t, configPath, data, 0o600)
	for _, dir := range []string{storage.LocalPreviewDir, storage.DBDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := catalog.Open(storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	mgr, err := backup.NewManager(backup.Config{
		Catalog: cat, AppConfig: cfg, RuntimeStorage: storage,
		ConfigPath: configPath, AppVersion: "integration-test", RestartManaged: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	return cat, mgr
}

func relativeStorageConfig(dbDir string) *config.Config {
	dbRoot := dbDir
	if dbRoot == "" {
		dbRoot = "./data"
	}
	return &config.Config{
		Server: config.Server{Listen: "127.0.0.1:9192"},
		Storage: config.Storage{
			DataDir: "./data", DBDir: dbDir,
			DBPath: filepath.Join(dbRoot, "91.db"), LocalPreviewDir: filepath.Join("data", "previews"),
		},
	}
}

func mustResolveStorage(t *testing.T, storage config.Storage, root string) config.Storage {
	t.Helper()
	resolved, err := config.ResolveStoragePaths(storage, root)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func mustWriteBytes(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func createBackup(t *testing.T, manager *backup.Manager) backup.BackupRecord {
	t.Helper()
	if _, err := manager.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if status := manager.Current(); status != nil {
			switch status.State {
			case "completed":
				result, err := manager.List(context.Background())
				if err != nil || len(result.Backups) == 0 {
					t.Fatalf("completed backup missing archive: %v", err)
				}
				return result.Backups[0]
			case "failed", "canceled":
				t.Fatalf("backup ended as %s: %s", status.State, status.Error)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for backup")
	return backup.BackupRecord{}
}
