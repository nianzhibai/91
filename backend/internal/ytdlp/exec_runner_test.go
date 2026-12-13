package ytdlp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestStderrCaptureKeepsFinalErrorAfterWarnings(t *testing.T) {
	const failure = "ERROR: HTTP Error 412: Precondition Failed"
	buf := limitedBuffer{limit: len(failure)}
	for _, chunk := range []string{"WARNING: retrying\n", failure} {
		if n, err := buf.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("stderr write: got %d bytes, %v, want %d", n, err, len(chunk))
		}
	}
	if got := buf.String(); got != failure {
		t.Fatalf("lost final error at capture limit: %q", got)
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

func TestExecRunnerEmitsProgressAndRemuxesDownloadedVideo(t *testing.T) {
	requireYTDLP(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	fixturePath := filepath.Join(t.TempDir(), "fragmented.mp4")
	if out, err := exec.Command(
		"ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=green:s=64x64:d=0.5",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=0.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest",
		"-movflags", "+frag_keyframe+empty_moov",
		fixturePath,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate fragmented mp4 fixture: %v\n%s", err, out)
	}
	payload, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "video.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()

	cfg := execRunnerConfig(t)
	runner := &ExecRunner{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var (
		sawDownloading bool
		sawFinished    bool
		maxDownloaded  int64
		maxTotal       int64
	)
	res, err := runner.Download(ctx, cfg, "ffmpeg", DownloadRequest{
		JobID: "progress-test",
		URL:   srv.URL + "/video.mp4",
	}, func(p Progress) {
		if p.Status == "downloading" {
			sawDownloading = true
		}
		if p.Status == "finished" {
			sawFinished = true
		}
		if p.DownloadedBytes > maxDownloaded {
			maxDownloaded = p.DownloadedBytes
		}
		if p.TotalBytes > maxTotal {
			maxTotal = p.TotalBytes
		}
	})
	if err != nil {
		t.Fatalf("ExecRunner.Download failed: %v", err)
	}
	defer os.RemoveAll(res.TempDir)

	if !sawDownloading || !sawFinished || maxDownloaded <= 0 || maxTotal <= 0 {
		t.Fatalf("expected yt-dlp progress callbacks, got downloading=%v finished=%v maxDownloaded=%d maxTotal=%d",
			sawDownloading, sawFinished, maxDownloaded, maxTotal)
	}
	stillNeedsRemux, err := mp4NeedsFaststartRemux(res.FilePath)
	if err != nil || stillNeedsRemux {
		t.Fatalf("expected downloaded fMP4 to be normalized to faststart: stillNeeds=%v err=%v", stillNeedsRemux, err)
	}
}

func TestResolveFFmpegLocationForYTDLP(t *testing.T) {
	if got := resolveFFmpegLocation(""); got != "" {
		t.Fatalf("expected empty location for empty input, got %q", got)
	}
	missing := filepath.Join(t.TempDir(), "missing-ffmpeg")
	if got := resolveFFmpegLocation(missing); got != "" {
		t.Fatalf("expected empty location for missing path, got %q", got)
	}
	argsWithoutFFmpeg := commonYTDLPArgs(config.YTDLP{}, missing, "")
	for _, arg := range argsWithoutFFmpeg {
		if arg == "--ffmpeg-location" {
			t.Fatalf("expected --ffmpeg-location to be omitted when path is missing: %q", argsWithoutFFmpeg)
		}
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	got := resolveFFmpegLocation("ffmpeg")
	if !filepath.IsAbs(got) {
		t.Fatalf("expected bare ffmpeg command to resolve to an absolute path, got %q", got)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("resolved ffmpeg path %q does not exist: %v", got, err)
	}
}
