package ytdlp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

// These tests run the real yt-dlp binary so that an argument it rejects fails
// here instead of on every download. They target a closed local port and need
// no network access.

const unreachableVideoURL = "http://127.0.0.1:1/video"

const testCookies = "# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue\n"

func requireYTDLP(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp not installed")
	}
	return bin
}

// execRunnerConfig enables every optional argument that does not depend on
// optional yt-dlp features (impersonation needs curl_cffi).
func execRunnerConfig(t *testing.T) config.YTDLP {
	t.Helper()
	cfg := config.YTDLP{Enabled: true}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not installed")
	}
	cfg.JSRuntimePath = shell
	cfg.CookiesRoot = t.TempDir()
	cfg.WorkRoot = filepath.Join(t.TempDir(), "work")
	if err := os.WriteFile(filepath.Join(cfg.CookiesRoot, "default.txt"), []byte(testCookies), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestYTDLPAcceptsProbeAndDownloadArguments(t *testing.T) {
	bin := requireYTDLP(t)
	cfg := execRunnerConfig(t)
	runDir := t.TempDir()
	cookieFile := filepath.Join(runDir, "cookies.txt")
	if err := os.WriteFile(cookieFile, []byte(testCookies), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"probe":    probeArgs(cfg, "ffmpeg", unreachableVideoURL, cookieFile),
		"download": downloadArgs(cfg, "ffmpeg", DownloadRequest{JobID: "job", URL: unreachableVideoURL, PlaylistItem: 1}, runDir, cookieFile),
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		_, stderr, err := runCommandOutput(ctx, bin, args)
		cancel()
		if err == nil {
			t.Fatalf("%s: yt-dlp unexpectedly succeeded against a closed port", name)
		}
		// Option errors come from the argument parser as "yt-dlp: error:";
		// accepted arguments reach the extractor, which reports "ERROR:".
		if strings.Contains(stderr, "yt-dlp: error:") || !strings.Contains(stderr, "ERROR:") {
			t.Fatalf("%s: yt-dlp rejected arguments %q:\n%s", name, args, stderr)
		}
	}
}

func TestExecRunnerUsesPrivateCookieCopyAndCleansUp(t *testing.T) {
	requireYTDLP(t)
	cfg := execRunnerConfig(t)
	cookiePath := filepath.Join(cfg.CookiesRoot, "default.txt")
	runner := &ExecRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, probeErr := runner.Probe(ctx, cfg, "ffmpeg", unreachableVideoURL)
	_, downloadErr := runner.Download(ctx, cfg, "ffmpeg", DownloadRequest{JobID: "job", URL: unreachableVideoURL}, nil)
	for name, err := range map[string]error{"probe": probeErr, "download": downloadErr} {
		var sourceErr *mediaimport.SourceError
		if !errors.As(err, &sourceErr) || sourceErr.RetryAfter <= 0 {
			t.Fatalf("%s: want a retryable connection error, got %v", name, err)
		}
	}
	// yt-dlp rewrites its --cookies file on exit, so only a copy may be passed.
	got, err := os.ReadFile(cookiePath)
	if err != nil || !bytes.Equal(got, []byte(testCookies)) {
		t.Fatalf("uploaded cookie file changed: %q, %v", got, err)
	}
	leftovers, err := os.ReadDir(cfg.WorkRoot)
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("run directories left behind: %v, %v", leftovers, err)
	}
}
