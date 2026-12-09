package ytdlp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nianzhibai/91/backend/internal/config"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2026.12.06", "2026.12.10", -1},
		{"2026.12.10", "2026.12.06", 1},
		{"2026.12.10", "2026.12.10", 0},
		{"v2026.12.10", "2026.12.10", 0},
		{"2026.12.10", "2026.12.10.232815", -1},
		{"2026.12.10.2", "2026.12.10.1", 1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func writeFakeYTDLPBinary(t *testing.T, path, version string) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires Unix")
	}
	script := []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '" + version + "'; exit 0; fi\nexit 0\n")
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, script, 0o755); err != nil {
			t.Fatal(err)
		}
		invalidateBinaryVersionCache(path)
	}
	return script
}

func TestResolveBinaryPrefersNewerBetweenManagedAndSystem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable test")
	}
	root := t.TempDir()
	toolsDir := filepath.Join(root, "tools")
	sysDir := filepath.Join(root, "sysbin")
	managed := filepath.Join(toolsDir, "yt-dlp")
	system := filepath.Join(sysDir, "yt-dlp")

	writeFakeYTDLPBinary(t, managed, "2026.10.01")
	writeFakeYTDLPBinary(t, system, "2026.12.06")
	t.Setenv("PATH", sysDir)

	cfg := config.YTDLP{BinaryPath: "yt-dlp", ToolsRoot: toolsDir}
	if got := ResolveBinary(cfg); got != system {
		t.Fatalf("expected newer system binary %q, got %q", system, got)
	}

	writeFakeYTDLPBinary(t, managed, "2026.12.20")
	if got := ResolveBinary(cfg); got != managed {
		t.Fatalf("expected newer managed binary %q, got %q", managed, got)
	}
}

func TestCheckUpdateAndVerifiedBinaryUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable test")
	}
	root := t.TempDir()
	sysDir := filepath.Join(root, "sysbin")
	writeFakeYTDLPBinary(t, filepath.Join(sysDir, "yt-dlp"), "2026.12.06")
	t.Setenv("PATH", sysDir)

	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\nytdlp:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	assetName, ok := AssetNameForPlatform(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Skipf("unsupported test platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	newBinary := writeFakeYTDLPBinary(t, "", "2026.12.20")
	sum := sha256.Sum256(newBinary)
	validHash := hex.EncodeToString(sum[:])
	serveHash := validHash

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "2026.12.20",
				"html_url": "https://github.com/yt-dlp/yt-dlp/releases/tag/2026.12.20",
				"assets": []map[string]string{
					{"name": assetName, "browser_download_url": srv.URL + "/bin"},
					{"name": "SHA2-256SUMS", "browser_download_url": srv.URL + "/sums"},
				},
			})
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", serveHash, assetName)
		case "/bin":
			_, _ = w.Write(newBinary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	woke := 0
	svc := NewService(ServiceConfig{
		ConfigManager: cfgManager,
		ReleaseAPIURL: srv.URL + "/release",
		HTTPClient:    srv.Client(),
	})
	svc.SetWake(func() { woke++ })

	ctx := context.Background()
	check, err := svc.CheckUpdate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if check.CurrentVersion != "2026.12.06" || check.LatestVersion != "2026.12.20" || !check.HasUpdate || !check.CanUpdate {
		t.Fatalf("unexpected update check: %+v", check)
	}

	// Tampered checksum must fail without writing managed binary.
	serveHash = strings.Repeat("0", 64)
	if _, err := svc.UpdateBinary(ctx); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "tools", "yt-dlp")); !os.IsNotExist(err) {
		t.Fatalf("tampered update created managed binary: %v", err)
	}

	// Valid checksum installs into data_dir/tools/yt-dlp and wakes workers.
	serveHash = validHash
	res, err := svc.UpdateBinary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.PreviousVersion != "2026.12.06" || res.CurrentVersion != "2026.12.20" || res.BinaryPath != filepath.Join(root, "tools", "yt-dlp") {
		t.Fatalf("unexpected update result: %+v", res)
	}
	if woke != 1 {
		t.Fatalf("expected wake after update, got %d", woke)
	}

	// Subsequent check/update reports already up to date.
	check2, err := svc.CheckUpdate(ctx)
	if err != nil || check2.HasUpdate || check2.CurrentVersion != "2026.12.20" {
		t.Fatalf("post-update check failed: %+v err=%v", check2, err)
	}
	res2, err := svc.UpdateBinary(ctx)
	if err != nil || res2.Updated || res2.CurrentVersion != "2026.12.20" {
		t.Fatalf("second update should be no-op: %+v err=%v", res2, err)
	}
}
