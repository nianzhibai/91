package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend"
	"gopkg.in/yaml.v3"
)

func TestParseDefaultsAndOverrides(t *testing.T) {
	for _, data := range [][]byte{[]byte("{}"), []byte("server: {listen: ''}"), backend.ConfigTemplate()} {
		cfg, err := Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.Listen != "0.0.0.0:9191" || cfg.Storage.DataDir != "./data" {
			t.Fatalf("unexpected defaults: server=%+v storage=%+v", cfg.Server, cfg.Storage)
		}
	}
	defaults, err := Parse([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	wantExts := []string{".mp4", ".mkv", ".mov", ".webm", ".avi"}
	if !slices.Equal(defaults.Scanner.VideoExtensions, wantExts) {
		t.Fatalf("video extensions = %#v, want %#v", defaults.Scanner.VideoExtensions, wantExts)
	}
	if !defaults.Proxy.AllowsForcedRelay() || !defaults.Preview.Enabled || defaults.Search.MatchDirectory ||
		defaults.Generation.Concurrency != DefaultGenerationConcurrency || defaults.Preview.FFmpegThreads != 1 ||
		defaults.Nightly.CronHour != 1 || defaults.Nightly.StartTime != DefaultNightlyStartTime ||
		defaults.Nightly.Timezone != DefaultNightlyTimezone || defaults.Nightly.Disabled != DefaultNightlyDisabled {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	if !defaults.Logging.IsFileEnabled() || defaults.Logging.Directory != filepath.Join("data", "logs") ||
		defaults.Logging.Level != "info" || defaults.Logging.ConsoleFormat != "text" ||
		defaults.Logging.MaxTotalSizeMB != 30 || defaults.Logging.EffectiveRetentionDays() != 14 {
		t.Fatalf("logging defaults = %+v", defaults.Logging)
	}

	// Example config must not expose database-managed drive definitions.
	var templateDoc map[string]any
	if err := yaml.Unmarshal(backend.ConfigTemplate(), &templateDoc); err != nil {
		t.Fatal(err)
	}
	if _, exists := templateDoc["drives"]; exists {
		t.Fatal("example config still exposes database-managed drive definitions")
	}

	custom, err := Parse([]byte(`
server: { listen: "127.0.0.1:9192" }
scanner: { video_extensions: [".mp4"] }
proxy: { allow_forced_relay: false }
generation: { concurrency: 5 }
nightly: { start_time: "00:15", timezone: Asia/Shanghai, disabled: true, cron_hour: 25 }
logging: { file_enabled: false, level: debug, console_format: json, max_total_size_mb: 500, retention_days: 0 }
tags: { builtin_pack_enabled: legacy-value }
`))
	if err != nil {
		t.Fatal(err)
	}
	if custom.Server.Listen != "127.0.0.1:9192" || !slices.Equal(custom.Scanner.VideoExtensions, []string{".mp4"}) ||
		custom.Proxy.AllowsForcedRelay() || custom.Generation.Concurrency != MaxGenerationConcurrency ||
		custom.Nightly.StartTime != "00:15" || custom.Nightly.Timezone != "Asia/Shanghai" ||
		!custom.Nightly.Disabled || custom.Nightly.CronHour != 1 ||
		custom.Logging.IsFileEnabled() || custom.Logging.Level != "debug" ||
		custom.Logging.ConsoleFormat != "json" || custom.Logging.MaxTotalSizeMB != 500 ||
		custom.Logging.EffectiveRetentionDays() != 0 {
		t.Fatalf("custom overrides = %+v", custom)
	}
	// Boundary values for logging size and retired tag blocks.
	for _, tc := range []struct {
		src  string
		want int
	}{
		{"logging:\n  max_total_size_mb: 0\n", 30},
		{"logging:\n  max_total_size_mb: 30\n", 30},
		{"logging:\n  max_total_size_mb: 256\n", 256},
	} {
		if cfg, err := Parse([]byte(tc.src)); err != nil || cfg.Logging.MaxTotalSizeMB != tc.want {
			t.Fatalf("Parse(%q) = %+v, %v", tc.src, cfg, err)
		}
	}
	if _, err := Parse([]byte("tags: false\n")); err != nil {
		t.Fatalf("retired tags blocked parse: %v", err)
	}
}

func TestParseValidationRejectsInvalidSettings(t *testing.T) {
	for _, source := range []string{
		"logging:\n  level: verbose\n",
		"logging:\n  console_format: xml\n",
		"logging:\n  max_total_size_mb: -1\n",
		"logging:\n  max_total_size_mb: 29\n",
		"logging:\n  max_total_size_mb: 501\n",
		"logging:\n  retention_days: -1\n",
		"logging:\n  retention_days: 3651\n",
		"generation:\n  concurrency: -1\n",
		"generation:\n  concurrency: 6\n",
		"generation:\n  concurrency: abc\n",
		"generation:\n  use_gpu: invalid\n",
		"preview:\n  ffmpeg_threads: -1\n",
		"preview:\n  ffmpeg_threads: 17\n",
		"nightly:\n  disabled: not-a-boolean\n",
	} {
		if _, err := Parse([]byte(source)); err == nil {
			t.Fatalf("Parse(%q) succeeded, want validation error", source)
		}
	}
	if _, err := Parse([]byte("nightly:\n  start_time: \"24:00\"\n")); !errors.Is(err, ErrInvalidNightlyStartTime) {
		t.Fatalf("invalid start_time error = %v, want ErrInvalidNightlyStartTime", err)
	}
	for _, tz := range []string{"Local", "Mars/Olympus"} {
		if _, err := Parse([]byte("nightly:\n  timezone: \"" + tz + "\"\n")); !errors.Is(err, ErrInvalidNightlyTimezone) {
			t.Fatalf("invalid timezone %q error = %v, want ErrInvalidNightlyTimezone", tz, err)
		}
	}
}

func TestDataDirectoryAndDBDirResolution(t *testing.T) {
	baseDir := t.TempDir()
	for _, root := range []string{"./data", "./custom data", filepath.Join(t.TempDir(), "moved data")} {
		t.Run("data_dir/"+root, func(t *testing.T) {
			data, err := yaml.Marshal(map[string]any{"storage": map[string]string{"data_dir": root}})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Storage.DataDir != root || cfg.Storage.DBPath != filepath.Join(root, "91.db") ||
				cfg.Storage.LocalPreviewDir != filepath.Join(root, "previews") || cfg.Logging.Directory != filepath.Join(root, "logs") {
				t.Fatalf("paths do not follow data_dir: %+v, %+v", cfg.Storage, cfg.Logging)
			}
			origStorage, origLogging := cfg.Storage, cfg.Logging
			runtimeStorage, err := ResolveStoragePaths(cfg.Storage, baseDir)
			if err != nil {
				t.Fatal(err)
			}
			runtimeLogging, err := ResolveLoggingPaths(cfg.Logging, baseDir)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Storage != origStorage || !reflect.DeepEqual(cfg.Logging, origLogging) {
				t.Fatal("Resolve* mutated source config")
			}
			wantRoot := root
			if !filepath.IsAbs(wantRoot) {
				wantRoot = filepath.Join(baseDir, root)
			}
			if runtimeStorage.DataDir != wantRoot || runtimeStorage.DBPath != filepath.Join(wantRoot, "91.db") ||
				runtimeStorage.LocalPreviewDir != filepath.Join(wantRoot, "previews") || runtimeLogging.Directory != filepath.Join(wantRoot, "logs") {
				t.Fatalf("runtime paths = %+v, %+v", runtimeStorage, runtimeLogging)
			}
			encoded, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, derived := range []string{"db_path:", "local_preview_dir:", "\n    directory:"} {
				if strings.Contains(string(encoded), derived) {
					t.Fatalf("derived path leaked into YAML: %s", encoded)
				}
			}
			if roundTrip, err := Parse(encoded); err != nil || cfg.Storage != roundTrip.Storage || !reflect.DeepEqual(cfg.Logging, roundTrip.Logging) {
				t.Fatalf("round-trip mismatch: err=%v", err)
			}
		})
	}

	// db_dir overrides only the database location and survives template reconciliation.
	for _, dbDir := range []string{"", "  ", "./ssd", "../database", filepath.Join(t.TempDir(), "fast database")} {
		t.Run("db_dir/"+dbDir, func(t *testing.T) {
			data, err := yaml.Marshal(map[string]any{"storage": map[string]string{"data_dir": "./media", "db_dir": dbDir}})
			if err != nil {
				t.Fatal(err)
			}
			manager, _ := newManagerForTest(t, string(data))
			if _, err := manager.SyncTemplate(); err != nil {
				t.Fatal(err)
			}
			written, _, err := manager.ReadYAML()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Parse(written)
			if err != nil {
				t.Fatal(err)
			}
			wantDBDir := strings.TrimSpace(dbDir)
			if cfg.Storage.DBDir != wantDBDir {
				t.Fatalf("template migration lost db_dir: %+v", cfg.Storage)
			}
			if wantDBDir == "" {
				wantDBDir = "./media"
			}
			if cfg.Storage.DBPath != filepath.Join(wantDBDir, "91.db") ||
				cfg.Storage.LocalPreviewDir != filepath.Join("media", "previews") || cfg.Logging.Directory != filepath.Join("media", "logs") {
				t.Fatalf("db_dir changed unrelated paths: storage=%+v logging=%+v", cfg.Storage, cfg.Logging)
			}
			runtime, err := ResolveStoragePaths(cfg.Storage, baseDir)
			if err != nil {
				t.Fatal(err)
			}
			if !filepath.IsAbs(wantDBDir) {
				wantDBDir = filepath.Join(baseDir, wantDBDir)
			}
			if runtime.DBDir != wantDBDir || runtime.DBPath != filepath.Join(wantDBDir, "91.db") ||
				runtime.DataDir != filepath.Join(baseDir, "media") || runtime.LocalPreviewDir != filepath.Join(baseDir, "media", "previews") {
				t.Fatalf("runtime db_dir = %+v", runtime)
			}
		})
	}
}

func TestDataDirectoryRejectsSplitOrConflictingLegacySettings(t *testing.T) {
	for _, source := range []string{
		"storage: {db_path: /nzb2/video-site.db, local_preview_dir: /nzb1/previews}\nlogging: {directory: /nzb1/logs}\n",
		"storage: {db_path: /nzb/custom.db, local_preview_dir: /nzb/previews}\nlogging: {directory: /nzb/logs}\n",
		"storage: {data_dir: /nzb, db_path: /nzb/video-site.db}\n",
		"storage: {data_dir: /nzb, local_preview_dir: /elsewhere/previews}\n",
		"storage: {data_dir: /nzb}\nlogging: {directory: /elsewhere/logs}\n",
		"logging: {directory: /elsewhere/logs}\n",
	} {
		if _, err := Parse([]byte(source)); err == nil || !strings.Contains(err.Error(), "storage.data_dir") {
			t.Fatalf("Parse(%q) err = %v", source, err)
		}
		manager, path := newManagerForTest(t, "{}\n")
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.SyncTemplate(); err == nil || changed {
			t.Fatalf("SyncTemplate(%q) changed=%v err=%v", source, changed, err)
		}
		if written, err := os.ReadFile(path); err != nil || string(written) != source {
			t.Fatalf("rejected legacy config was overwritten: %v", err)
		}
	}
}

func TestTelegramValidationCredentialsAndRedaction(t *testing.T) {
	for _, input := range []string{
		"telegram:\n  bot_token: secret\n",
		"telegram:\n  enabled: true\n",
		"telegram:\n  enabled: true\n  api_id: 0\n  api_hash: \"\"\n  bot_token: 123:token\n",
		"telegram:\n  max_pending_jobs: -1\n",
		"telegram:\n  download_threads: -1\n",
		"telegram:\n  download_threads: 9\n",
		"telegram:\n  download_threads: 1.5\n",
		"telegram:\n  download_threads: '6'\n",
		"telegram:\n  allowed_user_ids: [-1]\n",
		"telegram:\n  fetch_timeout_seconds: 1\n",
		"telegram:\n  upload_directory: ../outside\n",
		"telegram:\n  upload_directory: /absolute\n",
		"telegram:\n  upload_directory: 'Telegram\\videos'\n",
		"telegram:\n  upload_drive_id: local-upload\n",
		"telegram:\n  upload_proxy: ftp://proxy.example:21\n",
		"telegram:\n  upload_proxy: proxy.example:7890\n",
		"telegram:\n  upload_proxy: http://\n",
		"telegram:\n  connection_proxy: 'socks5://proxy.example:0'\n",
		"telegram:\n  connection_proxy: 'http://proxy.example:7890/path'\n",
	} {
		if _, err := Parse([]byte(input)); err == nil {
			t.Fatalf("accepted invalid Telegram config: %s", input)
		}
	}
	for _, invalid := range []Telegram{
		{APIID: -1}, {APIID: 2147483648}, {APIHash: "invalid"},
		{Enabled: true, APIID: 1, BotToken: "123:token"},
		{Enabled: true, APIHash: "0123456789abcdef0123456789abcdef", BotToken: "123:token"},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("accepted invalid Telegram credentials: %+v", invalid)
		}
	}

	cfg, err := Parse([]byte("telegram:\n  enabled: true\n  api_id: 12345\n  api_hash: ' 0123456789abcdef0123456789abcdef '\n  bot_token: 123:test_token\n  allowed_user_ids: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.MaxFileSizeBytes != 4<<30 || cfg.Telegram.DownloadThreads != 6 || cfg.Telegram.UploadDirectory != "Telegram" {
		t.Fatalf("telegram defaults: %+v", cfg.Telegram)
	}
	for _, threads := range []int{0, 1, 6, 8} {
		parsed, err := Parse([]byte(fmt.Sprintf("telegram:\n  download_threads: %d\n", threads)))
		want := threads
		if want == 0 {
			want = 6
		}
		if err != nil || parsed.Telegram.DownloadThreads != want {
			t.Fatalf("download_threads=%d -> %d err=%v", threads, parsed.Telegram.DownloadThreads, err)
		}
	}

	// Proxy normalization, JSON redaction, and sanitized errors.
	for _, field := range []string{"upload_proxy", "connection_proxy"} {
		for _, proxy := range []string{"", "http://proxy.example:7890", "https://user:PRIVATE_PASS@proxy.example:443", "socks5h://user:p%40ss@proxy.example:1080"} {
			parsed, err := Parse([]byte("telegram:\n  " + field + ": '  " + proxy + "  '\n"))
			if err != nil {
				t.Fatalf("%s=%q: %v", field, proxy, err)
			}
			got := parsed.Telegram.UploadProxy
			if field == "connection_proxy" {
				got = parsed.Telegram.ConnectionProxy
			}
			if got != proxy {
				t.Fatalf("%s not normalized: %q != %q", field, got, proxy)
			}
			raw, err := json.Marshal(parsed.Telegram)
			if err != nil || strings.Contains(string(raw), "proxy") || strings.Contains(string(raw), "PRIVATE_PASS") {
				t.Fatalf("status JSON exposed %s: %s", field, raw)
			}
		}
		if _, err := Parse([]byte("telegram:\n  " + field + ": 'ftp://user:PRIVATE_PASS@proxy.example:bad'\n")); err == nil || strings.Contains(err.Error(), "PRIVATE_PASS") {
			t.Fatalf("expected sanitized error for %s: %v", field, err)
		}
	}
	if raw, err := json.Marshal(cfg.Telegram); err != nil || strings.Contains(string(raw), "0123456789") || strings.Contains(string(raw), "123:test_token") {
		t.Fatalf("status JSON exposed credentials: %s", raw)
	}

	// Legacy Bot API config (omitting api_id/api_hash) loads disabled while keeping token.
	legacy, err := Parse([]byte("telegram:\n  enabled: true\n  bot_token: 123:legacy_token\n  allowed_user_ids: [42]\n"))
	if err != nil || legacy.Telegram.Enabled || legacy.Telegram.BotToken != "123:legacy_token" || len(legacy.Telegram.AllowedUserIDs) != 1 {
		t.Fatalf("legacy Telegram settings: %+v err=%v", legacy, err)
	}
}

func TestYTDLPValidationRedactionAndDefaults(t *testing.T) {
	for _, input := range []string{
		"ytdlp:\n  proxy: ftp://proxy.example:21\n",
		"ytdlp:\n  proxy: proxy.example:7890\n",
		"ytdlp:\n  proxy: http://\n",
		"ytdlp:\n  max_height: -1\n",
		"ytdlp:\n  max_height: 9999\n",
		"ytdlp:\n  max_height: 1080.5\n",
		"ytdlp:\n  max_file_size_bytes: -1\n",
		"ytdlp:\n  max_duration: 10\n",
		"ytdlp:\n  max_playlist_items: 51\n",
		"ytdlp:\n  timeout_seconds: 5\n",
		"ytdlp:\n  concurrency: 4\n",
		"ytdlp:\n  impersonate: '--exec'\n",
		"ytdlp:\n  impersonate: 'chrome;id'\n",
		"ytdlp:\n  format: \"bad\\nline\"\n",
	} {
		if _, err := Parse([]byte(input)); err == nil {
			t.Fatalf("accepted invalid ytdlp config: %s", input)
		}
	}

	cfg, err := Parse([]byte("ytdlp:\n  enabled: true\n  max_height: 0\n  use_source_thumbnail: false\n  impersonate: chrome\n  proxy: '  socks5h://user:PRIVATE_PASS@proxy.example:1080  '\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.YTDLP.Enabled || cfg.YTDLP.EffectiveMaxHeight() != 0 || cfg.YTDLP.UsesSourceThumbnail() ||
		cfg.YTDLP.Impersonate != "chrome" || cfg.YTDLP.Proxy != "socks5h://user:PRIVATE_PASS@proxy.example:1080" ||
		cfg.YTDLP.BinaryPath != DefaultYTDLPBinaryPath || cfg.YTDLP.MaxPlaylistItems != DefaultYTDLPMaxPlaylistItems ||
		cfg.YTDLP.Concurrency != DefaultYTDLPConcurrency {
		t.Fatalf("unexpected parsed ytdlp config: %+v", cfg.YTDLP)
	}
	if raw, err := json.Marshal(cfg.YTDLP); err != nil || strings.Contains(string(raw), "PRIVATE_PASS") || strings.Contains(string(raw), "proxy") {
		t.Fatalf("YTDLP JSON exposed proxy: %s err=%v", raw, err)
	}
	if _, err := Parse([]byte("ytdlp:\n  proxy: 'http://user:PRIVATE_PASS@proxy.example:bad'\n")); err == nil || strings.Contains(err.Error(), "PRIVATE_PASS") {
		t.Fatalf("proxy error leaked secret: %v", err)
	}
}
