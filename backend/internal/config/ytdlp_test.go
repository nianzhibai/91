package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestYTDLPConfigValidationAndDefaults(t *testing.T) {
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
			t.Fatalf("accepted invalid config: %s", input)
		}
	}

	cfg, err := Parse([]byte("ytdlp:\n  enabled: true\n  max_height: 0\n  use_source_thumbnail: false\n  impersonate: chrome\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.YTDLP.Enabled || cfg.YTDLP.EffectiveMaxHeight() != 0 || cfg.YTDLP.UsesSourceThumbnail() || cfg.YTDLP.Impersonate != "chrome" {
		t.Fatalf("unexpected parsed ytdlp config: %+v", cfg.YTDLP)
	}
	if cfg.YTDLP.BinaryPath != DefaultYTDLPBinaryPath || cfg.YTDLP.MaxPlaylistItems != DefaultYTDLPMaxPlaylistItems || cfg.YTDLP.Concurrency != DefaultYTDLPConcurrency {
		t.Fatalf("unexpected defaults: %+v", cfg.YTDLP)
	}
}

func TestYTDLPProxyRedactionAndHotReload(t *testing.T) {
	cfg, err := Parse([]byte("ytdlp:\n  proxy: '  socks5h://user:PRIVATE_PASS@proxy.example:1080  '\n"))
	if err != nil || cfg.YTDLP.Proxy != "socks5h://user:PRIVATE_PASS@proxy.example:1080" {
		t.Fatalf("proxy normalize failed: %q err=%v", cfg.YTDLP.Proxy, err)
	}
	raw, err := json.Marshal(cfg.YTDLP)
	if err != nil || strings.Contains(string(raw), "PRIVATE_PASS") || strings.Contains(string(raw), "proxy") {
		t.Fatalf("YTDLP JSON exposed proxy: %s err=%v", raw, err)
	}
	if _, err := Parse([]byte("ytdlp:\n  proxy: 'http://user:PRIVATE_PASS@proxy.example:bad'\n")); err == nil || strings.Contains(err.Error(), "PRIVATE_PASS") {
		t.Fatalf("proxy error leaked secret: %v", err)
	}

	manager, _ := newManagerForTest(t, "ytdlp:\n  enabled: false\n")
	_, version, err := manager.ReadYAML()
	if err != nil {
		t.Fatal(err)
	}
	res, err := manager.ReplaceYAML([]byte("ytdlp:\n  enabled: true\n  max_height: 2160\n  concurrency: 2\n"), version)
	if err != nil {
		t.Fatal(err)
	}
	if res.RestartRequired {
		t.Fatal("ytdlp config edit unexpectedly required restart")
	}
	if !res.Settings.YTDLPEnabled || !manager.YTDLPSettings().Enabled || manager.YTDLPSettings().EffectiveMaxHeight() != 2160 {
		t.Fatalf("live ytdlp settings did not update: %+v", manager.YTDLPSettings())
	}
}
