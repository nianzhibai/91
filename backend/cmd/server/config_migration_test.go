package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"gopkg.in/yaml.v3"
)

func TestStartupConfigMigrationImportsLegacyValuesBeforeAddingDefaults(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "explicit_yaml"}[explicit], func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			source := "nightly: {cron_hour: 6}\ngeneration: {preview_concurrency: 4}\n"
			if explicit {
				source += "telegram: {enabled: false, bot_token: '', allowed_user_ids: []}\ntags: {builtin_pack_enabled: true}\n"
			}
			if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			manager, err := config.NewManager(path)
			if err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dir, "catalog.db")
			cat, err := catalog.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer cat.Close()
			if err := cat.SetSetting(ctx, legacyNightlyStartTimeSetting, "03:25"); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.Exec(`INSERT INTO telegram_settings(id, config, bot_token, api_id, api_hash, version) VALUES(1, ?, ?, 1234, ?, 'legacy')`, `{"enabled":true,"allowedUserIds":[42],"uploadDriveId":"cloud"}`, "123:migration_test", "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Nightly.StartTime != "03:25" || cfg.Generation.Concurrency != 4 {
				t.Fatal("startup defaults overwrote migrated or explicit runtime settings")
			}
			if explicit {
				if cfg.Telegram.Enabled || cfg.Telegram.BotToken != "" || len(cfg.Telegram.AllowedUserIDs) != 0 {
					t.Fatal("startup migration overwrote explicit false/empty YAML values")
				}
			} else if !cfg.Telegram.Enabled || cfg.Telegram.BotToken != "123:migration_test" || len(cfg.Telegram.AllowedUserIDs) != 1 || cfg.Telegram.AllowedUserIDs[0] != 42 {
				t.Fatal("startup defaults blocked legacy Telegram import")
			}
			if cfg.Telegram.UploadDriveID != "cloud" {
				t.Fatal("startup migration lost Telegram settings")
			}
			stored, err := cat.GetTelegramSettings(ctx)
			if err != nil || stored.Version != "" {
				t.Fatalf("legacy Telegram settings were not cleared: %v", err)
			}
			for _, key := range []string{legacyNightlyStartTimeSetting, "tags.builtin_pack_enabled"} {
				if value, err := cat.GetSetting(ctx, key, "missing"); err != nil || value != "missing" {
					t.Fatalf("legacy runtime setting %s was not cleared: %v", key, err)
				}
			}
			data, _, _ := manager.ReadYAML()
			var document map[string]map[string]any
			if err := yaml.Unmarshal(data, &document); err != nil {
				t.Fatal(err)
			}
			if _, exists := document["telegram"]["upload_proxy"]; !exists {
				t.Fatal("startup did not fill the new Telegram field")
			}
			if _, exists := document["nightly"]["cron_hour"]; exists {
				t.Fatal("startup retained the legacy schedule field")
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatal(err)
			}
			again, _, _ := manager.ReadYAML()
			if !bytes.Equal(data, again) {
				t.Fatal("repeated startup rewrote the configuration")
			}
		})
	}
}

func TestStartupConfigMigrationClampsLegacyLogMaxTotalSize(t *testing.T) {
	for _, tc := range []struct {
		name     string
		legacyMB int
		wantMB   int
	}{
		{name: "below min", legacyMB: 10, wantMB: 30},
		{name: "above max", legacyMB: 1024, wantMB: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			source := fmt.Sprintf("server:\n  admin:\n    username: owner\n    password: secret\nnightly:\n  cron_hour: 4\nlogging:\n  max_file_size_mb: 5\n  max_total_size_mb: %d\n", tc.legacyMB)
			if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}

			// Read-only maintenance commands and initial startup load must accept
			// the legacy range without modifying disk before catalog commit.
			var storageOut bytes.Buffer
			if handled, err := runServerCommand([]string{"storage-paths", "--config", path}, nil, &storageOut, io.Discard); err != nil || !handled {
				t.Fatalf("storage-paths on legacy config failed: handled=%v err=%v", handled, err)
			}
			fileCfg, runtimeCfg, err := loadStartupApplicationConfig(path, dir)
			if err != nil {
				t.Fatalf("loadStartupApplicationConfig failed: %v", err)
			}
			if fileCfg.Logging.MaxTotalSizeMB != tc.wantMB || runtimeCfg.Logging.MaxTotalSizeMB != tc.wantMB {
				t.Fatalf("startup clamped MB = (%d, %d), want %d", fileCfg.Logging.MaxTotalSizeMB, runtimeCfg.Logging.MaxTotalSizeMB, tc.wantMB)
			}
			beforeMigration, err := os.ReadFile(path)
			if err != nil || string(beforeMigration) != source {
				t.Fatalf("startup read mutated config.yaml prematurely")
			}

			cat, err := catalog.Open(filepath.Join(dir, "catalog.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer cat.Close()

			manager, err := config.NewManager(path)
			if err != nil {
				t.Fatalf("config.NewManager failed: %v", err)
			}
			// NewManager must not mutate disk before migrateApplicationConfig runs.
			if afterNewManager, err := os.ReadFile(path); err != nil || string(afterNewManager) != source {
				t.Fatalf("NewManager mutated config.yaml prematurely")
			}
			if err := migrateApplicationConfig(ctx, cat, manager); err != nil {
				t.Fatalf("migrateApplicationConfig failed: %v", err)
			}

			strictCfg, _, err := loadApplicationConfig(path, dir)
			if err != nil {
				t.Fatalf("strict loadApplicationConfig after migration failed: %v", err)
			}
			if strictCfg.Logging.MaxTotalSizeMB != tc.wantMB {
				t.Fatalf("migrated MaxTotalSizeMB = %d, want %d", strictCfg.Logging.MaxTotalSizeMB, tc.wantMB)
			}
			migratedYAML, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(migratedYAML), "30-500") {
				t.Fatalf("template comment was not synced:\n%s", migratedYAML)
			}

			// Repeated startup must be idempotent.
			manager2, err := config.NewManager(path)
			if err != nil {
				t.Fatalf("second config.NewManager failed: %v", err)
			}
			if err := migrateApplicationConfig(ctx, cat, manager2); err != nil {
				t.Fatalf("second migrateApplicationConfig failed: %v", err)
			}
			afterSecond, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(migratedYAML, afterSecond) {
				t.Fatalf("repeated startup rewrote config.yaml")
			}
		})
	}
}
