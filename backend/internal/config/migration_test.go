package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend"
	"gopkg.in/yaml.v3"
)

func assertTemplateStructure(t *testing.T, data []byte) {
	t.Helper()
	var actual, template yaml.Node
	if err := yaml.Unmarshal(data, &actual); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(backend.ConfigTemplate(), &template); err != nil {
		t.Fatal(err)
	}
	var compare func(*yaml.Node, *yaml.Node)
	compare = func(got, want *yaml.Node) {
		t.Helper()
		if want.Kind != yaml.MappingNode && want.Kind != yaml.DocumentNode {
			return
		}
		if got.Kind != want.Kind || len(got.Content) != len(want.Content) {
			t.Fatalf("document structure differs from template at %q", want.Value)
		}
		for i, child := range want.Content {
			if want.Kind == yaml.MappingNode && i%2 == 0 && got.Content[i].Value != child.Value {
				t.Fatalf("field order = %q, want %q", got.Content[i].Value, child.Value)
			}
			compare(got.Content[i], child)
		}
	}
	compare(&actual, &template)
}

func TestSyncTemplateReconcilesValuesAliasesAndDefaults(t *testing.T) {
	t.Run("preserves values strips unknown keys and is idempotent", func(t *testing.T) {
		manager, path := newManagerForTest(t, `# outdated operator comment
telegram:
  enabled: true
  bot_token: "123:private_token"
  api_base_url: "http://old-bot-api:9999"
  api_id: 1234
  api_hash: "0123456789abcdef0123456789abcdef"
  api_files_root: /old/bot-api
  local_files_root: /old/site
  allowed_user_ids: [42, 43]
  upload_directory: 2026-09-16
  max_pending_jobs: 0
generation:
  preview_concurrency: 4
  future_option: remove
server:
  listen: "0.0.0.0:9999"
  allowed_origins: []
nightly:
  start_time: "04:20"
logging:
  file_enabled: false
preview:
  enabled: false
  ffmpeg_path: ""
  duration_seconds: 10
  segments: 8
scanner:
  interval_seconds: 60
  max_depth: 2
future_section:
  remove_me: true
`)
		original, _, err := manager.ReadYAML()
		if err != nil {
			t.Fatal(err)
		}
		before, err := Parse(original)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.SyncTemplate(); err != nil || !changed {
			t.Fatalf("SyncTemplate changed=%v err=%v", changed, err)
		}
		written, version, err := manager.ReadYAML()
		if err != nil {
			t.Fatal(err)
		}
		after, err := Parse(written)
		if err != nil {
			t.Fatal(err)
		}
		before.Scanner.IntervalSeconds, before.Scanner.MaxDepth = after.Scanner.IntervalSeconds, after.Scanner.MaxDepth
		before.Preview.Segments, before.Proxy = after.Preview.Segments, after.Proxy
		if !reflect.DeepEqual(before, after) {
			t.Fatal("template migration changed an existing effective setting")
		}
		if after.Telegram.UploadDirectory != "2026-09-16" {
			t.Fatal("migration mangled date-like string")
		}
		for _, removed := range []string{"outdated", "interval_seconds:", "max_depth:", "duration_seconds:", "segments:", "future_option:", "future_section:", "api_base_url:", "api_files_root:", "local_files_root:"} {
			if strings.Contains(string(written), removed) {
				t.Errorf("retained stripped key %s", removed)
			}
		}
		assertTemplateStructure(t, written)
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("permissions changed: info=%v err=%v", info, err)
		}
		if manager.observedVersion != version || !reflect.DeepEqual(manager.current, after) {
			t.Fatal("manager snapshot did not follow migrated file")
		}
		if changed, err := manager.SyncTemplate(); err != nil || changed {
			t.Fatalf("second migration changed=%v err=%v", changed, err)
		}
		if again, _, _ := manager.ReadYAML(); !bytes.Equal(written, again) {
			t.Fatal("second migration rewrote the file")
		}
	})

	t.Run("bundled defaults for empty and null documents", func(t *testing.T) {
		want, err := Parse(backend.ConfigTemplate())
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{"", "{}\n", "null\n", "# empty\n", "server: null\n", string(backend.ConfigTemplate())} {
			manager, _ := newManagerForTest(t, source)
			if _, err := manager.SyncTemplate(); err != nil {
				t.Fatalf("source %q: %v", source, err)
			}
			data, _, _ := manager.ReadYAML()
			if got, err := Parse(data); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("source %q did not receive template defaults: %v", source, err)
			}
			assertTemplateStructure(t, data)
		}
	})

	t.Run("resolves aliases and merge keys before stripping", func(t *testing.T) {
		manager, _ := newManagerForTest(t, `defaults: &defaults
  generation: { concurrency: 3, unused: remove }
  server: { listen: ":9876" }
<<: *defaults
preview_defaults: &preview
  enabled: false
preview: *preview
owner: &owner 42
telegram:
  allowed_user_ids: [*owner]
  upload_proxy: "socks5h://proxy.example:1080"
`)
		if _, err := manager.SyncTemplate(); err != nil {
			t.Fatal(err)
		}
		data, _, _ := manager.ReadYAML()
		assertTemplateStructure(t, data)
		cfg, err := Parse(data)
		if err != nil || cfg.Preview.Enabled || cfg.Generation.Concurrency != 3 || cfg.Server.Listen != ":9876" ||
			cfg.Telegram.UploadProxy != "socks5h://proxy.example:1080" || !reflect.DeepEqual(cfg.Telegram.AllowedUserIDs, []int64{42}) {
			t.Fatalf("migration lost inherited settings: %+v err=%v", cfg, err)
		}
	})

	t.Run("persists disabled legacy Bot API Telegram", func(t *testing.T) {
		manager, path := newManagerForTest(t, "telegram:\n  enabled: true\n  bot_token: \"123:legacy_token\"\n  allowed_user_ids: [42]\n")
		if manager.LiveSettings().TelegramEnabled {
			t.Fatal("legacy Bot API Telegram loaded as enabled")
		}
		if changed, err := manager.SyncTemplate(); err != nil || !changed {
			t.Fatalf("SyncTemplate changed=%v err=%v", changed, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if legacy, err := IsLegacyBotAPITelegram(data); err != nil || legacy {
			t.Fatalf("migrated file still marked legacy Telegram: legacy=%v err=%v", legacy, err)
		}
		if cfg, err := Parse(data); err != nil || cfg.Telegram.Enabled || cfg.Telegram.BotToken != "123:legacy_token" || !reflect.DeepEqual(cfg.Telegram.AllowedUserIDs, []int64{42}) {
			t.Fatalf("migrated Telegram = %+v err=%v", cfg, err)
		}
	})
}

func TestSyncTemplateConvertsUnifiedLegacyDataDirectory(t *testing.T) {
	for _, root := range []string{"./data", filepath.Join(t.TempDir(), "existing data")} {
		data, err := yaml.Marshal(map[string]any{
			"storage": map[string]string{"db_path": filepath.Join(root, "video-site.db"), "local_preview_dir": filepath.Join(root, "previews")},
			"logging": map[string]any{"directory": filepath.Join(root, "logs"), "max_total_size_mb": 64},
		})
		if err != nil {
			t.Fatal(err)
		}
		manager, _ := newManagerForTest(t, string(data))
		before, err := Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.SyncTemplate(); err != nil || !changed {
			t.Fatalf("migrate legacy data dir: changed=%v err=%v", changed, err)
		}
		written, _, _ := manager.ReadYAML()
		assertTemplateStructure(t, written)
		if after, err := Parse(written); err != nil || before.Storage != after.Storage || before.Logging.Directory != after.Logging.Directory || after.Logging.MaxTotalSizeMB != 64 {
			t.Fatalf("migration changed effective paths: before=%+v after=%+v err=%v", before, after, err)
		}
		if changed, err := manager.SyncTemplate(); err != nil || changed {
			t.Fatalf("migration not idempotent: changed=%v err=%v", changed, err)
		}
	}
}

func TestSyncTemplateRejectsInvalidAndRollsBackOnApplyFailure(t *testing.T) {
	for _, source := range []string{
		"generation: {concurrency: 99}\n",
		"telegram: {enabled: true}\n",
		"server: {admin: {username: owner, password: secret}}\n",
		"preview: [\n",
	} {
		manager, path := newManagerForTest(t, "{}\n")
		before, version := manager.current, manager.observedVersion
		if err := os.WriteFile(path, []byte(source), 0o640); err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.SyncTemplate(); err == nil || changed {
			t.Fatalf("invalid SyncTemplate(%q) changed=%v err=%v", source, changed, err)
		}
		if data, _ := os.ReadFile(path); string(data) != source || manager.current != before || manager.observedVersion != version {
			t.Fatalf("failed SyncTemplate mutated state for %q", source)
		}
	}

	manager, path := newManagerForTest(t, "{}\n")
	if err := manager.SetApply(func(settings LiveSettings) error {
		if !settings.PreviewEnabled {
			return errors.New("cannot disable preview")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := []byte("preview: {enabled: false}\n")
	if err := os.WriteFile(path, original, 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := manager.SyncTemplate(); err == nil || changed {
		t.Fatalf("failed apply changed=%v err=%v", changed, err)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, original) || !manager.LiveSettings().PreviewEnabled {
		t.Fatal("failed live apply did not restore file and snapshot")
	}
}

func TestMigrateLegacyAdminCredentialsAndRejectRetiredConfig(t *testing.T) {
	const legacyAdminConfig = "# retained comment\nserver:\n  listen: \"127.0.0.1:9192\"\n  admin:\n    username: \"source-owner\"\n    password: \"source-secret\"\n  future_option: \"keep-me\"\nstorage:\n  db_path: \"./data/video-site.db\"\n"

	// Successful migration removes plaintext credentials, preserves comments/permissions, and is idempotent.
	manager, path := newManagerForTest(t, legacyAdminConfig)
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	migrate := func(username, password string) error {
		calls++
		if username != "source-owner" || password != "source-secret" {
			t.Fatalf("wrong legacy credentials: %q", username)
		}
		return nil
	}
	if changed, err := manager.MigrateLegacyAdminCredentials(migrate); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	written, _, err := manager.ReadYAML()
	if err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{"source-owner", "source-secret", "admin:"} {
		if strings.Contains(string(written), removed) {
			t.Fatalf("legacy field %q remains", removed)
		}
	}
	if !strings.Contains(string(written), "# retained comment") {
		t.Fatal("comment lost")
	}
	if afterInfo, err := os.Stat(path); err != nil || afterInfo.Mode().Perm() != beforeInfo.Mode().Perm() {
		t.Fatal("permissions changed")
	}
	if changed, err := manager.MigrateLegacyAdminCredentials(migrate); err != nil || changed || calls != 1 {
		t.Fatalf("second migration changed=%v calls=%d err=%v", changed, calls, err)
	}

	// Import failure preserves file untouched.
	failMgr, failPath := newManagerForTest(t, legacyAdminConfig)
	failure := errors.New("database unavailable")
	if changed, err := failMgr.MigrateLegacyAdminCredentials(func(string, string) error { return failure }); changed || !errors.Is(err, failure) {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if raw, _ := os.ReadFile(failPath); string(raw) != legacyAdminConfig {
		t.Fatal("failed migration modified config")
	}

	// Retired admin config is rejected on ReplaceYAML, Reload, and ReadYAML; never marshaled.
	strictMgr, strictPath := newManagerForTest(t, "server:\n  listen: ':8080'\n")
	if _, err := strictMgr.ReplaceYAML([]byte(legacyAdminConfig), ""); !errors.Is(err, ErrAdminConfigRemoved) {
		t.Fatalf("replace error=%v", err)
	}
	if err := os.WriteFile(strictPath, []byte(legacyAdminConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := strictMgr.Reload(); !errors.Is(err, ErrAdminConfigRemoved) {
		t.Fatalf("reload error=%v", err)
	}
	if _, _, err := strictMgr.ReadYAML(); !errors.Is(err, ErrAdminConfigRemoved) {
		t.Fatalf("read error=%v", err)
	}
	cfg, err := Parse([]byte(legacyAdminConfig))
	if err != nil {
		t.Fatal(err)
	}
	if marshaled, err := yaml.Marshal(cfg); err != nil || validateAdminConfigRemoved(marshaled) != nil || strings.Contains(string(marshaled), "source-secret") {
		t.Fatalf("marshaled config retained admin secret: err=%v", err)
	}
}

func TestParseStartupClampsLegacyLogMaxTotalSize(t *testing.T) {
	tests := []struct {
		source   string
		wantMB   int
		wantMig  LogMaxTotalSizeMigration
		wantFail bool
	}{
		{"{}\n", 30, LogMaxTotalSizeMigration{}, false},
		{"logging:\n  max_total_size_mb: 0\n", 30, LogMaxTotalSizeMigration{}, false},
		{"logging:\n  max_total_size_mb: 1\n", 30, LogMaxTotalSizeMigration{true, 1, 30}, false},
		{"logging:\n  max_total_size_mb: 29\n", 30, LogMaxTotalSizeMigration{true, 29, 30}, false},
		{"logging:\n  max_total_size_mb: 30\n", 30, LogMaxTotalSizeMigration{}, false},
		{"logging:\n  max_total_size_mb: 500\n", 500, LogMaxTotalSizeMigration{}, false},
		{"logging:\n  max_total_size_mb: 501\n", 500, LogMaxTotalSizeMigration{true, 501, 500}, false},
		{"logging:\n  max_total_size_mb: 10240\n", 500, LogMaxTotalSizeMigration{true, 10240, 500}, false},
		{"logging:\n  max_total_size_mb: -1\n", 0, LogMaxTotalSizeMigration{}, true},
		{"logging:\n  max_total_size_mb: 10241\n", 0, LogMaxTotalSizeMigration{}, true},
		{"logging:\n  max_total_size_mb: \"large\"\n", 0, LogMaxTotalSizeMigration{}, true},
	}
	for _, tc := range tests {
		cfg, mig, err := ParseStartup([]byte(tc.source))
		if tc.wantFail {
			if err == nil {
				t.Fatalf("ParseStartup(%q) succeeded, want error", tc.source)
			}
			continue
		}
		if err != nil || cfg.Logging.MaxTotalSizeMB != tc.wantMB || mig != tc.wantMig {
			t.Fatalf("ParseStartup(%q) = mb:%d mig:%+v err:%v", tc.source, cfg.Logging.MaxTotalSizeMB, mig, err)
		}
	}
}

func TestMigrateLegacyLogMaxTotalSizeRewritesAliasesAndRollsBack(t *testing.T) {
	// Clamping up/down preserves comments, permissions, observedVersion, and is idempotent.
	for _, tc := range []struct{ prev, want int }{{15, 30}, {1024, 500}} {
		source := strings.ReplaceAll("# top\nserver:\n  listen: \"127.0.0.1:9999\"\nlogging:\n  level: debug\n  max_total_size_mb: __OLD__ # inline\n  retention_days: 7\n", "__OLD__", strconv.Itoa(tc.prev))
		manager, path := newManagerForTest(t, source)
		if raw, _ := os.ReadFile(path); string(raw) != source {
			t.Fatal("NewManager mutated disk prematurely")
		}
		if manager.LiveSettings().LogMaxTotalSizeMB != tc.want {
			t.Fatalf("live LogMaxTotalSizeMB = %d, want %d", manager.LiveSettings().LogMaxTotalSizeMB, tc.want)
		}
		mig, err := manager.MigrateLegacyLogMaxTotalSize()
		if err != nil || mig != (LogMaxTotalSizeMigration{true, tc.prev, tc.want}) {
			t.Fatalf("mig = %+v err=%v", mig, err)
		}
		written, version, err := manager.ReadYAML()
		if err != nil || manager.observedVersion != version {
			t.Fatalf("ReadYAML err=%v version synced=%v", err, manager.observedVersion == version)
		}
		if cfg, err := Parse(written); err != nil || cfg.Logging.MaxTotalSizeMB != tc.want || !strings.Contains(string(written), "# inline") {
			t.Fatalf("migrated config = %+v err=%v", cfg, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("permissions changed: %v %v", info, err)
		}
		if again, err := manager.MigrateLegacyLogMaxTotalSize(); err != nil || again.Migrated {
			t.Fatalf("second migration = %+v err=%v", again, err)
		}
	}

	// Handles YAML value aliases, section aliases, and merge keys.
	for _, src := range []string{
		"limit: &limit 1024\nlogging:\n  level: debug\n  max_total_size_mb: *limit\n",
		"log_defaults: &d\n  level: debug\n  max_total_size_mb: 1024\nlogging: *d\n",
		"log_defaults: &d\n  level: debug\n  max_total_size_mb: 1024\nlogging:\n  <<: *d\n",
		"defaults: &d\n  logging:\n    level: debug\n    max_total_size_mb: 1024\n<<: *d\n",
	} {
		manager, path := newManagerForTest(t, src)
		if mig, err := manager.MigrateLegacyLogMaxTotalSize(); err != nil || !mig.Migrated || mig.CurrentMB != 500 {
			t.Fatalf("alias migration = %+v err=%v", mig, err)
		}
		if raw, _ := os.ReadFile(path); func() bool {
			cfg, err := Parse(raw)
			return err != nil || cfg.Logging.MaxTotalSizeMB != 500 || cfg.Logging.Level != "debug"
		}() {
			t.Fatalf("strict Parse failed after alias migration:\n%s", raw)
		}
	}

	// Valid and invalid files remain untouched; live-apply failure rolls back; strict ops still reject legacy bounds.
	for _, valid := range []string{"{}\n", "logging:\n  max_total_size_mb: 30\n"} {
		manager, path := newManagerForTest(t, valid)
		if mig, err := manager.MigrateLegacyLogMaxTotalSize(); err != nil || mig.Migrated {
			t.Fatalf("valid file migrated: %+v %v", mig, err)
		}
		if got, _ := os.ReadFile(path); string(got) != valid {
			t.Fatalf("valid file modified: %q", got)
		}
	}
	manager, path := newManagerForTest(t, "logging:\n  max_total_size_mb: 64\n")
	if err := manager.SetApply(func(s LiveSettings) error {
		if s.LogMaxTotalSizeMB == 500 {
			return errors.New("apply rejected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	legacy := []byte("logging:\n  max_total_size_mb: 1024\n")
	if err := os.WriteFile(path, legacy, 0o640); err != nil {
		t.Fatal(err)
	}
	if mig, err := manager.MigrateLegacyLogMaxTotalSize(); err == nil || mig.Migrated {
		t.Fatalf("expected apply rollback, got %+v %v", mig, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, legacy) || manager.LiveSettings().LogMaxTotalSizeMB != 64 {
		t.Fatal("failed apply did not roll back file and snapshot")
	}

	for _, outOfRange := range []string{"logging:\n  max_total_size_mb: 29\n", "logging:\n  max_total_size_mb: 501\n"} {
		if _, err := manager.ReplaceYAML([]byte(outOfRange), ""); err == nil {
			t.Fatalf("ReplaceYAML accepted %q", outOfRange)
		}
		if err := os.WriteFile(path, []byte(outOfRange), 0o640); err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.Reload(); err == nil || changed {
			t.Fatalf("Reload accepted %q", outOfRange)
		}
		if changed, err := manager.SyncTemplate(); err == nil || changed {
			t.Fatalf("SyncTemplate accepted %q", outOfRange)
		}
	}
}

func TestMigrateLegacyRuntimeSettings(t *testing.T) {
	// Migrates nightly.cron_hour, strips retired drives/tags/concurrency limits, preserves comments & unknown nodes.
	manager, path := newManagerForTest(t, `# retained root comment
nightly:
  cron_hour: 3
drives:
  - id: "operator-copy"
    kind: "webdav"
    params:
      base_url: "https://example.com/dav"
tags:
  builtin_pack_enabled: true
preview:
  # keep ffmpeg settings
  ffmpeg_path: /usr/bin/ffmpeg
  concurrency: 5
generation:
  media_concurrency: 4
  thumbnail_concurrency: 2
  preview_concurrency: 3
  fingerprint_concurrency: 4
  future_option: keep
`)
	start := "04:25"
	if changed, err := manager.MigrateLegacyRuntimeSettings(LegacyRuntimeSettings{NightlyStartTime: &start}); err != nil || !changed {
		t.Fatalf("migrate changed=%v err=%v", changed, err)
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	for _, kept := range []string{"# retained root comment", "# keep ffmpeg settings", "future_option: keep", "start_time: 04:25", "timezone: Asia/Shanghai"} {
		if !strings.Contains(text, kept) {
			t.Fatalf("migration lost %q:\n%s", kept, text)
		}
	}
	for _, removed := range []string{"cron_hour:", "drives:", "operator-copy", "builtin_pack_enabled", "media_concurrency", "thumbnail_concurrency", "preview_concurrency", "fingerprint_concurrency"} {
		if strings.Contains(text, removed) {
			t.Fatalf("migration retained %q:\n%s", removed, text)
		}
	}
	if got := manager.LiveSettings(); got.NightlyStartTime != "04:25" || got.GenerationConcurrency != 3 {
		t.Fatalf("live settings = %+v", got)
	}
	if changed, err := manager.MigrateLegacyRuntimeSettings(LegacyRuntimeSettings{}); err != nil || changed {
		t.Fatalf("migration not idempotent: changed=%v err=%v", changed, err)
	}

	// Explicit YAML start_time wins over legacy SQLite value.
	yamlWins, _ := newManagerForTest(t, "nightly:\n  start_time: \"02:10\"\n  cron_hour: 7\n")
	override := "22:45"
	if _, err := yamlWins.MigrateLegacyRuntimeSettings(LegacyRuntimeSettings{NightlyStartTime: &override}); err != nil {
		t.Fatal(err)
	}
	if got := yamlWins.LiveSettings().NightlyStartTime; got != "02:10" {
		t.Fatalf("YAML value did not win: got %q", got)
	}
}

func TestMigrateLegacyTelegramSettings(t *testing.T) {
	manager, _ := newManagerForTest(t, "# keep comment\npreview:\n  enabled: false\ntelegram:\n  enabled: false\n  upload_directory: Existing\n")
	legacy := Telegram{Enabled: true, BotToken: "123:private_token", AllowedUserIDs: []int64{42}, UploadDirectory: "Legacy"}
	if err := manager.MigrateTelegramSettings(legacy); err != nil {
		t.Fatal(err)
	}
	cfg := manager.TelegramSettings()
	if cfg.Enabled || cfg.UploadDirectory != "Existing" || cfg.BotToken != legacy.BotToken || cfg.AllowedUserIDs[0] != 42 {
		t.Fatalf("migrated Telegram = %+v", cfg)
	}
	data, _, err := manager.ReadYAML()
	if err != nil || !strings.Contains(string(data), "# keep comment") {
		t.Fatalf("lost comments: err=%v", err)
	}
	if err := manager.MigrateTelegramSettings(legacy); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := manager.ReadYAML(); !bytes.Equal(data, again) {
		t.Fatal("Telegram migration is not idempotent")
	}
	cfg.AllowedUserIDs[0] = 999
	if manager.TelegramSettings().AllowedUserIDs[0] != 42 {
		t.Fatal("TelegramSettings snapshot is not isolated")
	}

	// Invalid legacy credentials must not modify the file.
	invalidMgr, invalidPath := newManagerForTest(t, "# keep\n{}\n")
	if err := invalidMgr.MigrateTelegramSettings(Telegram{Enabled: true, BotToken: "invalid"}); err == nil {
		t.Fatal("accepted invalid Telegram migration")
	}
	if raw, _ := os.ReadFile(invalidPath); string(raw) != "# keep\n{}\n" {
		t.Fatal("failed Telegram migration modified file")
	}
}
