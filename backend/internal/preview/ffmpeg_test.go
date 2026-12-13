package preview

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func (g *Generator) generatePath(ctx context.Context, link *drives.StreamLink, duration float64) (string, error) {
	media, err := g.Generate(ctx, link, duration, MediaRequest{Teaser: true})
	return media.TeaserPath, err
}

func (g *Generator) generatePathWithLinkRefresh(ctx context.Context, first *drives.StreamLink, duration float64, refresh func(context.Context) (*drives.StreamLink, error)) (string, error) {
	media, err := g.GenerateWithLinkRefresh(ctx, first, duration, MediaRequest{Teaser: true}, refresh)
	return media.TeaserPath, err
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func countMarkerLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func writeCoverJPEG(t *testing.T, path string, low, span uint8) {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 160, 90))
	for y := range 90 {
		for x := range 160 {
			img.SetGray(x, y, color.Gray{Y: low + uint8(int(span)*x/159)})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceFilePreservesHardLinkedBackupSnapshot(t *testing.T) {
	dir := t.TempDir()
	dst, snap, src := filepath.Join(dir, "video.mp4"), filepath.Join(dir, "snap.mp4"), filepath.Join(dir, "new.mp4")
	_ = os.WriteFile(dst, []byte("original"), 0o600)
	if err := os.Link(dst, snap); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	_ = os.WriteFile(src, []byte("updated"), 0o600)
	if err := replaceFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "updated" {
		t.Fatalf("dst = %q", got)
	}
	if got, _ := os.ReadFile(snap); string(got) != "original" {
		t.Fatalf("hard-linked snapshot mutated: %q", got)
	}
}

func TestTeaserPlanWindowsAndCoverSelection(t *testing.T) {
	// Long, short, and tiny video plans + continuity & TeaserSourceWindows parity.
	longPlan := buildTeaserPlan(Config{}, 1000)
	if len(longPlan.starts) != 4 || longPlan.eachSec != 3 {
		t.Fatalf("long plan = %+v", longPlan)
	}
	windows := TeaserSourceWindows(1000)
	if len(windows) != len(longPlan.starts) || math.Abs(windows[0].Start.Seconds()-longPlan.starts[0]) > 1e-6 {
		t.Fatalf("windows mismatch: %+v vs %+v", windows, longPlan)
	}
	if short := buildTeaserPlan(Config{}, 20); len(short.starts) != 3 || short.eachSec != 3 {
		t.Fatalf("short plan = %+v", short)
	}
	if tiny := buildTeaserPlan(Config{}, 2); len(tiny.starts) != 1 || tiny.eachSec != 2 {
		t.Fatalf("tiny plan = %+v", tiny)
	}
	if requiredTeaserSegments(204, 4, false) != 4 || requiredTeaserSegments(204, 4, true) != 2 || requiredTeaserSegments(20, 3, false) != 1 {
		t.Fatal("required teaser segments mismatch")
	}

	// Cover selection prefers usable frame closest to middle, falling back to highest contrast.
	dir := t.TempDir()
	mk := func(name string, low, span uint8) string {
		p := filepath.Join(dir, name+".jpg")
		writeCoverJPEG(t, p, low, span)
		return p
	}
	black, washed, flat, early, late := mk("black", 0, 10), mk("washed", 235, 20), mk("flat", 120, 8), mk("early", 40, 160), mk("late", 60, 120)
	broken := filepath.Join(dir, "broken.jpg")
	_ = os.WriteFile(broken, []byte("not-a-jpg"), 0o600)
	if got := pickCover([]coverCandidate{{broken, 50}, {black, 51}, {early, 20}, {late, 70}, {flat, 50}}, 50); got != late {
		t.Fatalf("cover = %s, want late", filepath.Base(got))
	}
	if got := pickCover([]coverCandidate{{black, 50}, {washed, 10}, {flat, 90}}, 50); got != washed {
		t.Fatalf("fallback cover = %s, want washed", filepath.Base(got))
	}
	if offs := thumbnailOffsets(1000); len(offs) != 6 || offs[0] != 500 {
		t.Fatalf("thumbnailOffsets(1000) = %v", offs)
	}
}

func TestProbeDurationSelectionAndErrorRedaction(t *testing.T) {
	dir := t.TempDir()
	ffprobe := filepath.Join(dir, "ffprobe")
	// Prefer main video stream over corrupt container timeline, ignoring stderr warnings.
	writeExecutable(t, ffprobe, "#!/bin/sh\necho 'WARNING: corrupt' >&2\nprintf '%s' '{\"streams\":[{\"codec_type\":\"video\",\"duration\":\"120.5\"}],\"format\":{\"duration\":\"99999\"}}'\n")
	gen := New(Config{FFprobePath: ffprobe})
	if dur, err := gen.Probe(context.Background(), &drives.StreamLink{URL: "v.mp4"}); err != nil || math.Abs(dur-120.5) > 0.01 {
		t.Fatalf("probe video stream = %v err=%v", dur, err)
	}
	// Fallback to format duration when stream duration is missing.
	writeExecutable(t, ffprobe, "#!/bin/sh\nprintf '%s' '{\"streams\":[{\"codec_type\":\"video\"}],\"format\":{\"duration\":\"45.0\"}}'\n")
	if dur, err := gen.Probe(context.Background(), &drives.StreamLink{URL: "v.mp4"}); err != nil || math.Abs(dur-45.0) > 0.01 {
		t.Fatalf("probe format fallback = %v err=%v", dur, err)
	}

	// 429 becomes RateLimitError; signed URLs redacted from error strings.
	err429 := ffmpegCommandError("ffmpeg", errors.New("exit 1"), []byte("Server returned 429 Too Many Requests"))
	if _, ok := drives.RateLimitRetryAfter(err429); !ok {
		t.Fatalf("429 not RateLimitError: %v", err429)
	}
	redacted := ffmpegCommandError("ffmpeg", errors.New("exit 1"), []byte("https://cdn.example/v.mp4?token=SECRET_TOKEN: 403 Forbidden"))
	if strings.Contains(redacted.Error(), "SECRET_TOKEN") {
		t.Fatalf("signed URL leaked: %v", redacted)
	}
}

func TestFFmpegLinkSecurityAndWebDAVRedirectIsolation(t *testing.T) {
	// Dedicated user-agent without leaking cookies to ffmpeg args.
	args := strings.Join(ffmpegHTTPInputOptions(&drives.StreamLink{
		URL: "https://download.example/v.mp4", Headers: http.Header{"User-Agent": {"115Browser"}, "Cookie": {"UID=secret"}},
	}), "\n")
	if !strings.Contains(args, "-user_agent\n115Browser") || strings.Contains(args, "UID=secret") {
		t.Fatalf("bad http input args: %s", args)
	}
	if !shouldProxyFFmpegLink(&drives.StreamLink{URL: "https://cdnfhnfile.115cdn.net/f.mp4"}) ||
		!shouldProxyFFmpegLink(&drives.StreamLink{URL: "https://ex/f.mp4", Headers: http.Header{"Cookie": {"s=1"}}}) ||
		shouldProxyFFmpegLink(&drives.StreamLink{URL: "https://download.example/f.mp4"}) {
		t.Fatal("shouldProxyFFmpegLink mismatch")
	}

	// Loopback proxy sends WebDAV credentials to origin only, stripping them on redirect target.
	originHdr := make(chan http.Header, 1)
	targetHdr := make(chan http.Header, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHdr <- r.Header.Clone()
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "2345")
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHdr <- r.Header.Clone()
		http.Redirect(w, r, target.URL+"/v.mp4", http.StatusFound)
	}))
	defer origin.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxied, cleanup, err := prepareFFmpegLink(ctx, &drives.StreamLink{
		URL: origin.URL + "/dav/v.mp4", PassThroughRedirects: true,
		Headers: http.Header{"Authorization": {"Basic secret"}, "Cookie": {"s=secret"}, "User-Agent": {"91-webdav"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	req, _ := http.NewRequest(http.MethodGet, proxied.URL, nil)
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" {
		t.Fatalf("loopback = %d %q", resp.StatusCode, body)
	}
	oh, th := <-originHdr, <-targetHdr
	if oh.Get("Authorization") != "Basic secret" || th.Get("Authorization") != "" || th.Get("Cookie") != "" || th.Get("User-Agent") != "91-webdav" {
		t.Fatalf("headers origin=%v target=%v", oh, th)
	}
}

func TestDegradedTeaserFloorBudgetsAndCancellation(t *testing.T) {
	mkStub := func(t *testing.T, okSegs int, blockedStage string) *Generator {
		dir := t.TempDir()
		ffmpeg := filepath.Join(dir, "ffmpeg")
		writeExecutable(t, ffmpeg, fmt.Sprintf(`#!/bin/sh
out=""; for a in "$@"; do out="$a"; done
case " $* " in *" -f concat "*) : > %[1]q/concat-started; [ %[3]q = concat ] && exec sleep 30; printf 'concat' > "$out"; exit 0 ;; esac
c=$(cat %[1]q/c 2>/dev/null || echo 0); c=$((c+1)); printf '%%s' "$c" > %[1]q/c
if [ "$c" -gt %[2]d ]; then
  : > %[1]q/segments-blocked
  [ %[3]q = empty ] && exit 0
  [ %[3]q = refresh ] && { printf 'Server returned 403 Forbidden' >&2; exit 1; }
  exec sleep 30
fi
printf 'seg' > "$out"
`, dir, okSegs, blockedStage))
		ffprobe := filepath.Join(dir, "ffprobe")
		writeExecutable(t, ffprobe, fmt.Sprintf(`#!/bin/sh
in=""; for a in "$@"; do in="$a"; done
case "$in" in *teaser-seg-*) ;; *) : > %[1]q/val-started; [ %[2]q = validation ] && exec sleep 30 ;; esac
printf '{"streams":[{"codec_type":"video","duration":"3.0"}],"format":{"duration":"3.0"}}'
`, dir, blockedStage))
		return New(Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe, LocalDir: filepath.Join(dir, "out")})
	}

	// 2/4 segments accepted as degraded; 1/4 rejected below floor.
	if path, err := mkStub(t, 2, "empty").generatePath(context.Background(), &drives.StreamLink{URL: "v.mp4"}, 204); err != nil || path == "" {
		t.Fatalf("2/4 degraded failed: %q %v", path, err)
	}
	if _, err := mkStub(t, 1, "empty").generatePath(context.Background(), &drives.StreamLink{URL: "v.mp4"}, 204); err == nil {
		t.Fatal("1/4 accepted below floor")
	}

	// Segment budget expiration finishes usable segments (2/4) without refreshing; finish budget bounds concat.
	gBudget := mkStub(t, 2, "segments")
	gBudget.segmentBudget = 300 * time.Millisecond
	refreshes := 0
	if path, err := gBudget.generatePathWithLinkRefresh(context.Background(), &drives.StreamLink{URL: "v.mp4"}, 204, func(context.Context) (*drives.StreamLink, error) {
		refreshes++
		return nil, errors.New("unexpected")
	}); err != nil || path == "" || refreshes != 0 {
		t.Fatalf("budget finish = %q refreshes=%d err=%v", path, refreshes, err)
	}
	gConcat := mkStub(t, 4, "concat")
	gConcat.finishTimeout = 100 * time.Millisecond
	if _, err := gConcat.generatePath(context.Background(), &drives.StreamLink{URL: "v.mp4"}, 204); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concat budget err = %v", err)
	}

	// Cancellation aborts without degraded concat and cleans up temp files.
	gCancel := mkStub(t, 3, "segments")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := gCancel.generatePath(ctx, &drives.StreamLink{URL: "v.mp4"}, 204); done <- err }()
	marker := filepath.Join(filepath.Dir(gCancel.cfg.FFmpegPath), "segments-blocked")
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v", err)
	}
	if entries, _ := os.ReadDir(gCancel.cfg.LocalDir); len(entries) != 0 {
		t.Fatalf("temp files leaked: %v", entries)
	}
}

func TestColorMetadataLazyRepairAndProbeErrors(t *testing.T) {
	// Targets only reserved/broken streams on supported codecs.
	got := colorRepairInputOptions([]sourceColorStream{
		{Index: 1, CodecName: "h264", ColorSpace: "reserved", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084"},
		{Index: 4, CodecName: "hevc", ColorSpace: "bt2020nc", ColorPrimaries: "reserved0", ColorTransfer: "reserved"},
		{Index: 6, CodecName: "h264", ColorSpace: "bt709", ColorPrimaries: "bt709", ColorTransfer: "bt709"},
		{Index: 7, CodecName: "av1", ColorSpace: "reserved"},
	})
	want := []string{"-bsf:1", "h264_metadata=matrix_coefficients=2", "-bsf:4", "hevc_metadata=colour_primaries=2:transfer_characteristics=2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("colorRepairInputOptions = %v, want %v", got, want)
	}

	// Lazy probe reused until URL changes, and retries after transient probe 429.
	dir := t.TempDir()
	ffmpeg, ffprobe := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "ffprobe")
	cmds, probes := filepath.Join(dir, "cmds"), filepath.Join(dir, "probes")
	writeExecutable(t, ffmpeg, fmt.Sprintf("#!/bin/sh\nprintf 'c\\n' >> %q\nfor a in \"$@\"; do [ \"$a\" = '-bsf:1' ] && exit 0; done\nprintf 'Invalid color space' >&2; exit 1\n", cmds))
	writeExecutable(t, ffprobe, fmt.Sprintf("#!/bin/sh\nprintf 'p\\n' >> %q\nprintf 'Server returned 429 Too Many Requests' >&2; exit 1\n", probes))
	gen := New(Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe})
	var repair sourceColorRepair
	link := &drives.StreamLink{URL: "first.mp4"}
	if _, err := gen.runMediaCommand(context.Background(), link, link, nil, nil, &repair); err == nil {
		t.Fatal("expected 429 error")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok {
		t.Fatalf("429 lost: %v", err)
	}
	writeExecutable(t, ffprobe, fmt.Sprintf("#!/bin/sh\nprintf 'p\\n' >> %q\nprintf '{\"streams\":[{\"index\":1,\"codec_name\":\"h264\",\"color_space\":\"reserved\"}]}'\n", probes))
	for _, u := range []string{"first.mp4", "first.mp4", "refreshed.mp4"} {
		l := &drives.StreamLink{URL: u}
		if _, err := gen.runMediaCommand(context.Background(), l, l, nil, nil, &repair); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
	if countMarkerLines(t, probes) != 3 {
		t.Fatalf("probes = %d, want 3 (1 failed + 2 urls)", countMarkerLines(t, probes))
	}
}

func TestPlannedSignatureAndRealFFmpegSinglePassMedia(t *testing.T) {
	// Unit check: plannedSignature drops fallback segments and skips short videos.
	dir := t.TempDir()
	writeFrames := func(name string, seed byte) string {
		raw := make([]byte, 6*mediasig.GridSize*mediasig.GridSize)
		for i := range raw {
			raw[i] = byte(i/7) ^ seed
		}
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, raw, 0o644)
		return p
	}
	sig, complete := plannedSignature(90, []float64{13.5, 34.2}, []teaserSegmentResult{
		{teaserSegmentCandidate: teaserSegmentCandidate{start: 13.5}, signature: writeFrames("p.gray", 1)},
		{teaserSegmentCandidate: teaserSegmentCandidate{start: 22.5}, signature: ""},
	}, 3)
	if sig == nil || complete || len(sig.Frames) != 6 {
		t.Fatalf("partial sig = %+v complete=%v", sig, complete)
	}
	if s, _ := plannedSignature(5, []float64{1}, nil, 3); s != nil {
		t.Fatal("short video got signature")
	}

	// Real ffmpeg single-pass teaser + thumbnail + signature matches direct extraction.
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	source := filepath.Join(dir, "source.mp4")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "mandelbrot=size=160x120:rate=10:maxiter=100:end_pts=60", "-t", "60",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "24", source).CombinedOutput(); err != nil {
		t.Fatalf("make source: %v: %s", err, out)
	}
	gen := New(Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe, Width: 160, LocalDir: filepath.Join(dir, "out")})
	media, err := gen.Generate(ctx, &drives.StreamLink{URL: source}, 60, MediaRequest{Teaser: true, Thumbnail: true})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if media.Signature == nil || !media.SignatureComplete || media.TeaserPath == "" || media.ThumbnailPath == "" {
		t.Fatalf("media = %+v", media)
	}
	if err := gen.validateGeneratedTeaser(ctx, media.TeaserPath); err != nil {
		t.Fatalf("teaser invalid: %v", err)
	}
	var clips []mediasig.Clip
	for _, w := range TeaserSourceWindows(60) {
		clips = append(clips, mediasig.Clip{Path: source, Offset: w.Start, Window: w})
	}
	direct, err := mediasig.Extract(ctx, ffmpeg, 60*time.Second, clips)
	if err != nil {
		t.Fatal(err)
	}
	if cmp := mediasig.Compare(media.Signature, direct); cmp.Verdict != mediasig.VerdictStrong {
		t.Fatalf("signature compare = %+v, want strong", cmp)
	}
}
