package ytdlp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

func buildMP4Box(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func TestMP4FaststartDetectionNormalizationAndFallbacks(t *testing.T) {
	dir := t.TempDir()
	writeBoxes := func(name string, boxes ...[]byte) string {
		var data []byte
		for _, b := range boxes {
			data = append(data, b...)
		}
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, data, 0o600)
		return p
	}
	ftyp := buildMP4Box("ftyp", []byte("isom\x00\x00\x00\x01isomavc1"))
	moov := buildMP4Box("moov", make([]byte, 32))
	moof := buildMP4Box("moof", make([]byte, 16))
	mdat := buildMP4Box("mdat", make([]byte, 64))

	for _, tc := range []struct {
		path string
		want bool
	}{
		{writeBoxes("faststart.mp4", ftyp, moov, mdat), false},
		{writeBoxes("fmp4.mp4", ftyp, moov, moof, mdat), true},
		{writeBoxes("tail.mp4", ftyp, mdat, moov), true},
		{writeBoxes("clip.mkv", ftyp, mdat, moov), false},
		{writeBoxes("notmp4.mp4", []byte("not-an-mp4")), false},
	} {
		if got, err := mp4NeedsFaststartRemux(tc.path); err != nil || got != tc.want {
			t.Fatalf("%s: got %v err=%v, want %v", tc.path, got, err, tc.want)
		}
	}

	// Disk-low aborts with WaitForAvailability; missing ffmpeg falls back to original file.
	ctx := context.Background()
	fmp4Path := filepath.Join(dir, "fmp4.mp4")
	info, _ := os.Stat(fmp4Path)
	_, err := normalizeMP4Faststart(ctx, ctx, "ffmpeg", fmp4Path, dir, info.Size(), 100<<20, func(int64) bool { return true }, nil)
	var se *mediaimport.SourceError
	if !errors.As(err, &se) || !se.WaitForAvailability {
		t.Fatalf("expected disk-low SourceError, got %v", err)
	}
	if gotSize, err := normalizeMP4Faststart(ctx, ctx, filepath.Join(dir, "missing-ffmpeg"), fmp4Path, dir, info.Size(), 100<<20, nil, nil); err != nil || gotSize != info.Size() {
		t.Fatalf("missing ffmpeg fallback: size=%d err=%v", gotSize, err)
	}

	// Real ffmpeg remux converts fragmented MP4 into clean faststart and becomes no-op on re-run.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	realPath := filepath.Join(dir, "real.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=0.4", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=0.4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", "-movflags", "+frag_keyframe+empty_moov", realPath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v\n%s", err, out)
	}
	fi, _ := os.Stat(realPath)
	remuxed := false
	newSize, err := normalizeMP4Faststart(ctx, ctx, "ffmpeg", realPath, dir, fi.Size(), 100<<20, nil, func() { remuxed = true })
	if err != nil || !remuxed || newSize <= 0 {
		t.Fatalf("normalize = size=%d remuxed=%v err=%v", newSize, remuxed, err)
	}
	if needs, err := mp4NeedsFaststartRemux(realPath); err != nil || needs {
		t.Fatalf("still needs remux: %v %v", needs, err)
	}
	remuxedAgain := false
	if same, err := normalizeMP4Faststart(ctx, ctx, "ffmpeg", realPath, dir, newSize, 100<<20, nil, func() { remuxedAgain = true }); err != nil || same != newSize || remuxedAgain {
		t.Fatalf("re-run not no-op: same=%d remuxed=%v err=%v", same, remuxedAgain, err)
	}
}

func TestBinaryResolutionAndVerifiedUpdate(t *testing.T) {
	if CompareVersions("2026.12.06", "2026.12.10") != -1 || CompareVersions("v2026.12.10", "2026.12.10") != 0 || CompareVersions("2026.12.10.2", "2026.12.10.1") != 1 {
		t.Fatal("CompareVersions mismatch")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable test")
	}
	writeFakeBin := func(path, version string) []byte {
		script := []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '" + version + "'; exit 0; fi\nexit 0\n")
		if path != "" {
			_ = os.MkdirAll(filepath.Dir(path), 0o755)
			_ = os.WriteFile(path, script, 0o755)
			invalidateBinaryVersionCache(path)
		}
		return script
	}

	root := t.TempDir()
	toolsDir, sysDir := filepath.Join(root, "tools"), filepath.Join(root, "sysbin")
	managed, system := filepath.Join(toolsDir, "yt-dlp"), filepath.Join(sysDir, "yt-dlp")
	writeFakeBin(managed, "2026.10.01")
	writeFakeBin(system, "2026.12.06")
	t.Setenv("PATH", sysDir)
	if got := ResolveBinary(config.YTDLP{BinaryPath: "yt-dlp", ToolsRoot: toolsDir}); got != system {
		t.Fatalf("ResolveBinary = %q, want %q", got, system)
	}
	_ = os.Remove(managed)

	cfgPath := filepath.Join(root, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\nytdlp:\n  enabled: true\n"), 0o600)
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	assetName, ok := AssetNameForPlatform(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Skip("unsupported platform")
	}
	newBinary := writeFakeBin("", "2026.12.20")
	sum := sha256.Sum256(newBinary)
	validHash := hex.EncodeToString(sum[:])
	serveHash := validHash

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "2026.12.20",
				"assets": []map[string]string{
					{"name": assetName, "browser_download_url": srv.URL + "/bin"},
					{"name": "SHA2-256SUMS", "browser_download_url": srv.URL + "/sums"},
				},
			})
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", serveHash, assetName)
		case "/bin":
			_, _ = w.Write(newBinary)
		}
	}))
	defer srv.Close()

	woke := 0
	svc := NewService(ServiceConfig{ConfigManager: cfgManager, ReleaseAPIURL: srv.URL + "/release", HTTPClient: srv.Client()})
	svc.SetWake(func() { woke++ })
	ctx := context.Background()

	// Tampered checksum must fail without writing binary.
	serveHash = strings.Repeat("0", 64)
	if _, err := svc.UpdateBinary(ctx); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected checksum failure, got %v", err)
	}
	if _, err := os.Stat(managed); !os.IsNotExist(err) {
		t.Fatalf("tampered update created binary: %v", err)
	}

	// Valid checksum installs and wakes workers; repeat is no-op.
	serveHash = validHash
	if res, err := svc.UpdateBinary(ctx); err != nil || !res.Updated || res.CurrentVersion != "2026.12.20" || woke != 1 {
		t.Fatalf("valid update = %+v woke=%d err=%v", res, woke, err)
	}
	if res, err := svc.UpdateBinary(ctx); err != nil || res.Updated {
		t.Fatalf("repeat update = %+v err=%v", res, err)
	}
}

func TestExecRunnerArgumentsCookiesAndDownload(t *testing.T) {
	bin, err := exec.LookPath("yt-dlp")
	if err != nil {
		t.Skip("yt-dlp not installed")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not installed")
	}
	const testCookies = "# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue\n"
	cfg := config.YTDLP{Enabled: true, JSRuntimePath: shell, CookiesRoot: t.TempDir(), WorkRoot: filepath.Join(t.TempDir(), "work")}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cookiePath := filepath.Join(cfg.CookiesRoot, "default.txt")
	_ = os.WriteFile(cookiePath, []byte(testCookies), 0o600)

	// Probe/download args accepted by real yt-dlp, private cookie copy untouched, temp work dirs cleaned up.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	argCookie := filepath.Join(t.TempDir(), "cookies.txt")
	_ = os.WriteFile(argCookie, []byte(testCookies), 0o600)
	for name, args := range map[string][]string{
		"probe":    probeArgs(cfg, "ffmpeg", "http://127.0.0.1:1/video", argCookie),
		"download": downloadArgs(cfg, "ffmpeg", DownloadRequest{JobID: "job", URL: "http://127.0.0.1:1/video", PlaylistItem: 1}, t.TempDir(), argCookie),
	} {
		_, stderr, err := runCommandOutput(ctx, bin, args)
		if err == nil || strings.Contains(stderr, "yt-dlp: error:") || !strings.Contains(stderr, "ERROR:") {
			t.Fatalf("%s rejected args: err=%v stderr=%s", name, err, stderr)
		}
	}
	runner := &ExecRunner{}
	_, err = runner.Probe(ctx, cfg, "ffmpeg", "http://127.0.0.1:1/video")
	var se *mediaimport.SourceError
	if !errors.As(err, &se) || se.RetryAfter <= 0 {
		t.Fatalf("expected retryable error, got %v", err)
	}
	if got, _ := os.ReadFile(cookiePath); !bytes.Equal(got, []byte(testCookies)) {
		t.Fatal("cookie file mutated")
	}
	if leftovers, _ := os.ReadDir(cfg.WorkRoot); len(leftovers) != 0 {
		t.Fatalf("leftover work dirs: %v", leftovers)
	}

	// Real download emits progress and faststart-normalizes fMP4.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	fixturePath := filepath.Join(t.TempDir(), "frag.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=green:s=64x64:d=0.4", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=0.4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", "-movflags", "+frag_keyframe+empty_moov", fixturePath).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	payload, _ := os.ReadFile(fixturePath)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "video.mp4", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	defer srv.Close()
	sawFinished := false
	res, err := runner.Download(ctx, cfg, "ffmpeg", DownloadRequest{JobID: "p", URL: srv.URL + "/video.mp4"}, func(p Progress) {
		if p.Status == "finished" {
			sawFinished = true
		}
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	defer os.RemoveAll(res.TempDir)
	if needs, err := mp4NeedsFaststartRemux(res.FilePath); err != nil || needs || !sawFinished {
		t.Fatalf("download remux/progress failed: needs=%v err=%v finished=%v", needs, err, sawFinished)
	}
}
