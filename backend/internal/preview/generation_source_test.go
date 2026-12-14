package preview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
)

type hlsTestDrive struct {
	*previewFakeDrive
	resolve        func(bool) (*drives.GenerationSource, error)
	preferOriginal bool
}

func (d *hlsTestDrive) GenerationSource(_ context.Context, _ string, refresh bool) (*drives.GenerationSource, error) {
	return d.resolve(refresh)
}
func (d *hlsTestDrive) PreferOriginalForGeneration() bool { return d.preferOriginal }

func TestGenerationInputRefreshBudgetRateLimitAuthAndCancel(t *testing.T) {
	// 403/412 shares 1 refresh budget across probe+run and falls back to original; 429 stops immediately.
	for _, status := range []int{403, 429} {
		var reqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reqs.Add(1)
			w.Header().Set("Retry-After", "11")
			w.WriteHeader(status)
		}))
		resolutions := 0
		drv := &hlsTestDrive{previewFakeDrive: &previewFakeDrive{kind: "quark"}, resolve: func(bool) (*drives.GenerationSource, error) {
			resolutions++
			return &drives.GenerationSource{Protocol: "hls", Link: &drives.StreamLink{URL: srv.URL}, RefreshStatuses: []int{403, 412}}, nil
		}}
		input, err := resolveGenerationInput(context.Background(), drv, "file")
		if err != nil {
			t.Fatal(err)
		}
		op := func(_ context.Context, link *drives.StreamLink) error {
			if link.URL == "https://video.example/clip.mp4" {
				return nil
			}
			resp, err := srv.Client().Get(link.URL)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return nil
		}
		_, err = input.probe(context.Background(), func(ctx context.Context, link *drives.StreamLink) (float64, error) { return 8, op(ctx, link) })
		if status == 429 {
			if delay, ok := drives.RateLimitRetryAfter(err); !ok || delay != 11*time.Second || drv.streamCalls != 0 || resolutions != 1 {
				t.Fatalf("429: err=%v orig=%d res=%d", err, drv.streamCalls, resolutions)
			}
		} else {
			if err != nil || drv.streamCalls != 1 || resolutions != 2 {
				t.Fatalf("403 fallback: err=%v orig=%d res=%d", err, drv.streamCalls, resolutions)
			}
			if err := input.run(context.Background(), op); err != nil || resolutions != 2 {
				t.Fatalf("repeat recovery: err=%v res=%d", err, resolutions)
			}
		}
		input.Close()
		srv.Close()
	}

	// Auth failure and caller cancellation stop without resolving original.
	for _, cancelCase := range []bool{false, true} {
		drv := &generationPreviewDrive{previewFakeDrive: &previewFakeDrive{kind: "quark"}}
		ctx, cancel := context.WithCancel(context.Background())
		input, err := resolveGenerationInput(ctx, drv, "file")
		if err != nil {
			t.Fatal(err)
		}
		err = input.run(ctx, func(context.Context, *drives.StreamLink) error {
			if cancelCase {
				cancel()
				return context.Canceled
			}
			return &drives.ProviderError{Kind: drives.ProviderErrorAuth, Err: errors.New("expired")}
		})
		input.Close()
		cancel()
		if err == nil || drv.streamCalls != 0 {
			t.Fatalf("cancel=%v: err=%v orig=%d", cancelCase, err, drv.streamCalls)
		}
	}
}

func TestOriginalFirstPrefersOriginalAndFallsBackToHLSOnce(t *testing.T) {
	// Success skips HLS lookup entirely.
	hlsCalls := 0
	drv := &hlsTestDrive{
		previewFakeDrive: &previewFakeDrive{kind: "p115"},
		preferOriginal:   true,
		resolve:          func(bool) (*drives.GenerationSource, error) { hlsCalls++; return nil, errors.New("unexpected") },
	}
	input, err := resolveGenerationInput(context.Background(), drv, "file")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = input.probe(context.Background(), func(context.Context, *drives.StreamLink) (float64, error) { return 12, nil })
	_ = input.run(context.Background(), func(context.Context, *drives.StreamLink) error { return nil })
	input.Close()
	if hlsCalls != 0 || drv.streamCalls != 1 {
		t.Fatalf("original-first hit HLS: hls=%d orig=%d", hlsCalls, drv.streamCalls)
	}

	// Decode failure falls back to HLS, reuses HLS across stages, and never loops back to original if refreshed HLS rejects.
	var srvHits atomic.Int32
	rejectAll := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if rejectAll || srvHits.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}))
	defer srv.Close()
	var refreshes []bool
	drv2 := &hlsTestDrive{
		previewFakeDrive: &previewFakeDrive{kind: "p115"},
		preferOriginal:   true,
		resolve: func(refresh bool) (*drives.GenerationSource, error) {
			refreshes = append(refreshes, refresh)
			return &drives.GenerationSource{Protocol: "hls", Link: &drives.StreamLink{URL: srv.URL + "/index.m3u8"}, RefreshStatuses: []int{403}}, nil
		},
	}
	in2, err := resolveGenerationInput(context.Background(), drv2, "file")
	if err != nil {
		t.Fatal(err)
	}
	defer in2.Close()
	err = in2.run(context.Background(), func(_ context.Context, link *drives.StreamLink) error {
		if link.Protocol == "" {
			return fmt.Errorf("only generated 0/4 teaser segments: %w", context.DeadlineExceeded)
		}
		resp, err := srv.Client().Get(link.URL)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil
	})
	if err != nil || len(refreshes) != 2 || refreshes[0] || !refreshes[1] || drv2.streamCalls != 1 {
		t.Fatalf("fallback refresh failed: err=%v refreshes=%v orig=%d", err, refreshes, drv2.streamCalls)
	}

	// Terminal / throttling errors never fall back to HLS.
	for _, termErr := range []error{
		&drives.RateLimitError{Provider: "p115", Err: errors.New("429")},
		errors.New("ffmpeg: Server returned 405 Method Not Allowed"),
		&drives.ProviderError{Kind: drives.ProviderErrorAuth, Err: errors.New("not login")},
		errDurationUnavailable,
	} {
		called := 0
		d := &hlsTestDrive{previewFakeDrive: &previewFakeDrive{kind: "p115"}, preferOriginal: true, resolve: func(bool) (*drives.GenerationSource, error) { called++; return nil, nil }}
		in, _ := resolveGenerationInput(context.Background(), d, "file")
		gotErr := in.run(context.Background(), func(context.Context, *drives.StreamLink) error { return termErr })
		in.Close()
		if !errors.Is(gotErr, termErr) || called != 0 {
			t.Fatalf("terminal %v fell back to HLS: called=%d err=%v", termErr, called, gotErr)
		}
	}
}

func TestHLSRealFFmpegGenerationAndRecovery(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	mediaDir := t.TempDir()
	key := filepath.Join(mediaDir, "key")
	_ = os.WriteFile(key, []byte("0123456789abcdef"), 0o600)
	info := filepath.Join(mediaDir, "keyinfo")
	_ = os.WriteFile(info, []byte("key\n"+key+"\n"), 0o600)
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10", "-t", "6", "-an",
		"-c:v", "libx264", "-threads", "1", "-pix_fmt", "yuv420p", "-g", "10", "-sc_threshold", "0", "-hls_time", "1", "-hls_playlist_type", "vod",
		"-hls_key_info_file", info, "-hls_segment_filename", filepath.Join(mediaDir, "segment-%d.bin"), filepath.Join(mediaDir, "index.m3u8")).CombinedOutput(); err != nil {
		t.Fatalf("create hls fixture: %v %s", err, out)
	}

	var cookie atomic.Value
	cookie.Store("session=first")
	var rejectInitial, rateLimitSeg atomic.Bool
	refreshes := 0
	files := http.FileServer(http.Dir(mediaDir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rateLimitSeg.Load() && r.URL.Path == "/segment-0.bin" {
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == "/expired.m3u8" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if r.Header.Get("Cookie") != cookie.Load().(string) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer srv.Close()
	root, _ := url.Parse(srv.URL)
	drv := &hlsTestDrive{previewFakeDrive: &previewFakeDrive{kind: "quark", streamErr: errors.New("unexpected original")}}
	drv.resolve = func(refresh bool) (*drives.GenerationSource, error) {
		path := "/index.m3u8"
		if rejectInitial.Load() && !refresh {
			path = "/expired.m3u8"
		}
		if refresh {
			refreshes++
		}
		return &drives.GenerationSource{Protocol: "hls", Link: &drives.StreamLink{URL: srv.URL + path}, Relay: &drives.HLSRelay{AllowedHosts: []string{root.Host}, Authorize: func(req *http.Request) { req.Header.Set("Cookie", cookie.Load().(string)) }}, RefreshStatuses: []int{403, 412}}, nil
	}

	// Ambient proxy must not break loopback relay.
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")
	cat, video := seedPreviewTestVideo(t, "hls-real")
	gen := New(Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe, LocalDir: t.TempDir(), Width: 160, FFmpegThreads: 1})
	if NewThumbnailJob(gen, cat, drv).Run(ctx, video) != generation.StepSettled {
		t.Fatal("thumbnail did not settle")
	}
	cur, _ := cat.GetVideo(ctx, video.ID)
	cookie.Store("session=rotated")
	rejectInitial.Store(true)
	if NewMediaJob(gen, cat, drv).Run(ctx, cur) != generation.StepSettled {
		t.Fatal("media job did not settle after refresh")
	}
	if cur, _ := cat.GetVideo(ctx, video.ID); cur.PreviewStatus != "ready" || refreshes != 1 || drv.streamCalls != 0 {
		t.Fatalf("after hls media: status=%q refreshes=%d orig=%d", cur.PreviewStatus, refreshes, drv.streamCalls)
	}

	// Segment 429 propagates Retry-After without refreshing or canceling parent context.
	rejectInitial.Store(false)
	rateLimitSeg.Store(true)
	in, err := resolveGenerationInput(ctx, drv, "file")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	_, err = in.probe(ctx, func(c context.Context, l *drives.StreamLink) (float64, error) { return gen.Probe(c, l) })
	if delay, ok := drives.RateLimitRetryAfter(err); !ok || delay != 17*time.Second || ctx.Err() != nil {
		t.Fatalf("segment 429: err=%v ctxErr=%v", err, ctx.Err())
	}
}
