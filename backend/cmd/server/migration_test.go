package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nianzhibai/91/backend/internal/auth"
	"github.com/nianzhibai/91/backend/internal/backup"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/filelock"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
)

const legacyMigrationConfig = "server:\n  admin:\n    username: owner\n    password: config-secret\n"

func TestMigrateLegacyAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		source         string
		existing       string
		role           string
		removeExisting bool
		wantSetup      bool
		wantUser       string
	}{
		{name: "fresh config", source: "{}", wantSetup: true},
		{name: "public defaults", source: "server:\n  admin:\n    username: admin\n    password: admin123\n", wantSetup: true},
		{name: "legacy import", source: legacyMigrationConfig, wantUser: "owner"},
		{name: "database password wins", source: legacyMigrationConfig, existing: "owner", role: "admin", wantUser: "owner"},
		{name: "renamed admin", source: legacyMigrationConfig, existing: "renamed-owner", role: "admin", wantUser: "renamed-owner"},
		{name: "only regular account", source: legacyMigrationConfig, existing: "viewer", role: "user", wantUser: "viewer"},
		{name: "deleted account", source: legacyMigrationConfig, existing: "owner", role: "admin", removeExisting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfgPath := filepath.Join(root, "config.yaml")
			writeTestFile(t, cfgPath, tc.source)
			cat, _ := openTestCatalog(t)
			if tc.existing != "" {
				hash, err := auth.HashPassword("database-secret")
				if err != nil {
					t.Fatal(err)
				}
				id, err := cat.CreateUser(ctx, tc.existing, hash, tc.role)
				if err != nil {
					t.Fatal(err)
				}
				if tc.removeExisting {
					if err := cat.DeleteUser(ctx, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			for range 2 {
				manager, err := config.NewManager(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := migrateLegacyAdmin(ctx, cat, manager); err != nil {
					t.Fatal(err)
				}
				if required, err := cat.AdminSetupRequired(ctx); err != nil || required != tc.wantSetup {
					t.Fatalf("setup required=%v err=%v", required, err)
				}
			}
			written, err := os.ReadFile(cfgPath)
			if err != nil || strings.Contains(string(written), "admin:") || strings.Contains(string(written), "config-secret") {
				t.Fatalf("config still contains credentials: %v", err)
			}
			wantCount := 0
			if tc.wantUser != "" {
				wantCount = 1
			}
			if count, err := cat.CountUsers(ctx); err != nil || count != wantCount {
				t.Fatalf("users=%d want %d err=%v", count, wantCount, err)
			}
			if tc.wantUser != "" {
				password, role := "config-secret", "admin"
				if tc.existing != "" {
					password, role = "database-secret", tc.role
				}
				a := &auth.Authenticator{Catalog: cat}
				if got, err := a.UserLogin(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/auth/login", nil), tc.wantUser, password); err != nil || got != role {
					t.Fatalf("role=%q err=%v", got, err)
				}
			}
		})
	}

	t.Run("retry does not overwrite updated db password", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		writeTestFile(t, cfgPath, legacyMigrationConfig)
		cat, _ := openTestCatalog(t)
		manager, err := config.NewManager(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := migrateLegacyAdmin(ctx, cat, manager); err != nil {
			t.Fatal(err)
		}
		u, err := cat.GetUserByUsername(ctx, "owner")
		if err != nil {
			t.Fatal(err)
		}
		hash, err := auth.HashPassword("new-database-secret")
		if err != nil {
			t.Fatal(err)
		}
		if err := cat.UpdateUserPassword(ctx, u.ID, hash); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, cfgPath, legacyMigrationConfig)
		if _, err := migrateLegacyAdmin(ctx, cat, manager); err != nil {
			t.Fatal(err)
		}
		if u, err := cat.GetUserByUsername(ctx, "owner"); err != nil || u.Password != hash {
			t.Fatalf("migration overwrote password: %+v err=%v", u, err)
		}
	})
}

func TestStartupConfigAndTelegramMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "explicit_yaml"}[explicit], func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			source := "nightly: {cron_hour: 6}\ngeneration: {preview_concurrency: 4}\n"
			if explicit {
				source += "telegram: {enabled: false, bot_token: '', allowed_user_ids: []}\ntags: {builtin_pack_enabled: true}\n"
			}
			writeTestFile(t, cfgPath, source)
			manager, err := config.NewManager(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			cat, dbPath := openTestCatalog(t)
			if err := cat.SetSetting(ctx, legacyNightlyStartTimeSetting, "03:25"); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`INSERT INTO telegram_settings(id, config, bot_token, api_id, api_hash, version) VALUES(1, ?, ?, 1234, ?, 'legacy')`,
				`{"enabled":true,"allowedUserIds":[42],"uploadDriveId":"cloud"}`, "123:migration_test", "0123456789abcdef0123456789abcdef"); err != nil {
				t.Fatal(err)
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Nightly.StartTime != "03:25" || cfg.Generation.Concurrency != 4 || cfg.Telegram.UploadDriveID != "cloud" {
				t.Fatalf("migrated config = %+v", cfg)
			}
			if explicit {
				if cfg.Telegram.Enabled || cfg.Telegram.BotToken != "" || len(cfg.Telegram.AllowedUserIDs) != 0 {
					t.Fatal("overwrote explicit false/empty YAML values")
				}
			} else if !cfg.Telegram.Enabled || cfg.Telegram.BotToken != "123:migration_test" || len(cfg.Telegram.AllowedUserIDs) != 1 || cfg.Telegram.AllowedUserIDs[0] != 42 {
				t.Fatal("blocked legacy Telegram import")
			}
			if stored, err := cat.GetTelegramSettings(ctx); err != nil || stored.Version != "" {
				t.Fatalf("legacy Telegram settings not cleared: %+v %v", stored, err)
			}
			for _, key := range []string{legacyNightlyStartTimeSetting, "tags.builtin_pack_enabled"} {
				if value, err := cat.GetSetting(ctx, key, "missing"); err != nil || value != "missing" {
					t.Fatalf("legacy runtime setting %s not cleared: %q %v", key, value, err)
				}
			}
			data, _, _ := manager.ReadYAML()
			var doc map[string]map[string]any
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if _, ok := doc["telegram"]["upload_proxy"]; !ok {
				t.Fatal("missing new Telegram field")
			}
			if _, ok := doc["nightly"]["cron_hour"]; ok {
				t.Fatal("retained legacy schedule field")
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatal(err)
			}
			if again, _, _ := manager.ReadYAML(); !bytes.Equal(data, again) {
				t.Fatal("repeated startup rewrote config")
			}
		})
	}

	t.Run("invalid telegram migration keeps legacy sqlite row", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		writeTestFile(t, cfgPath, "{}\n")
		manager, err := config.NewManager(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		cat, dbPath := openTestCatalog(t)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`INSERT INTO telegram_settings(id, config, bot_token, api_id, api_hash, version) VALUES(1, ?, 'invalid', 1234, ?, 'legacy')`,
			`{"enabled":true,"allowedUserIds":[42]}`, "0123456789abcdef0123456789abcdef"); err != nil {
			t.Fatal(err)
		}
		if err := migrateTelegramConfig(ctx, cat, manager); err == nil {
			t.Fatal("expected invalid token migration error")
		}
		if stored, err := cat.GetTelegramSettings(ctx); err != nil || stored.Version == "" {
			t.Fatalf("failed migration discarded legacy settings: %+v %v", stored, err)
		}
	})
}

func TestStartupConfigMigrationClampsLegacyLogMaxTotalSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name             string
		legacyMB, wantMB int
	}{
		{"below min", 10, 30},
		{"above max", 1024, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			source := fmt.Sprintf("server:\n  admin:\n    username: owner\n    password: secret\nnightly:\n  cron_hour: 4\nlogging:\n  max_file_size_mb: 5\n  max_total_size_mb: %d\n", tc.legacyMB)
			writeTestFile(t, cfgPath, source)

			var storageOut bytes.Buffer
			if handled, err := runServerCommand([]string{"storage-paths", "--config", cfgPath}, nil, &storageOut, io.Discard); err != nil || !handled {
				t.Fatalf("storage-paths failed: handled=%v err=%v", handled, err)
			}
			fileCfg, runtimeCfg, err := loadStartupApplicationConfig(cfgPath, dir)
			if err != nil || fileCfg.Logging.MaxTotalSizeMB != tc.wantMB || runtimeCfg.Logging.MaxTotalSizeMB != tc.wantMB {
				t.Fatalf("startup clamped MB = (%v, %v) err=%v", fileCfg, runtimeCfg, err)
			}
			if raw, err := os.ReadFile(cfgPath); err != nil || string(raw) != source {
				t.Fatal("startup read mutated config.yaml prematurely")
			}

			cat, _ := openTestCatalog(t)
			manager, err := config.NewManager(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(cfgPath); err != nil || string(raw) != source {
				t.Fatal("NewManager mutated config.yaml prematurely")
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatal(err)
			}
			strictCfg, _, err := loadApplicationConfig(cfgPath, dir)
			if err != nil || strictCfg.Logging.MaxTotalSizeMB != tc.wantMB {
				t.Fatalf("strict load after migration = %+v err=%v", strictCfg, err)
			}
			migratedYAML, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			manager2, err := config.NewManager(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := migrateApplicationConfig(ctx, cat, manager2); err != nil {
				t.Fatal(err)
			}
			if afterSecond, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(migratedYAML, afterSecond) {
				t.Fatal("repeated startup rewrote config.yaml")
			}
		})
	}
}

func seedLegacyDatabase(t *testing.T, directory string) string {
	t.Helper()
	path := filepath.Join(directory, "video-site.db")
	cat, err := catalog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateUser(context.Background(), "existing-owner", "existing-password-hash", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDatabaseFilenameMigrationPreservesDataAndResumesPublication(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "interrupted"}[interrupted], func(t *testing.T) {
			dir := t.TempDir()
			legacy := seedLegacyDatabase(t, dir)
			target := filepath.Join(dir, "91.db")
			before, _ := os.Stat(legacy)
			if interrupted {
				if err := os.Link(legacy, target); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := migrateDatabaseFilename(context.Background(), target); err != nil {
					t.Fatal(err)
				}
				cat, err := catalog.Open(target)
				if err != nil {
					t.Fatal(err)
				}
				user, err := cat.GetUserByUsername(context.Background(), "existing-owner")
				_ = cat.Close()
				if err != nil || user.Password != "existing-password-hash" || user.Role != "admin" {
					t.Fatalf("migrated account = %+v, err=%v", user, err)
				}
				assertPathExists(t, legacy, false)
				after, err := os.Stat(target)
				if err != nil || !os.SameFile(before, after) || after.Mode().Perm() != before.Mode().Perm() {
					t.Fatalf("migration changed identity/perms: %v", err)
				}
			}
		})
	}
}

func TestDatabaseFilenameMigrationRecoversWAL(t *testing.T) {
	t.Parallel()
	if path := os.Getenv("TEST_LEGACY_WAL_DATABASE"); path != "" {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE migration_probe(value TEXT); INSERT INTO migration_probe VALUES ('committed only in WAL')`); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	dir := t.TempDir()
	legacy := filepath.Join(dir, "video-site.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseFilenameMigrationRecoversWAL$")
	cmd.Env = append(os.Environ(), "TEST_LEGACY_WAL_DATABASE="+legacy)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed uncheckpointed WAL: %v\n%s", err, out)
	}
	if wal, err := os.Stat(legacy + "-wal"); err != nil || wal.Size() == 0 {
		t.Fatalf("test requires uncheckpointed WAL: %v", err)
	}
	target := filepath.Join(dir, "91.db")
	if err := migrateDatabaseFilename(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM migration_probe`).Scan(&value); err != nil || value != "committed only in WAL" {
		t.Fatalf("WAL data lost: %q, %v", value, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		assertPathExists(t, legacy+suffix, false)
	}
}

func TestDatabaseFilenameMigrationRejectsConflictsAndActiveSources(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"both-databases", "target-wal", "corrupt-source", "source-symlink", "migration-locked", "open-legacy"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			legacy := seedLegacyDatabase(t, dir)
			target := filepath.Join(dir, "91.db")
			ctx := context.Background()
			var active *catalog.Catalog
			switch scenario {
			case "both-databases":
				writeTestFile(t, target, "another database")
			case "target-wal":
				writeTestFile(t, target+"-wal", "unresolved WAL")
			case "corrupt-source":
				writeTestFile(t, legacy, "not SQLite")
			case "source-symlink":
				if err := os.Rename(legacy, legacy+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(legacy+".original", legacy); err != nil {
					t.Skip(err)
				}
			case "migration-locked":
				lock, err := os.OpenFile(filepath.Join(dir, ".91-database-migration.lock"), os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := filelock.TryLock(lock); err != nil {
					t.Fatal(err)
				}
			case "open-legacy":
				var err error
				active, err = catalog.Open(legacy)
				if err != nil {
					t.Fatal(err)
				}
				defer active.Close()
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			before, _ := os.ReadFile(legacy)
			if err := migrateDatabaseFilename(ctx, target); err == nil {
				t.Fatal("unsafe migration succeeded")
			}
			if active != nil {
				if _, err := active.GetUserByUsername(context.Background(), "existing-owner"); err != nil {
					t.Fatal(err)
				}
			} else if after, err := os.ReadFile(legacy); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("legacy data changed: %v", err)
			}
			if scenario == "both-databases" {
				if body, _ := os.ReadFile(target); string(body) != "another database" {
					t.Fatal("overwrote target")
				}
			} else {
				assertPathExists(t, target, false)
			}
		})
	}
}

func TestStartupFinishesLegacyRestoreAndManualDataRelocation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("server subprocess uses an interrupt signal")
	}

	t.Run("legacy pending restore before db rename", func(t *testing.T) {
		for _, invalidRestore := range []bool{false, true} {
			t.Run(map[bool]string{false: "commit", true: "rollback"}[invalidRestore], func(t *testing.T) {
				root := t.TempDir()
				dataRoot := filepath.Join(root, "data")
				dbRoot := filepath.Join(root, "separate database")
				stageRoot := filepath.Join(dataRoot, ".restore-staging", "test-restore")
				for _, dir := range []string{dbRoot, stageRoot, filepath.Join(dataRoot, "backups")} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				legacy := filepath.Join(dbRoot, "video-site.db")
				staged := filepath.Join(dbRoot, ".video-site.db.restore-stage-test")
				seedUser := func(path, username string) {
					t.Helper()
					cat, err := catalog.Open(path)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := cat.CreateUser(context.Background(), username, "preserved-hash", "admin"); err != nil {
						t.Fatal(err)
					}
					if err := cat.Close(); err != nil {
						t.Fatal(err)
					}
				}
				seedUser(legacy, "previous-owner")
				if invalidRestore {
					writeTestFile(t, staged, "invalid SQLite database")
				} else {
					seedUser(staged, "restored-owner")
				}
				marker, _ := json.Marshal(map[string]any{
					"markerVersion": 1, "backupId": "old-backup", "dataRoot": dataRoot, "stageRoot": stageRoot, "state": "pending",
					"operations": []map[string]any{{
						"name": "database", "kind": "file", "state": "pending", "target": legacy, "staged": staged,
						"rollback": filepath.Join(dbRoot, ".video-site.db.restore-rollback-test"),
					}},
				})
				writeTestFile(t, backup.PendingMarkerPath(dataRoot), string(marker))
				fileLogging := false
				cfgBytes, _ := yaml.Marshal(config.Config{
					Server:  config.Server{Listen: "127.0.0.1:0"},
					Storage: config.Storage{DataDir: dataRoot, DBDir: dbRoot},
					Logging: config.Logging{FileEnabled: &fileLogging}, Nightly: config.Nightly{Disabled: true},
				})
				configPath := filepath.Join(root, "config.yaml")
				writeTestFile(t, configPath, string(cfgBytes))

				if invalidRestore {
					cmd := exec.Command(os.Args[0], "-test.run=^TestServerRestartClearsLoginProtection$")
					cmd.Dir = root
					cmd.Env = append(os.Environ(), "VIDEO_TEST_LOGIN_RESTART=1", "VIDEO_CONFIG="+configPath)
					if out, err := cmd.CombinedOutput(); err == nil {
						t.Fatalf("invalid restore started: %s", out)
					}
					assertPathExists(t, legacy, true)
					assertPathExists(t, filepath.Join(dbRoot, "91.db"), false)
				}
				stop := startLoginRestartServer(t, configPath)
				stop()
				assertPathExists(t, legacy, false)
				assertPathExists(t, backup.PendingMarkerPath(dataRoot), false)

				cat, err := catalog.Open(filepath.Join(dbRoot, "91.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer cat.Close()
				wantUser := "restored-owner"
				if invalidRestore {
					wantUser = "previous-owner"
				}
				if user, err := cat.GetUserByUsername(context.Background(), wantUser); err != nil || user.Password != "preserved-hash" {
					t.Fatalf("account = %+v err=%v", user, err)
				}
			})
		}
	})

	t.Run("manual data and db relocation", func(t *testing.T) {
		for _, scenario := range []struct {
			name                                string
			convertBeforeMove, separateDatabase bool
		}{
			{name: "legacy-moved-before-upgrade"},
			{name: "portable-database", convertBeforeMove: true},
			{name: "separate-db-relocation", separateDatabase: true},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				ctx := context.Background()
				installDir := t.TempDir()
				dataDir := filepath.Join(installDir, "data")
				databaseDir := dataDir
				if scenario.separateDatabase {
					databaseDir = t.TempDir()
				}
				previewDir := filepath.Join(dataDir, "previews")
				const videoID = "local-upload-migration"
				previewPath := mediaasset.PreviewPath(previewDir, videoID)
				writeTestFile(t, previewPath, "migration-preview")
				writeTestFile(t, filepath.Join(dataDir, "uploads", "video.mp4"), "migration-video")
				writeTestFile(t, filepath.Join(dataDir, "crawler-scripts", "demo.py"), "CRAWLER_NAME = 'Migrated crawler'\n")
				writeSolidJPEG(t, mediaasset.ThumbnailPath(previewDir, videoID), color.RGBA{R: 180, G: 80, B: 40, A: 255})

				cat, err := catalog.Open(filepath.Join(databaseDir, "video-site.db"))
				if err != nil {
					t.Fatal(err)
				}
				userID, err := cat.CreateUser(ctx, "migration-admin", "unused-hash", "admin")
				if err != nil {
					t.Fatal(err)
				}
				const token = "migration-session"
				if err := cat.CreateSession(ctx, token, time.Hour, userID); err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if err := cat.UpsertVideo(ctx, &catalog.Video{
					ID: videoID, DriveID: "local-upload", FileID: "video.mp4", Title: "Migrated video",
					PreviewLocal: previewPath, PreviewStatus: "ready", PreviewUpdatedAt: now,
					ThumbnailURL: "/p/thumb/" + videoID, DurationSeconds: 30,
					FingerprintStatus: "ready", SampledSHA256: "already-generated", Views: 17, Likes: 5,
					PublishedAt: now, CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				if err := cat.UpsertDrive(ctx, &catalog.Drive{
					ID: "crawler", Kind: "scriptcrawler", Name: "Migrated crawler", RootID: "/",
					Credentials: map[string]string{"script_path": filepath.Join(dataDir, "crawler-scripts", "demo.py")},
				}); err != nil {
					t.Fatal(err)
				}
				if err := cat.Close(); err != nil {
					t.Fatal(err)
				}

				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				address := listener.Addr().String()
				_ = listener.Close()
				cfg := config.Config{Server: config.Server{Listen: address}, Nightly: config.Nightly{Disabled: true}, Preview: config.Preview{Enabled: true}}
				configPath := filepath.Join(installDir, "config.yaml")
				writeCfg := func(root string, legacy bool) {
					cfg.Storage = config.Storage{DataDir: root}
					if scenario.separateDatabase {
						cfg.Storage.DBDir = databaseDir
					}
					doc := map[string]any{"server": cfg.Server, "storage": cfg.Storage, "logging": cfg.Logging, "nightly": cfg.Nightly, "preview": cfg.Preview}
					if legacy {
						doc["storage"] = map[string]string{"db_path": filepath.Join(root, "video-site.db"), "local_preview_dir": filepath.Join(root, "previews")}
						doc["logging"] = map[string]string{"directory": filepath.Join(root, "logs")}
					}
					encoded, _ := yaml.Marshal(doc)
					writeTestFile(t, configPath, string(encoded))
				}
				assertLayout := func() {
					t.Helper()
					encoded, err := os.ReadFile(configPath)
					if err != nil {
						t.Fatal(err)
					}
					var doc map[string]map[string]any
					if err := yaml.Unmarshal(encoded, &doc); err != nil {
						t.Fatal(err)
					}
					if len(doc["storage"]) != 2 || doc["storage"]["data_dir"] != dataDir || doc["storage"]["db_dir"] != cfg.Storage.DBDir || doc["logging"]["directory"] != nil {
						t.Fatalf("unexpected storage/logging config: %v %v", doc["storage"], doc["logging"])
					}
					for _, name := range []string{"previews", "uploads", "crawler-scripts", "logs", "backups"} {
						assertPathExists(t, filepath.Join(dataDir, name), true)
						if scenario.separateDatabase {
							assertPathExists(t, filepath.Join(databaseDir, name), false)
						}
					}
					if scenario.separateDatabase {
						assertPathExists(t, filepath.Join(dataDir, "91.db"), false)
					}
				}
				if scenario.convertBeforeMove {
					writeCfg(dataDir, true)
					stop := startLoginRestartServer(t, configPath)
					stop()
					assertLayout()
					assertPathExists(t, filepath.Join(databaseDir, "video-site.db"), false)
				}
				cycles := 1
				if scenario.separateDatabase {
					cycles = 2
				}
				client := &http.Client{Timeout: 5 * time.Second}
				for cycle := range cycles {
					dest := filepath.Join(t.TempDir(), "moved data")
					oldDir := dataDir
					if scenario.separateDatabase && cycle == 1 {
						oldDir = databaseDir
						databaseDir = dest
					} else {
						dataDir = dest
						if !scenario.separateDatabase {
							databaseDir = dest
						}
					}
					if err := os.Rename(oldDir, dest); err != nil {
						t.Fatal(err)
					}
					writeCfg(dataDir, false)
					stop := startLoginRestartServer(t, configPath)
					get := func(path string) []byte {
						t.Helper()
						req, _ := http.NewRequest(http.MethodGet, "http://"+address+path, nil)
						req.AddCookie(&http.Cookie{Name: "vs_admin", Value: token})
						resp, err := client.Do(req)
						if err != nil {
							t.Fatal(err)
						}
						defer resp.Body.Close()
						body, err := io.ReadAll(resp.Body)
						if err != nil || resp.StatusCode != http.StatusOK {
							t.Fatalf("GET %s: status=%d body=%s err=%v", path, resp.StatusCode, body, err)
						}
						return body
					}
					if string(get("/p/preview/"+videoID)) != "migration-preview" || string(get("/p/upload/"+videoID)) != "migration-video" {
						t.Fatal("relocated media mismatch")
					}
					get("/p/thumb/" + videoID)
					var crawlers []struct{ Name, ScriptPath string }
					if err := json.Unmarshal(get("/admin/api/crawlers"), &crawlers); err != nil || len(crawlers) != 1 ||
						crawlers[0].Name != "Migrated crawler" || crawlers[0].ScriptPath != filepath.Join(dataDir, "crawler-scripts", "demo.py") {
						t.Fatalf("crawlers after relocation = %+v err=%v", crawlers, err)
					}
					stop()
					assertLayout()
					assertPathExists(t, oldDir, false)
					cat, err := catalog.Open(filepath.Join(databaseDir, "91.db"))
					if err != nil {
						t.Fatal(err)
					}
					video, err := cat.GetVideo(ctx, videoID)
					_ = cat.Close()
					if err != nil || video.PreviewLocal != mediaasset.PreviewFilename(videoID) || video.Views != 17 || video.Likes != 5 {
						t.Fatalf("video after relocation = %+v err=%v", video, err)
					}
				}
			})
		}
	})
}
