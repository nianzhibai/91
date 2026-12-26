package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/generation"
	"github.com/nianzhibai/91/backend/internal/nightly"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func TestServerCLICommands(t *testing.T) {
	t.Parallel()
	t.Run("dispatch", func(t *testing.T) {
		for _, args := range [][]string{{"reset-password", "--help"}, {"help"}, {"--help"}} {
			var out bytes.Buffer
			if handled, err := runServerCommand(args, strings.NewReader(""), &out, &out); err != nil || !handled || out.Len() == 0 {
				t.Fatalf("help %v: handled=%v err=%v", args, handled, err)
			}
		}
		if handled, err := runServerCommand([]string{"unknown"}, nil, io.Discard, io.Discard); !handled || err == nil {
			t.Fatal("unknown command would start the server")
		}
		if handled, err := runServerCommand(nil, nil, io.Discard, io.Discard); handled || err != nil {
			t.Fatal("normal server startup was intercepted")
		}
	})

	t.Run("hash-password", func(t *testing.T) {
		var out bytes.Buffer
		if err := runHashPasswordCommand(strings.NewReader("secret123"), &out); err != nil {
			t.Fatal(err)
		}
		if err := bcrypt.CompareHashAndPassword([]byte(strings.TrimSpace(out.String())), []byte("secret123")); err != nil {
			t.Fatalf("hash does not verify: %v", err)
		}
	})

	t.Run("storage-paths", func(t *testing.T) {
		workingDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			yaml, wantData, wantDB string
		}{
			{"storage: {}\n", filepath.Join(workingDir, "data"), filepath.Join(workingDir, "data", "91.db")},
			{"storage: {data_dir: './data store', db_dir: './databases'}\n", filepath.Join(workingDir, "data store"), filepath.Join(workingDir, "databases", "91.db")},
		} {
			root := t.TempDir()
			cfgPath := filepath.Join(root, "config.yaml")
			writeTestFile(t, cfgPath, tc.yaml)
			var out bytes.Buffer
			if handled, err := runServerCommand([]string{"storage-paths", "--config", cfgPath}, nil, &out, io.Discard); err != nil || !handled {
				t.Fatalf("handled=%v err=%v", handled, err)
			}
			var paths map[string]string
			if err := json.Unmarshal(out.Bytes(), &paths); err != nil {
				t.Fatal(err)
			}
			if paths["data_dir"] != tc.wantData || paths["db_path"] != tc.wantDB {
				t.Fatalf("paths=%v want data=%q db=%q", paths, tc.wantData, tc.wantDB)
			}
			if after, err := os.ReadFile(cfgPath); err != nil || string(after) != tc.yaml {
				t.Fatalf("config mutated: %q %v", after, err)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
				t.Fatalf("command created files: %v %v", entries, err)
			}
		}

		missing := filepath.Join(t.TempDir(), "missing.yaml")
		for _, args := range [][]string{{"--config", missing}, {"--unknown"}, {"unexpected"}} {
			var out bytes.Buffer
			if err := runStoragePathsCommand(args, &out, io.Discard); err == nil || out.Len() != 0 {
				t.Fatalf("args %v unexpectedly accepted or wrote output", args)
			}
		}
		assertPathExists(t, missing, false)
	})
}

func TestAssetDirectoryLeaseRejectsSharedWritersAndReleasesOnClose(t *testing.T) {
	t.Parallel()
	assetDir := t.TempDir()
	first, err := acquireAssetDirectoryLease(assetDir, "/data/production.db")
	if err != nil {
		t.Fatalf("acquire first lease: %v", err)
	}
	if _, err := acquireAssetDirectoryLease(assetDir, "/tmp/demo.db"); err == nil || !strings.Contains(err.Error(), "production.db") {
		t.Fatalf("second lease error = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := acquireAssetDirectoryLease(assetDir, "/tmp/demo.db")
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestServerRestartClearsLoginProtection(t *testing.T) {
	if os.Getenv("VIDEO_TEST_LOGIN_RESTART") == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("graceful subprocess shutdown requires an interrupt signal")
	}
	ctx := context.Background()
	root := t.TempDir()
	fileLogging := false
	cfg := config.Config{
		Server:  config.Server{Listen: "127.0.0.1:0"},
		Storage: config.Storage{DataDir: filepath.Join(root, "data"), DBPath: filepath.Join(root, "data", "91.db"), LocalPreviewDir: filepath.Join(root, "data", "previews")},
		Logging: config.Logging{FileEnabled: &fileLogging},
		Nightly: config.Nightly{Disabled: true},
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Storage.DBPath), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	writeTestFile(t, configPath, string(data))

	cat, err := catalog.Open(cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	hash, err := auth.HashPassword("restart-secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateUser(ctx, "owner", hash, "admin"); err != nil {
		t.Fatal(err)
	}
	const bannedIP, pendingIP = "203.0.113.40", "203.0.113.41"
	if err := cat.BanLoginIP(ctx, bannedIP, "previous process"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if banned, err := cat.RecordLoginAttempt(ctx, pendingIP, false, time.Now(), 30*time.Minute, 3); err != nil || banned {
			t.Fatalf("seed failures banned=%v err=%v", banned, err)
		}
	}
	stop := startLoginRestartServer(t, configPath)
	defer stop()

	if ips, err := cat.ListBannedLoginIPs(ctx); err != nil || len(ips) != 0 {
		t.Fatalf("startup retained bans: %v err=%v", ips, err)
	}
	a := &auth.Authenticator{Catalog: cat}
	for _, ip := range []string{bannedIP, pendingIP} {
		req := httptest.NewRequest("POST", "/api/auth/login", nil)
		req.RemoteAddr = ip + ":12345"
		if role, err := a.UserLogin(httptest.NewRecorder(), req, "owner", "wrong"); err != nil || role != "" {
			t.Fatalf("first attempt after startup role=%q err=%v", role, err)
		}
		if role, err := a.UserLogin(httptest.NewRecorder(), req, "owner", "restart-secret"); err != nil || role != "admin" {
			t.Fatalf("login after startup role=%q err=%v", role, err)
		}
	}
}

func TestConfigSavePersistsAndHotUpdatesRuntimeSettings(t *testing.T) {
	t.Parallel()
	cat, _ := openTestCatalog(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeTestFile(t, path, "nightly:\n  start_time: \"01:00\"\n  timezone: Etc/UTC\n")
	manager, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	tagInvalidations := 0
	app := &App{cat: cat, configManager: manager, onTagsChanged: func() { tagInvalidations++ }}
	live := manager.LiveSettings()
	app.nightlyRunner = nightly.New(nightly.Config{
		Settings: cat, Disabled: live.NightlyDisabled, StartTime: live.NightlyStartTime, Timezone: live.NightlyTimezone,
	})
	if err := manager.SetApply(func(s config.LiveSettings) error { return app.applyLiveConfig(context.Background(), s) }); err != nil {
		t.Fatal(err)
	}
	_, version, err := manager.ReadYAML()
	if err != nil {
		t.Fatal(err)
	}
	next, err := manager.ReplaceYAML([]byte("nightly:\n  disabled: true\n  start_time: \"00:45\"\n  timezone: Asia/Shanghai\ntags:\n  builtin_pack_enabled: false\ngeneration:\n  concurrency: 4\n"), version)
	if err != nil {
		t.Fatal(err)
	}
	if next.RestartRequired || app.nightlyRunner.StartTime() != "00:45" || app.nightlyRunner.Timezone() != "Asia/Shanghai" || !app.nightlyRunner.Disabled() {
		t.Fatalf("live nightly settings not applied: %+v", next)
	}
	assertBudgetAvailable(t, app.generationLimiter(), 4)
	if tagInvalidations != 0 {
		t.Fatalf("config changes invalidated tags: %d", tagInvalidations)
	}
	reloaded, err := config.NewManager(path)
	if err != nil || reloaded.LiveSettings() != next.Settings {
		t.Fatalf("reloaded = %#v err=%v", reloaded, err)
	}
}

func TestAppThemeMigrationAndPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct{ stored, want string }{
		{"", "dark"}, {"dark", "dark"}, {"light", "light"},
		{"pink", "light"}, {"sky", "light"}, {"unknown", "dark"},
	} {
		cat, _ := openTestCatalog(t)
		a := &App{cat: cat, theme: "dark"}
		if tc.stored != "" {
			if err := cat.SetSetting(ctx, "ui.theme", tc.stored); err != nil {
				t.Fatal(err)
			}
		}
		a.loadTheme(ctx)
		if a.Theme() != tc.want {
			t.Fatalf("stored=%q theme=%q want %q", tc.stored, a.Theme(), tc.want)
		}
		if tc.stored == "pink" || tc.stored == "sky" {
			if got, err := cat.GetSetting(ctx, "ui.theme", ""); err != nil || got != "light" {
				t.Fatalf("migration not persisted: %q %v", got, err)
			}
		}
	}

	cat, _ := openTestCatalog(t)
	a := &App{cat: cat, theme: "dark"}
	if err := a.SetTheme(ctx, "light"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"pink", "auto", ""} {
		if err := a.SetTheme(ctx, invalid); err == nil {
			t.Fatalf("accepted invalid theme %q", invalid)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.SetTheme(cancelled, "dark"); err == nil {
		t.Fatal("expected cancelled persistence to fail")
	}
	if got, err := cat.GetSetting(ctx, "ui.theme", ""); err != nil || got != "light" || a.Theme() != "light" {
		t.Fatalf("failed update mutated theme: stored=%q active=%q err=%v", got, a.Theme(), err)
	}
}

func TestDriveAttachAndNightlyTargetSelection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	cat, _ := openTestCatalog(t)
	for _, d := range []*catalog.Drive{
		{ID: "115", Kind: "p115", Name: "115", RootID: "0"},
		{ID: "pikpak", Kind: "pikpak", Name: "PikPak", RootID: "0"},
		{ID: "crawler-main", Kind: scriptcrawler.Kind, Name: "Crawler", RootID: "/", Credentials: map[string]string{"script_path": "/tmp/crawler.py"}},
		{ID: "crawler-paused", Kind: scriptcrawler.Kind, Name: "Paused", RootID: "/", Credentials: map[string]string{"script_path": "/tmp/paused.py", "paused": "true"}},
		{ID: "crawler-deleted", Kind: scriptcrawler.Kind, Name: "Deleted", RootID: "/", Credentials: map[string]string{"upload_drive_id": "pikpak"}},
		{ID: "unknown-main", Kind: "unknown", Name: "Unknown", RootID: "/"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	app := &App{
		cat:            cat,
		cfg:            &config.Config{Storage: config.Storage{LocalPreviewDir: filepath.Join(root, "previews")}},
		registry:       proxy.NewRegistry(),
		scriptCrawlers: map[string]*scriptcrawler.Crawler{},
	}
	scanIDs, err := app.listScanTargetIDs(ctx)
	if err != nil || len(scanIDs) != 3 || scanIDs[0] != "115" || scanIDs[1] != "pikpak" {
		t.Fatalf("scan target ids = %#v err=%v", scanIDs, err)
	}
	if crawlerIDs := app.listCrawlerDriveIDs(ctx); len(crawlerIDs) != 1 || crawlerIDs[0] != "crawler-main" {
		t.Fatalf("crawler ids = %#v", crawlerIDs)
	}
	deletedCrawler, _ := cat.GetDrive(ctx, "crawler-deleted")
	if err := app.attachDrive(ctx, deletedCrawler); err != nil {
		t.Fatalf("attach unconfigured crawler: %v", err)
	}
	if _, ok := app.registry.Get("crawler-deleted"); ok {
		t.Fatal("unconfigured crawler was registered")
	}
	assertPathExists(t, app.scriptCrawlerDriveDir("crawler-deleted"), false)

	unknown, _ := cat.GetDrive(ctx, "unknown-main")
	if err := app.attachDrive(ctx, unknown); err == nil {
		t.Fatal("unknown drive kind attached")
	}
	if _, ok := app.registry.Get("unknown-main"); ok {
		t.Fatal("unknown drive was registered")
	}
}

func TestDriveGenerationStatusProjection(t *testing.T) {
	t.Parallel()
	until := time.Now().Add(time.Hour).Round(time.Second)
	app := &App{
		scanQueued:           map[string]bool{"scan": true, "cool": true},
		scanProgress:         map[string]driveScanProgress{"scan": {Scanned: 12, Added: 3}, "cool": {CooldownUntil: until}},
		crawlerUploadRunning: map[string]bool{"crawler": true},
	}
	statuses := app.driveGenerationStatuses()
	if s := statuses["scan"].Scan; s.State != "scanning" || s.ScannedCount != 12 || s.AddedCount != 3 {
		t.Fatalf("scan status = %+v", s)
	}
	if s := statuses["cool"].Scan; s.State != "cooling" || s.CooldownUntil != until.Format(time.RFC3339) {
		t.Fatalf("cooling status = %+v", s)
	}
	if u := statuses["crawler"].Upload; u.State != "queued" {
		t.Fatalf("upload status = %+v", u)
	}

	counts := catalog.GenerationCounts{Fingerprints: 2, Media: 3, Thumbnails: 1, Durations: 1, Covers: 2}
	for _, tc := range []struct {
		name                        string
		status                      generation.Status
		thumbnail, preview, scanned api.GenerationStatus
	}{
		{
			name:      "media+fingerprint",
			status:    generation.Status{State: "generating", Counts: counts, Active: []generation.Activity{{Kind: generation.KindMedia, ID: "clip", Title: "Clip"}, {Kind: generation.KindFingerprint, ID: "new", Title: "New"}}},
			thumbnail: api.GenerationStatus{State: "queued", QueueLength: 2},
			preview:   api.GenerationStatus{State: "generating", CurrentTitle: "Clip", QueueLength: 2},
			scanned:   api.GenerationStatus{State: "generating", CurrentTitle: "New", QueueLength: 1},
		},
		{
			name:      "thumbnail with missing duration",
			status:    generation.Status{State: "generating", Active: []generation.Activity{{Kind: generation.KindThumbnail, ID: "both", Title: "Both"}}, Counts: catalog.GenerationCounts{Thumbnails: 1, Durations: 1, Covers: 1}},
			thumbnail: api.GenerationStatus{State: "generating", CurrentTitle: "Both"},
			preview:   api.GenerationStatus{State: "idle"},
			scanned:   api.GenerationStatus{State: "idle"},
		},
		{
			name:      "stopped",
			status:    generation.Status{State: "idle", Paused: true, Counts: counts},
			thumbnail: api.GenerationStatus{State: "idle"},
			preview:   api.GenerationStatus{State: "idle"},
			scanned:   api.GenerationStatus{State: "idle"},
		},
		{
			name:      "cooling",
			status:    generation.Status{State: "cooling", Counts: catalog.GenerationCounts{Media: 1}, CooldownUntil: time.Unix(1000, 0)},
			thumbnail: api.GenerationStatus{State: "cooling", CooldownUntil: time.Unix(1000, 0).Format(time.RFC3339)},
			preview:   api.GenerationStatus{State: "cooling", QueueLength: 1, CooldownUntil: time.Unix(1000, 0).Format(time.RFC3339)},
			scanned:   api.GenerationStatus{State: "cooling", CooldownUntil: time.Unix(1000, 0).Format(time.RFC3339)},
		},
	} {
		thumb, prev, fp := runnerGenerationStatuses(tc.status)
		if thumb != tc.thumbnail || prev != tc.preview || fp != tc.scanned {
			t.Fatalf("%s: got %+v / %+v / %+v", tc.name, thumb, prev, fp)
		}
	}
}
