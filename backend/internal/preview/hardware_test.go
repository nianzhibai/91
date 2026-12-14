package preview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func hardwareFixture(t *testing.T) (*Hardware, *Generator, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	t.Setenv("GPU_TEST_LOG", logPath)
	ffmpeg := filepath.Join(dir, "ffmpeg")
	writeExecutable(t, ffmpeg, `#!/bin/sh
printf '%s\n' "$*" >> "$GPU_TEST_LOG"
out=""; for arg in "$@"; do out="$arg"; done
case " $* " in
  *" -hwaccel "*)
    if [ "$GPU_TEST_FAIL" = "probe" ]; then
      case " $* " in *" -hwaccel rkmpp "*) case "$out" in *teaser-seg-*) printf "No such filter: scale_rkrga" >&2; exit 1 ;; esac ;; esac
    fi
    if [ "$GPU_TEST_PAUSE" = "yes" ] && [ ! -e "$GPU_TEST_MARKER" ]; then
      touch "$GPU_TEST_MARKER"
      while [ ! -e "$GPU_TEST_RELEASE" ]; do sleep 0.01; done
    fi
    case "$out" in
      *teaser-seg-1-*) [ "$GPU_TEST_FAIL" = "segment" ] && { printf 'Failed to initialise VAAPI connection' >&2; exit 1; } ;;
      *.jpg) [ "$GPU_TEST_FAIL" = "thumbnail" ] && { printf 'Failed setup for format cuda' >&2; exit 1; } ;;
    esac ;;
esac
case "$out" in *.jpg) cp "$GPU_TEST_COVER" "$out"; exit 0 ;; esac
printf 'media-output' > "$out"
`)
	cover := filepath.Join(dir, "cover.jpg")
	writeCoverJPEG(t, cover, 40, 160)
	t.Setenv("GPU_TEST_COVER", cover)
	ffprobe := filepath.Join(dir, "ffprobe")
	writeExecutable(t, ffprobe, "#!/bin/sh\nprintf '%s' '{\"streams\":[{\"codec_type\":\"video\",\"duration\":\"3.0\"}],\"format\":{\"duration\":\"3.0\"}}'\n")
	cfg := Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe, Width: 128, LocalDir: filepath.Join(dir, "previews")}
	h := NewHardware(cfg)
	cfg.Hardware = h
	return h, New(cfg), logPath
}

func TestHardwareProbeCachesAndPrefersRockchipCandidates(t *testing.T) {
	// Candidate priority prefers Rockchip (both mpp_service & mpp-service) over VAAPI and CUDA.
	for _, svc := range []string{"mpp_service", "mpp-service"} {
		dir := t.TempDir()
		_ = os.Mkdir(filepath.Join(dir, "dri"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, svc), nil, 0o600)
		_ = os.WriteFile(filepath.Join(dir, "dri/renderD128"), nil, 0o600)
		cands := hardwareCandidates(dir)
		if len(cands) != 4 || cands[0].kind != "rkmpp" || cands[1].kind != "vaapi" || cands[3].kind != "cuda" {
			t.Fatalf("%s candidates = %+v", svc, cands)
		}
	}

	// Probe verifies both assets, caches results, and explicit Probe re-runs while canceled Probe keeps prior detection.
	h, _, logPath := hardwareFixture(t)
	s := h.Check(context.Background())
	if !s.Checked || !s.Available || s.Enabled || s.Backend == "" {
		t.Fatalf("probe = %+v", s)
	}
	calls, _ := os.ReadFile(logPath)
	h.Check(context.Background())
	h.SetEnabled(context.Background(), true)
	after, _ := os.ReadFile(logPath)
	if string(calls) != string(after) || !h.Status().Enabled {
		t.Fatal("cached check re-probed or failed to enable")
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if canceled := h.Probe(cctx); canceled.Available || !h.Status().Available {
		t.Fatalf("canceled probe mutated prior detection: %+v / %+v", canceled, h.Status())
	}

	// Rockchip probe runs production pipeline and falls through to CUDA when Rockchip fails.
	h2, _, log2 := hardwareFixture(t)
	if b, err := h2.probeCandidates(context.Background(), []*hardwareBackend{{kind: "rkmpp", device: "/dev/mpp_service"}}); err != nil || b == nil || b.kind != "rkmpp" {
		t.Fatalf("rockchip probe = %+v err=%v", b, err)
	}
	if data, _ := os.ReadFile(log2); !strings.Contains(string(data), "-c:v h264_rkmpp") || strings.Contains(string(data), "hwupload") {
		t.Fatalf("bad rockchip pipeline:\n%s", data)
	}
	t.Setenv("GPU_TEST_FAIL", "probe")
	if b, err := h2.probeCandidates(context.Background(), []*hardwareBackend{{kind: "rkmpp", device: "/dev/mpp_service"}, {kind: "cuda", device: "0"}}); err != nil || b == nil || b.kind != "cuda" {
		t.Fatalf("rockchip fallback = %+v err=%v", b, err)
	}
}

func TestGPUFallbackToCPUAndNonHardwareErrorGuards(t *testing.T) {
	// Thumbnail failure falls back to CPU once.
	h, gen, logPath := hardwareFixture(t)
	h.checked, h.enabled, h.backend = true, true, &hardwareBackend{kind: "cuda", device: "0"}
	t.Setenv("GPU_TEST_FAIL", "thumbnail")
	if _, err := gen.GenerateThumbnail(context.Background(), &drives.StreamLink{URL: "src.mp4"}, "v1", 100); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(mustRead(t, logPath))), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "-hwaccel cuda") || strings.Contains(lines[1], "-hwaccel") || h.Status().FallbackCount != 1 {
		t.Fatalf("thumb fallback = %v count=%d", lines, h.Status().FallbackCount)
	}

	// Mid-preview failure restarts entire teaser on CPU and cleans up temp files.
	h2, gen2, log2 := hardwareFixture(t)
	h2.checked, h2.enabled, h2.backend = true, true, &hardwareBackend{kind: "rkmpp", device: "/dev/mpp_service"}
	t.Setenv("GPU_TEST_FAIL", "segment")
	path, err := gen2.generatePath(context.Background(), &drives.StreamLink{URL: "src.mp4"}, 300)
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(gen2.cfg.LocalDir); len(entries) != 1 || filepath.Join(gen2.cfg.LocalDir, entries[0].Name()) != path || h2.Status().FallbackCount != 1 {
		t.Fatalf("mid-preview fallback failed: entries=%v status=%+v", entries, h2.Status())
	}
	_ = log2

	// Network errors, invalid input, cancellation, and HLS cancel causes must NOT trigger CPU fallback.
	for _, msg := range []string{"HTTP 429 Too Many Requests (cuda)", "Server returned 403 Forbidden (vaapi)", "Invalid data found when processing input"} {
		if hardwareFailure(&hardwareProcessingError{err: errors.New(msg)}) {
			t.Fatalf("non-GPU error classified as GPU: %s", msg)
		}
	}
	if !hardwareFailure(&hardwareProcessingError{err: errors.New("Cannot allocate memory")}) {
		t.Fatal("driver error did not allow fallback")
	}
	h3, gen3, _ := hardwareFixture(t)
	h3.checked, h3.enabled, h3.backend = true, true, &hardwareBackend{kind: "cuda", device: "0"}
	cctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("HLS media HTTP status=412")
	cancel(cause)
	if _, err := gen3.GenerateThumbnail(cctx, &drives.StreamLink{URL: "src.mp4"}, "v", 120); !errors.Is(err, cause) || h3.Status().FallbackCount != 0 {
		t.Fatalf("HLS cancel cause triggered fallback: err=%v count=%d", err, h3.Status().FallbackCount)
	}
}

func TestDisablingGPUAffectsOnlySubsequentAssets(t *testing.T) {
	h, gen, logPath := hardwareFixture(t)
	h.checked, h.enabled, h.backend = true, true, &hardwareBackend{kind: "cuda", device: "0"}
	marker, release := logPath+".started", logPath+".release"
	t.Setenv("GPU_TEST_PAUSE", "yes")
	t.Setenv("GPU_TEST_MARKER", marker)
	t.Setenv("GPU_TEST_RELEASE", release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := gen.generatePath(ctx, &drives.StreamLink{URL: "src.mp4"}, 300); done <- err }()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("preview did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.SetEnabled(ctx, false)
	_ = os.WriteFile(release, nil, 0o600)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := gen.GenerateThumbnail(ctx, &drives.StreamLink{URL: "src.mp4"}, "next", 100); err != nil {
		t.Fatal(err)
	}
	calls := string(mustRead(t, logPath))
	lines := strings.Split(strings.TrimSpace(calls), "\n")
	if strings.Count(calls, "-hwaccel cuda") != 4 || strings.Contains(lines[len(lines)-1], "-hwaccel") {
		t.Fatalf("unexpected GPU/CPU transition:\n%s", calls)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
