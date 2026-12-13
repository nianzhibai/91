package fingerprint

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/generation"
)

func TestComputeSamplingLocalAndRemote(t *testing.T) {
	ctx := context.Background()

	// Sample ranges cover whole small file and non-overlapping head/middle/tail above threshold.
	whole := sampleCount * sampleSize
	if got := sampleRanges(whole); len(got) != 1 || got[0] != (byteRange{start: 0, length: whole}) {
		t.Fatalf("ranges(%d) = %+v", whole, got)
	}
	size := whole + 1
	gotRanges := sampleRanges(size)
	wantRanges := []byteRange{
		{start: 0, length: sampleSize},
		{start: (size - sampleSize) / 2, length: sampleSize},
		{start: size - sampleSize, length: sampleSize},
	}
	if fmt.Sprint(gotRanges) != fmt.Sprint(wantRanges) {
		t.Fatalf("ranges(%d) = %+v, want %+v", size, gotRanges, wantRanges)
	}

	// Local: identical bytes match; differing tail changes fingerprint.
	dir := t.TempDir()
	data := make([]byte, 4*1024*1024)
	for i := range data {
		data[i] = byte(i % 251)
	}
	truncated := append([]byte(nil), data...)
	clear(truncated[len(truncated)-1024:])
	a, b, c := filepath.Join(dir, "a.mp4"), filepath.Join(dir, "b.mp4"), filepath.Join(dir, "c.mp4")
	for p, body := range map[string][]byte{a: data, b: data, c: truncated} {
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	drv := &fakeDrive{paths: map[string]string{"a": a, "b": b, "c": c}}
	sumA, err := Compute(ctx, drv, &catalog.Video{FileID: "a", Size: int64(len(data))}, Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sumB, err := Compute(ctx, drv, &catalog.Video{FileID: "b", Size: int64(len(data))}, Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sumC, err := Compute(ctx, drv, &catalog.Video{FileID: "c", Size: int64(len(truncated))}, Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sumA, dedupe.SampledFingerprintPrefix) || sumA != sumB || sumA == sumC {
		t.Fatalf("fingerprints a=%q b=%q c=%q", sumA, sumB, sumC)
	}

	// Remote: fetches head/middle/tail ranges of 10 MiB file.
	remoteData := make([]byte, 10*1024*1024)
	for i := range remoteData {
		remoteData[i] = byte(i % 251)
	}
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("Range")
		ranges = append(ranges, raw)
		var start, end int
		if _, err := fmt.Sscanf(raw, "bytes=%d-%d", &start, &end); err != nil {
			t.Fatalf("bad range %q: %v", raw, err)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(remoteData)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(remoteData[start : end+1])
	}))
	defer srv.Close()
	sum, err := Compute(ctx, &fakeDrive{paths: map[string]string{"remote": srv.URL}}, &catalog.Video{ID: "remote", FileID: "remote", Size: int64(len(remoteData))}, Config{}, srv.Client())
	if err != nil || !strings.HasPrefix(sum, dedupe.SampledFingerprintPrefix) {
		t.Fatalf("remote sum=%q err=%v", sum, err)
	}
	want := []string{"bytes=0-524287", "bytes=4980736-5505023", "bytes=9961472-10485759"}
	if fmt.Sprint(ranges) != fmt.Sprint(want) {
		t.Fatalf("ranges = %v, want %v", ranges, want)
	}
}

func TestComputeRejectsSizeAndRangeMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, []byte("grown clip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Compute(context.Background(), &fakeDrive{paths: map[string]string{"f": path}}, &catalog.Video{FileID: "f", Size: 4}, Config{}, nil); !errors.Is(err, errSizeChanged) {
		t.Fatalf("local error = %v, want errSizeChanged", err)
	}

	data := make([]byte, 4*1024*1024)
	for _, tc := range []struct {
		name        string
		cr          func(start, end int) string
		sizeChanged bool
	}{
		{"other total", func(s, e int) string { return fmt.Sprintf("bytes %d-%d/%d", s, e, len(data)+1) }, true},
		{"other range", func(s, e int) string { return fmt.Sprintf("bytes %d-%d/%d", s+1, e+1, len(data)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var start, end int
				_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
				w.Header().Set("Content-Range", tc.cr(start, end))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : end+1])
			}))
			defer srv.Close()
			_, err := Compute(context.Background(), &fakeDrive{paths: map[string]string{"f": srv.URL}}, &catalog.Video{FileID: "f", Size: int64(len(data))}, Config{}, srv.Client())
			if err == nil || errors.Is(err, errSizeChanged) != tc.sizeChanged {
				t.Fatalf("error = %v, want sizeChanged=%v", err, tc.sizeChanged)
			}
		})
	}
}

func TestComputeRemoteHTTPHandling(t *testing.T) {
	ctx := context.Background()
	data := []byte("0123456789")

	t.Run("webdav_redirect_strips_credentials_and_referer", func(t *testing.T) {
		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Referer") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Range") != "bytes=0-9" {
				t.Errorf("cdn headers = %v", r.Header)
			}
			w.Header().Set("Content-Range", "bytes 0-9/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data)
		}))
		defer cdn.Close()
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Basic secret" {
				t.Errorf("origin auth = %q", r.Header.Get("Authorization"))
			}
			http.Redirect(w, r, cdn.URL+"/signed/video.mp4", http.StatusFound)
		}))
		defer origin.Close()
		drv := &fakeDrive{
			paths:   map[string]string{"remote": origin.URL + "/dav/video.mp4"},
			headers: http.Header{"Authorization": {"Basic secret"}, "Cookie": {"dav=secret"}},
		}
		if sum, err := Compute(ctx, drv, &catalog.Video{ID: "remote", FileID: "remote", Size: 10}, Config{}, nil); err != nil || sum == "" {
			t.Fatalf("sum=%q err=%v", sum, err)
		}
	})

	t.Run("429_returns_rate_limit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		_, err := Compute(ctx, &fakeDrive{paths: map[string]string{"remote": srv.URL}}, &catalog.Video{ID: "r", FileID: "remote", Size: 1024}, Config{}, srv.Client())
		var rl *drives.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter != time.Minute {
			t.Fatalf("err = %v, want 1m RateLimitError", err)
		}
	})

	t.Run("p115_refreshes_403_once_then_rate_limits", func(t *testing.T) {
		rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "rejected", http.StatusForbidden)
		}))
		defer rejected.Close()
		ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-9/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data)
		}))
		defer ready.Close()

		drv := &fakeDrive{kind: "p115", streamURLs: []string{rejected.URL, ready.URL}}
		if sum, err := Compute(ctx, drv, &catalog.Video{ID: "ok", FileID: "r", Size: 10}, Config{}, ready.Client()); err != nil || sum == "" || drv.streamCalls != 2 {
			t.Fatalf("refresh once: sum=%q err=%v calls=%d", sum, err, drv.streamCalls)
		}

		drv2 := &fakeDrive{kind: "p115", streamURLs: []string{rejected.URL, rejected.URL}}
		_, err := Compute(ctx, drv2, &catalog.Video{ID: "fail", FileID: "r", Size: 10}, Config{}, rejected.Client())
		var rl *drives.RateLimitError
		if !errors.As(err, &rl) || rl.Provider != "p115" || rl.RetryAfter != 0 || drv2.streamCalls != 2 {
			t.Fatalf("persistent 403: err=%v calls=%d", err, drv2.streamCalls)
		}
	})
}

func TestComputeStallTimeout(t *testing.T) {
	t.Run("stalled_times_out", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-9/10")
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		_, err := Compute(context.Background(), &fakeDrive{paths: map[string]string{"r": srv.URL}}, &catalog.Video{ID: "stalled", FileID: "r", Size: 10}, Config{StallTimeout: 50 * time.Millisecond}, srv.Client())
		if !errors.Is(err, errStalled) || !transientTransportError(err) {
			t.Fatalf("error = %v, want transient errStalled", err)
		}
	})

	t.Run("slow_progressing_succeeds", func(t *testing.T) {
		data := []byte("0123456789")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 0-9/10")
			w.WriteHeader(http.StatusPartialContent)
			for _, b := range data {
				time.Sleep(15 * time.Millisecond)
				_, _ = w.Write([]byte{b})
				w.(http.Flusher).Flush()
			}
		}))
		defer srv.Close()
		if sum, err := Compute(context.Background(), &fakeDrive{paths: map[string]string{"r": srv.URL}}, &catalog.Video{ID: "slow", FileID: "r", Size: 10}, Config{StallTimeout: 80 * time.Millisecond}, srv.Client()); err != nil || sum == "" {
			t.Fatalf("slow read = %q/%v", sum, err)
		}
	})
}

func TestJobLifecycleAndContentVerification(t *testing.T) {
	ctx := context.Background()

	t.Run("skips_already_fingerprinted_video", func(t *testing.T) {
		cat := openTestCatalog(t)
		video := seedPendingVideo(t, cat, "done", 10)
		if _, err := cat.UpdateVideoFingerprintForSource(ctx, video, "s2:abc", "ready", ""); err != nil {
			t.Fatal(err)
		}
		current, _ := cat.GetVideo(ctx, video.ID)
		drv := &fakeDrive{}
		if got := NewJob(cat, drv, Config{}).Run(ctx, current); got != generation.StepSettled || drv.streamCalls != 0 {
			t.Fatalf("outcome=%v calls=%d, want skip", got, drv.streamCalls)
		}
	})

	t.Run("resets_assets_when_verification_finds_new_bytes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "clip.mp4")
		_ = os.WriteFile(path, []byte("original"), 0o644)
		cat := openTestCatalog(t)
		drv := &fakeDrive{paths: map[string]string{"file": path}}
		video := &catalog.Video{
			ID: "clip", DriveID: "fake", FileID: "file", Title: "Clip", Size: 8, SourceModTime: "t1",
			ThumbnailURL: "/p/thumb/clip", PreviewStatus: "ready", PreviewLocal: "clip.mp4",
		}
		var err error
		if video.SampledSHA256, err = Compute(ctx, drv, video, Config{}, nil); err != nil {
			t.Fatal(err)
		}
		if err := cat.UpsertVideo(ctx, video); err != nil {
			t.Fatal(err)
		}
		if err := cat.UpdateVideoMeta(ctx, video.ID, catalog.VideoMetaPatch{ExpectedSource: video, VerifyContent: true, SourceModTime: "t2"}); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(path, []byte("replaced"), 0o644)
		current, _ := cat.GetVideo(ctx, video.ID)
		if got := NewJob(cat, drv, Config{}).Run(ctx, current); got != generation.StepSettled {
			t.Fatalf("outcome = %v, want settled", got)
		}
		got, err := cat.GetVideo(ctx, video.ID)
		if err != nil || got.PreviewStatus != "pending" || got.ThumbnailURL != "" || got.SampledSHA256 == video.SampledSHA256 {
			t.Fatalf("video = %+v err=%v, want reset row with new fingerprint", got, err)
		}
	})
}

func TestJobCooldownAndErrorHandling(t *testing.T) {
	ctx := context.Background()

	t.Run("p115_persistent_403_pauses_and_keeps_pending", func(t *testing.T) {
		rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "rejected", http.StatusForbidden)
		}))
		defer rejected.Close()
		cat := openTestCatalog(t)
		video := seedPendingVideo(t, cat, "p115-403", 10)
		job := NewJob(cat, &fakeDrive{kind: "p115", streamURLs: []string{rejected.URL, rejected.URL}}, Config{
			RateLimitCooldown: time.Millisecond, HTTPClient: rejected.Client(),
		})
		if got := job.Run(ctx, video); got != generation.StepPaused {
			t.Fatalf("outcome = %v, want paused", got)
		}
		got, _ := cat.GetVideo(ctx, video.ID)
		if got.FingerprintStatus != "pending" || got.FingerprintError != "" {
			t.Fatalf("status/err = %q/%q, want pending/empty", got.FingerprintStatus, got.FingerprintError)
		}
	})

	t.Run("provider_503_cools_down_only_matching_kind", func(t *testing.T) {
		unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer unavailable.Close()
		for _, tc := range []struct {
			kind        string
			wantStatus  string
			wantCooling bool
		}{
			{"pikpak", "pending", true},
			{"webdav", "failed", false},
		} {
			cat := openTestCatalog(t)
			video := seedPendingVideo(t, cat, "status-"+tc.kind, 10)
			job := NewJob(cat, &fakeDrive{kind: tc.kind, paths: map[string]string{"remote": unavailable.URL}}, Config{HTTPClient: unavailable.Client()})
			wantOutcome := generation.StepSettled
			if tc.wantCooling {
				wantOutcome = generation.StepPaused
			}
			if got := job.Run(ctx, video); got != wantOutcome {
				t.Fatalf("%s outcome = %v, want %v", tc.kind, got, wantOutcome)
			}
			got, _ := cat.GetVideo(ctx, video.ID)
			_, cooling := job.Cooldown.Until(time.Now())
			if got.FingerprintStatus != tc.wantStatus || cooling != tc.wantCooling {
				t.Fatalf("%s status=%q cooling=%v", tc.kind, got.FingerprintStatus, cooling)
			}
		}
	})
}

func openTestCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func seedPendingVideo(t *testing.T, cat *catalog.Catalog, id string, size int64) *catalog.Video {
	t.Helper()
	v := &catalog.Video{
		ID: id, DriveID: "fake", FileID: "remote", Title: id, Size: size,
		FingerprintStatus: "pending", PublishedAt: time.Now(), CreatedAt: time.Now(),
	}
	if err := cat.UpsertVideo(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	return v
}

type fakeDrive struct {
	drives.Drive
	kind        string
	paths       map[string]string
	streamURLs  []string
	streamCalls int
	headers     http.Header
}

func (d *fakeDrive) Kind() string {
	if d.kind != "" {
		return d.kind
	}
	return "fake"
}
func (d *fakeDrive) ID() string { return "fake" }
func (d *fakeDrive) StreamURL(_ context.Context, fileID string) (*drives.StreamLink, error) {
	d.streamCalls++
	u := d.paths[fileID]
	if len(d.streamURLs) > 0 {
		u = d.streamURLs[min(d.streamCalls-1, len(d.streamURLs)-1)]
	}
	return &drives.StreamLink{URL: u, Headers: d.headers.Clone(), Expires: time.Now().Add(time.Minute)}, nil
}
