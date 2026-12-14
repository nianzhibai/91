package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newManagerForTest(t *testing.T, source string) (*Manager, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(source), 0o640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	manager, err := NewManager(path)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	return manager, path
}

func TestManagerVersionConflictAndExternalReload(t *testing.T) {
	manager, path := newManagerForTest(t, "nightly:\n  start_time: \"01:00\"\n")
	original, _ := os.ReadFile(path)
	if _, err := manager.ReplaceYAML([]byte("nightly:\n  start_time: \"02:00\"\n"), "stale"); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale ReplaceYAML error = %v, want ErrVersionConflict", err)
	}
	if written, _ := os.ReadFile(path); !bytes.Equal(written, original) {
		t.Fatalf("stale write changed file:\n%s", written)
	}

	var applied []LiveSettings
	if err := manager.SetApply(func(settings LiveSettings) error {
		applied = append(applied, settings)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("nightly:\n  disabled: true\n  start_time: \"06:30\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := manager.Reload(); err != nil || !changed {
		t.Fatalf("reload changed=%v err=%v", changed, err)
	}
	want := DefaultLiveSettings()
	want.NightlyDisabled = true
	want.NightlyStartTime = "06:30"
	if got := manager.LiveSettings(); got != want {
		t.Fatalf("settings = %#v, want %#v", got, want)
	}
	if err := os.WriteFile(path, []byte("nightly:\n  start_time: \"99:00\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := manager.Reload(); err == nil || changed {
		t.Fatalf("invalid reload changed=%v err=%v", changed, err)
	}
	if got := manager.LiveSettings(); got != want || len(applied) != 2 {
		t.Fatalf("invalid reload corrupted last good state: settings=%#v applied=%d", got, len(applied))
	}
}

func TestManagerRestoresYAMLAndLiveSnapshotWhenLiveApplyFails(t *testing.T) {
	manager, path := newManagerForTest(t, "nightly:\n  start_time: \"01:00\"\npreview:\n  enabled: true\n")
	var applied []LiveSettings
	if err := manager.SetApply(func(settings LiveSettings) error {
		applied = append(applied, settings)
		if !settings.PreviewEnabled {
			return errors.New("catalog unavailable")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original, version, err := manager.ReadYAML()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := manager.ReplaceYAML([]byte("nightly:\n  start_time: \"01:00\"\npreview:\n  enabled: false\n"), version); err == nil || !strings.Contains(err.Error(), "catalog unavailable") {
		t.Fatalf("replace error = %v, want live apply failure", err)
	}
	if written, err := os.ReadFile(path); err != nil || !bytes.Equal(written, original) {
		t.Fatalf("failed live apply changed YAML: err=%v\n%s", err, written)
	}
	if !manager.LiveSettings().PreviewEnabled {
		t.Fatalf("failed live apply changed snapshot: %#v", manager.LiveSettings())
	}
	if len(applied) != 3 || !applied[0].PreviewEnabled || applied[1].PreviewEnabled || !applied[2].PreviewEnabled {
		t.Fatalf("apply sequence = %#v, want current, rejected candidate, rollback", applied)
	}
}

func TestManagerHotReloadsLiveSettingsWithoutRestart(t *testing.T) {
	manager, path := newManagerForTest(t, "{}\n")
	if manager.LiveSettings().UseGPU || DefaultLiveSettings().UseGPU {
		t.Fatal("GPU must be opt-in")
	}
	var lastApplied LiveSettings
	if err := manager.SetApply(func(settings LiveSettings) error {
		lastApplied = settings
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_, version, _ := manager.ReadYAML()
	valid := []byte(`
generation: { use_gpu: true }
preview: { enabled: false }
search: { match_directory: true }
ytdlp: { enabled: true, max_height: 2160, concurrency: 2 }
telegram:
  enabled: true
  api_id: 12345
  api_hash: 0123456789abcdef0123456789abcdef
  bot_token: 123:private_token
  upload_proxy: http://proxy.example:7890
  connection_proxy: socks5h://proxy.example:1080
`)
	res, err := manager.ReplaceYAML(valid, version)
	if err != nil || res.RestartRequired {
		t.Fatalf("live update = %+v err=%v", res, err)
	}
	if !lastApplied.UseGPU || lastApplied.PreviewEnabled || !lastApplied.SearchMatchDirectory ||
		!lastApplied.YTDLPEnabled || manager.YTDLPSettings().EffectiveMaxHeight() != 2160 ||
		!manager.TelegramSettings().Enabled ||
		manager.TelegramSettings().UploadProxy != "http://proxy.example:7890" ||
		manager.TelegramSettings().ConnectionProxy != "socks5h://proxy.example:1080" {
		t.Fatalf("live settings did not apply: live=%+v tg=%+v ytdlp=%+v", lastApplied, manager.TelegramSettings(), manager.YTDLPSettings())
	}

	// Invalid updates leave persisted file and live state intact without leaking proxy secrets.
	for _, bad := range []string{
		"preview: { enabled: invalid }\n",
		"telegram: { enabled: true, api_id: 12345, api_hash: 0123456789abcdef0123456789abcdef, bot_token: invalid }\n",
		"telegram: { connection_proxy: 'ftp://user:PRIVATE_PASSWORD@host' }\n",
	} {
		if _, err := manager.ReplaceYAML([]byte(bad), res.Version); err == nil || strings.Contains(err.Error(), "PRIVATE_PASSWORD") {
			t.Fatalf("invalid update %q error = %v", bad, err)
		}
	}
	if disk, _, _ := manager.ReadYAML(); !bytes.Equal(disk, valid) || !manager.TelegramSettings().Enabled {
		t.Fatal("invalid update mutated persisted or live config")
	}

	// External edit + restart persistence.
	if err := os.WriteFile(path, []byte("generation: { use_gpu: false }\npreview: { enabled: false }\ntelegram: { enabled: false }\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := manager.Reload(); err != nil || !changed || lastApplied.UseGPU || manager.TelegramSettings().Enabled {
		t.Fatalf("external reload: changed=%v err=%v live=%+v", changed, err, lastApplied)
	}
	if reopened, err := NewManager(path); err != nil || reopened.LiveSettings().PreviewEnabled {
		t.Fatalf("reopened manager lost persisted preview=false: %v", err)
	}
}

func TestRestartRequiredComparisonAndDataDirectoryChanges(t *testing.T) {
	before := []byte("nightly:\n  start_time: \"01:00\"\nfuture:\n  value: one\n")
	liveOnly := []byte("nightly:\n  disabled: true\n  start_time: \"03:15\"\n  timezone: Asia/Shanghai\ntags:\n  builtin_pack_enabled: false\ngeneration:\n  concurrency: 3\nlogging:\n  level: debug\n  max_total_size_mb: 64\n  retention_days: 7\nfuture:\n  value: one\n")
	if hasRestartRequiredChange(before, liveOnly) {
		t.Fatal("live-only values were reported as restart-required")
	}
	if !hasRestartRequiredChange(before, []byte("nightly:\n  start_time: \"03:15\"\nfuture:\n  value: two\n")) {
		t.Fatal("unknown non-live value should require restart")
	}
	for _, source := range []string{"storage: {data_dir: ./moved}\n", "storage: {data_dir: ./data, db_dir: ./ssd}\n"} {
		manager, _ := newManagerForTest(t, "storage: {data_dir: ./data}\n")
		if result, err := manager.ReplaceYAML([]byte(source), ""); err != nil || !result.RestartRequired {
			t.Fatalf("directory change %q: result=%+v err=%v", source, result, err)
		}
	}
}

func TestTelegramStorageUsesStartupDataRootAndLiveDirectoryOverride(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte("storage:\n  data_dir: "+filepath.Join(root, "data")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(root, "data", "telegram")
	if manager.TelegramSettings().LocalFilesRoot != expected {
		t.Fatalf("default Telegram root = %q, want %q", manager.TelegramSettings().LocalFilesRoot, expected)
	}
	if res, err := manager.ReplaceYAML([]byte("storage:\n  data_dir: "+filepath.Join(root, "next")+"\n"), ""); err != nil || !res.RestartRequired || manager.TelegramSettings().LocalFilesRoot != expected {
		t.Fatalf("pending restart moved active Telegram storage: res=%+v err=%v", res, err)
	}
	next := filepath.Join(root, "telegram-custom")
	if _, err := manager.ReplaceYAML([]byte("telegram:\n  storage_directory: "+next+"\n"), ""); err != nil || manager.TelegramSettings().LocalFilesRoot != next {
		t.Fatalf("explicit Telegram directory did not apply: root=%q err=%v", manager.TelegramSettings().LocalFilesRoot, err)
	}
}
