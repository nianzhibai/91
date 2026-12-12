package scriptcrawler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func TestConcurrentDownloadPipelineStrictTargetAndOrderedCommits(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	releaseV1 := func() {
		releaseOnce.Do(func() { close(releaseFirst) })
	}
	t.Cleanup(releaseV1)
	firstStarted := make(chan struct{}, 1)

	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		switch r.URL.Path {
		case "/v1.mp4":
			select {
			case firstStarted <- struct{}{}:
			default:
			}
			// Stay open while v2, v3, v4, and v5 complete out-of-order so the
			// coordinator must account for buffered pendingAdded items and hold k6.
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "video-payload-1")
		case "/v2.mp4":
			// Ensure v1 has started before v2 returns so both overlap.
			select {
			case <-firstStarted:
			case <-time.After(2 * time.Second):
			}
			_, _ = io.WriteString(w, "video-payload-2")
		case "/v3.mp4":
			// Identical payload to v2 -> exact duplicate!
			// Release v1 shortly after v3 responds so v2 and v3 both sit buffered
			// out-of-order while v1 is still in flight, forcing the coordinator
			// to wait on bufferedPotential before resolving k4..k6.
			_, _ = io.WriteString(w, "video-payload-2")
			time.AfterFunc(40*time.Millisecond, releaseV1)
		case "/v4.mp4":
			w.WriteHeader(http.StatusInternalServerError)
		case "/v5.mp4":
			_, _ = io.WriteString(w, "video-payload-5")
		case "/v6.mp4":
			_, _ = io.WriteString(w, "video-payload-6")
		default:
			http.NotFound(w, r)
		}
	}))
	defer mediaServer.Close()

	body := fmt.Sprintf(`
base = %q
c = read()
send(c, "page", items=[
    dict(discovery_key="k1", source_id="s1", locator=dict(id="1")),
    dict(discovery_key="k2", source_id="s2", locator=dict(id="2")),
    dict(discovery_key="k3", source_id="s3", locator=dict(id="3")),
    dict(discovery_key="k4", source_id="s4", locator=dict(id="4")),
    dict(discovery_key="k5", source_id="s5", locator=dict(id="5")),
    dict(discovery_key="k6", source_id="s6", locator=dict(id="6")),
], next_cursor=None)
while True:
    c = read()
    if c["type"] == "stop":
        send(c, "stopped")
        break
    cid = c["candidate"]["locator"]["id"]
    send(c, "item", discovery_key=c["candidate"]["discovery_key"], source_id=c["candidate"]["source_id"],
         title="Video " + cid, media=dict(type="url", url=base + "/v" + cid + ".mp4"))
`, mediaServer.URL)

	var importedEvents atomic.Int32
	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.DownloadConcurrency = 2
		cfg.ProgressSaveInterval = 500 * time.Millisecond
		cfg.OnVideoImported = func(string) { importedEvents.Add(1) }
	})

	result, err := c.RunOnce(context.Background(), 3)
	// v4 fails (1 failed item), so RunOnce returns partial error while preserving 3 new videos.
	if err == nil || result.State != "partial" {
		t.Fatalf("result=%+v err=%v, want partial with 1 item failure", result, err)
	}
	if result.NewVideos != 3 || !result.TargetReached || result.StopReason != "target_reached" {
		t.Fatalf("target accounting mismatch: %+v", result)
	}
	if result.Duplicates != 1 || result.Failed != 1 {
		t.Fatalf("duplicates=%d failed=%d, want 1 and 1", result.Duplicates, result.Failed)
	}
	if result.ResolveCalls != 5 {
		t.Fatalf("resolve calls = %d, want 5 (s6 must never be resolved once target=3 is reached)", result.ResolveCalls)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("max concurrent downloads = %d, want >= 2", maxInFlight.Load())
	}
	if importedEvents.Load() != 3 {
		t.Fatalf("OnVideoImported called %d times, want 3", importedEvents.Load())
	}
	// Despite v2 finishing before v1, ImportedVideoIDs must preserve discovery order [s1, s2, s5].
	wantOrder := []string{
		importVideoID(result.DriveID, "s1"),
		importVideoID(result.DriveID, "s2"),
		importVideoID(result.DriveID, "s5"),
	}
	if len(result.ImportedVideoIDs) != len(wantOrder) {
		t.Fatalf("imported IDs = %v, want %v", result.ImportedVideoIDs, wantOrder)
	}
	for i := range wantOrder {
		if result.ImportedVideoIDs[i] != wantOrder[i] {
			t.Fatalf("imported IDs[%d] = %s, want %s (full=%v)", i, result.ImportedVideoIDs[i], wantOrder[i], result.ImportedVideoIDs)
		}
	}
}

func TestHTTPDownloadStallWatchdogAndRangeResume(t *testing.T) {
	t.Run("stall_watchdog_aborts_promptly", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100000")
			_, _ = io.WriteString(w, "initial-chunk")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()

		dir := t.TempDir()
		c := NewCrawler(CrawlerConfig{
			Driver:               New(Config{ID: "stall", RootDir: dir}),
			DownloadTimeout:      10 * time.Second,
			DownloadStallTimeout: 120 * time.Millisecond,
		})
		start := time.Now()
		_, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/stall.mp4"}, filepath.Join(dir, "stall.mp4.part"))
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, errDownloadStalled) {
			t.Fatalf("stall error = %v, want errDownloadStalled", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("stall watchdog took %s, expected prompt abort", elapsed)
		}
	})

	t.Run("range_resume_recovers_truncated_body", func(t *testing.T) {
		full := strings.Repeat("0123456789abcdef", 64)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			w.Header().Set("Accept-Ranges", "bytes")
			if n == 1 {
				// Hijack to abruptly close mid-body (produces unexpected EOF).
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("hijack unsupported")
					return
				}
				conn, rw, err := hj.Hijack()
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n\r\n%s", len(full), full[:256])
				_ = rw.Flush()
				_ = conn.Close()
				return
			}
			if r.Header.Get("Range") != "bytes=256-" {
				t.Errorf("resume Range header = %q, want bytes=256-", r.Header.Get("Range"))
			}
			rest := full[256:]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-%d/%d", len(full)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, rest)
		}))
		defer server.Close()

		dir := t.TempDir()
		partPath := filepath.Join(dir, "resume.mp4.part")
		c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: "resume", RootDir: dir})})
		size, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath)
		if err != nil {
			t.Fatalf("resumed download failed: %v", err)
		}
		if size != int64(len(full)) {
			t.Fatalf("size = %d, want %d", size, len(full))
		}
		got, err := os.ReadFile(partPath)
		if err != nil || string(got) != full {
			t.Fatalf("resumed content mismatch: len=%d err=%v", len(got), err)
		}
		if requests.Load() != 2 {
			t.Fatalf("requests = %d, want 2", requests.Load())
		}
	})

	t.Run("multi_chunk_206_continues_until_complete", func(t *testing.T) {
		full := strings.Repeat("0123456789abcdef", 64) // 1024 bytes
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("ETag", `"v1"`)
			switch n {
			case 1:
				hj := w.(http.Hijacker)
				conn, rw, _ := hj.Hijack()
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nETag: \"v1\"\r\n\r\n%s", len(full), full[:256])
				_ = rw.Flush()
				_ = conn.Close()
			case 2:
				if r.Header.Get("Range") != "bytes=256-" || r.Header.Get("If-Range") != `"v1"` {
					t.Errorf("chunk 2 headers = Range:%q If-Range:%q", r.Header.Get("Range"), r.Header.Get("If-Range"))
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-511/%d", len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, full[256:512])
			case 3:
				if r.Header.Get("Range") != "bytes=512-" {
					t.Errorf("chunk 3 Range = %q, want bytes=512-", r.Header.Get("Range"))
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 512-%d/%d", len(full)-1, len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, full[512:])
			}
		}))
		defer server.Close()

		dir := t.TempDir()
		partPath := filepath.Join(dir, "chunks.mp4.part")
		c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: "chunks", RootDir: dir})})
		size, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath)
		if err != nil || size != int64(len(full)) {
			t.Fatalf("multi-chunk resume size=%d err=%v, want %d", size, err, len(full))
		}
		got, err := os.ReadFile(partPath)
		if err != nil || string(got) != full {
			t.Fatalf("multi-chunk content mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("truncated_206_never_silently_accepted", func(t *testing.T) {
		full := strings.Repeat("0123456789abcdef", 64) // 1024 bytes
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := requests.Add(1)
			w.Header().Set("Accept-Ranges", "bytes")
			switch n {
			case 1:
				hj := w.(http.Hijacker)
				conn, rw, _ := hj.Hijack()
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n\r\n%s", len(full), full[:256])
				_ = rw.Flush()
				_ = conn.Close()
			case 2:
				// Returns only bytes 256-511 of 1024 with clean EOF.
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-511/%d", len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, full[256:512])
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		dir := t.TempDir()
		partPath := filepath.Join(dir, "trunc.mp4.part")
		c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: "trunc", RootDir: dir})})
		if _, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath); err == nil {
			t.Fatal("truncated 206 download succeeded silently, want error")
		}
		if _, err := os.Stat(partPath); !os.IsNotExist(err) {
			t.Fatalf("truncated .part should be deleted, stat err=%v", err)
		}
	})

	t.Run("mismatched_content_range_or_etag_rejected", func(t *testing.T) {
		full := strings.Repeat("0123456789abcdef", 64)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				hj := w.(http.Hijacker)
				conn, rw, _ := hj.Hijack()
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nETag: \"v1\"\r\n\r\n%s", len(full), full[:256])
				_ = rw.Flush()
				_ = conn.Close()
				return
			}
			w.Header().Set("ETag", `"v2-changed"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-%d/%d", len(full)-1, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, full[256:])
		}))
		defer server.Close()

		dir := t.TempDir()
		partPath := filepath.Join(dir, "etag.mp4.part")
		c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: "etag", RootDir: dir})})
		if _, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath); err == nil {
			t.Fatal("resumed download with mutated ETag should fail")
		}
	})
}

func TestHLSRelayConcurrentPrefetchAndSegmentRetry(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var seg2Attempts atomic.Int32

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:1\n")
			for i := 0; i < 6; i++ {
				fmt.Fprintf(&b, "#EXTINF:1,\nseg-%d.ts\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = io.WriteString(w, b.String())
			return
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if r.URL.Path == "/seg-2.ts" && seg2Attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		time.Sleep(40 * time.Millisecond)
		_, _ = io.WriteString(w, "data-"+r.URL.Path)
	}))
	defer origin.Close()

	input, closeRelay, _, err := startHLSRelay(context.Background(), origin.Client(), MediaRef{URL: origin.URL + "/index.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	resp, err := client.Get(input)
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	var segURLs []string
	for _, line := range strings.Split(string(manifestBytes), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") {
			segURLs = append(segURLs, line)
		}
	}
	if len(segURLs) != 6 {
		t.Fatalf("rewritten segments = %d, want 6", len(segURLs))
	}

	// Consume segments sequentially just like FFmpeg's HLS demuxer does.
	for i, segURL := range segURLs {
		r, err := client.Get(segURL)
		if err != nil {
			t.Fatalf("fetch segment %d: %v", i, err)
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		want := fmt.Sprintf("data-/seg-%d.ts", i)
		if r.StatusCode != http.StatusOK || string(body) != want {
			t.Fatalf("segment %d: status=%d body=%q, want 200 %q", i, r.StatusCode, body, want)
		}
	}
	if seg2Attempts.Load() < 2 {
		t.Fatalf("seg-2 attempts = %d, want >= 2 (retry on 503)", seg2Attempts.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("HLS prefetch max concurrent requests = %d, want >= 2", maxInFlight.Load())
	}
}

func TestProbeDurationEnablesNearDupeAndPersistsSignatureWhenScriptOmitsDuration(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	ctx := context.Background()
	dir := t.TempDir()
	cat, err := catalog.Open(filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	clipA := filepath.Join(dir, "clipA.mp4")
	clipALetterbox := filepath.Join(dir, "clipA-reencode.mp4")
	clipB := filepath.Join(dir, "clipB.mp4")
	renderClip(t, ffmpeg, clipA, 12, -0.743643887037151, "")
	renderClip(t, ffmpeg, clipALetterbox, 12, -0.743643887037151, letterbox)
	renderClip(t, ffmpeg, clipB, 12, -1.25, "")

	// Seed an existing signed library video matching clipA.
	seedSignedCandidate(t, cat, "library-a", 12, sampleClip(t, ffmpeg, clipA, 12))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/reencode.mp4":
			http.ServeFile(w, r, clipALetterbox)
		case "/unique.mp4":
			http.ServeFile(w, r, clipB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	drv := New(Config{ID: "probe-crawler", RootDir: filepath.Join(dir, "drive")})
	if err := drv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	imp := &Importer{cfg: ImporterConfig{
		Driver: drv, Catalog: cat, CrawlerName: "ProbeCrawler",
		FFmpegPath: ffmpeg, FFprobePath: ffprobe, FFmpegThreads: 1,
		HTTPClient: server.Client(),
	}}

	// 1. Re-encoded duplicate with DurationSeconds == 0 must STILL be caught via ffprobe duration.
	outcome, err := imp.Import(ctx, ctx, Item{
		DiscoveryKey: "dup-key", SourceID: "dup-src", Title: "Reencoded no duration",
		Media: MediaRef{Type: "url", URL: server.URL + "/reencode.mp4"},
	})
	if err != nil || outcome != ImportDuplicate {
		t.Fatalf("reencoded without duration outcome=%s err=%v, want duplicate", outcome, err)
	}

	// 2. Unique video with DurationSeconds == 0 gets probed duration AND persists complete signature.
	outcome, err = imp.Import(ctx, ctx, Item{
		DiscoveryKey: "uniq-key", SourceID: "uniq-src", Title: "Unique no duration",
		Media: MediaRef{Type: "url", URL: server.URL + "/unique.mp4"},
	})
	if err != nil || outcome != ImportAdded {
		t.Fatalf("unique without duration outcome=%s err=%v, want added", outcome, err)
	}
	stored, err := cat.GetVideo(ctx, importVideoID("probe-crawler", "uniq-src"))
	if err != nil {
		t.Fatal(err)
	}
	if stored.DurationSeconds < 11 || stored.DurationSeconds > 13 {
		t.Fatalf("probed DurationSeconds = %d, want ~12", stored.DurationSeconds)
	}
	if stored.MediaStatus != "ready" {
		t.Fatalf("stored MediaStatus = %q, want ready (signature persisted at ingress)", stored.MediaStatus)
	}
	sigs, err := cat.LoadVideoSignatures(ctx, []string{stored.ID})
	if err != nil || sigs[stored.ID] == nil || sigs[stored.ID].InformativeFrames() < mediasig.MinComparableFrames {
		t.Fatalf("persisted signature invalid: %v %v", sigs, err)
	}
	// Ensure no stale .part file remains in videos dir.
	entries, err := os.ReadDir(drv.VideosDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("leftover staged part file after commit: %s", e.Name())
		}
	}
}

func TestReadMetadataCacheInvalidatesOnModification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cached.py")
	v1 := "CRAWLER_NAME = \"First Name\"\nCRAWLER_PROTOCOL = \"crawler.v3\"\n"
	if err := os.WriteFile(path, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	m1, err := ReadMetadata(path)
	if err != nil || m1.Name != "First Name" {
		t.Fatalf("first read = %+v err=%v", m1, err)
	}
	m2, err := ReadMetadata(path)
	if err != nil || m2.Name != "First Name" {
		t.Fatalf("cached read = %+v err=%v", m2, err)
	}
	v2 := "CRAWLER_NAME = \"Updated Crawler Name\"\nCRAWLER_PROTOCOL = \"crawler.v3\"\n"
	if err := os.WriteFile(path, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)
	m3, err := ReadMetadata(path)
	if err != nil || m3.Name != "Updated Crawler Name" {
		t.Fatalf("invalidated read = %+v err=%v", m3, err)
	}
}

func TestSaveTerminalExitsPromptlyWhenTaskRowDeleted(t *testing.T) {
	ctx := context.Background()
	c := newRuntimeTestCrawler(t, "", ProtocolV3, nil)
	task, err := c.Prepare(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	// Delete the crawler and its tasks row to simulate permanent sql.ErrNoRows.
	if err := c.cfg.Catalog.DeleteDrive(ctx, task.Result.DriveID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		task.saveTerminal(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("saveTerminal hung indefinitely when task row was deleted")
	}
}

func TestFailedPublishCompensatesAdmissionSoNextCrawlRetries(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cat, err := catalog.Open(filepath.Join(tmp, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	drv := New(Config{ID: "publish-fail", RootDir: filepath.Join(tmp, "crawler")})
	if err := drv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	mediaURL := serveScriptCrawlerMedia(t, "valid-video-payload")
	imp := &Importer{cfg: ImporterConfig{
		Driver: drv, Catalog: cat, CrawlerName: "PublishFail",
		FFprobePath: writeScriptCrawlerFFprobeStub(t, tmp, true),
		HTTPClient:  http.DefaultClient,
	}}

	sourceID := "retry-after-publish-fail"
	finalPath, err := drv.VideoPath(mediaFileStem(sourceID) + ".mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Put a non-empty directory at finalPath so publishStagedFile fails.
	if err := os.MkdirAll(filepath.Join(finalPath, "blocker"), 0o755); err != nil {
		t.Fatal(err)
	}

	item := Item{
		DiscoveryKey: "dk-1", SourceID: sourceID, Title: "Retryable",
		Media: MediaRef{Type: "url", URL: mediaURL},
	}
	if _, err := imp.Import(ctx, ctx, item); err == nil {
		t.Fatal("expected publish failure when destination is a directory")
	}
	// Admission must have been rolled back so the source is NOT stuck as imported.
	known, err := cat.KnownCrawlerCandidates(ctx, drv.ID(), []catalog.CrawlerIdentity{{DiscoveryKey: "dk-1", SourceID: sourceID}})
	if err != nil || known["dk-1"] {
		t.Fatalf("failed publish left source permanently known=%v err=%v", known, err)
	}
	if _, err := cat.GetVideo(ctx, importVideoID(drv.ID(), sourceID)); err == nil {
		t.Fatal("failed publish left orphan video row in catalog")
	}

	// Remove the blocker directory; retrying the exact same item must now succeed.
	if err := os.RemoveAll(finalPath); err != nil {
		t.Fatal(err)
	}
	outcome, err := imp.Import(ctx, ctx, item)
	if err != nil || outcome != ImportAdded {
		t.Fatalf("retry import outcome=%s err=%v, want added", outcome, err)
	}
	if _, err := os.Stat(finalPath); err != nil {
		t.Fatalf("published video missing after retry: %v", err)
	}
}

func TestProbeDownloadedVideoPrefersVideoStreamDurationOverLongerAudio(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "audio-longer.mp4")
	// 3s video stream + 8s silent audio stream -> container duration is ~8s,
	// while preferred video stream duration is ~3s.
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=3",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono",
		"-t", "8",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		mediaPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthesize mp4 failed: %v (%s)", err, string(out))
	}

	imp := &Importer{cfg: ImporterConfig{FFprobePath: ffprobe}}
	dur, err := imp.probeDownloadedVideo(context.Background(), mediaPath)
	if err != nil {
		t.Fatalf("probeDownloadedVideo: %v", err)
	}
	if dur < 2.5 || dur > 3.5 {
		t.Fatalf("probed duration = %.2fs, want ~3.0s (video stream duration, not 8s container/audio)", dur)
	}
}

func TestHLSRetryDoesNotHangOnStalled503Body(t *testing.T) {
	var attempts atomic.Int32
	unblockStalled := make(chan struct{})
	defer close(unblockStalled)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg-0.ts\n#EXT-X-ENDLIST\n")
			return
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.(http.Flusher).Flush()
			select {
			case <-unblockStalled:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = io.WriteString(w, "segment-ok")
	}))
	defer origin.Close()

	playlistURL, closeRelay, _, err := startHLSRelayWithOptions(context.Background(), origin.Client(), MediaRef{Type: "url", URL: origin.URL + "/index.m3u8"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, playlistURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	segURL := ""
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "http://") {
			segURL = strings.TrimSpace(line)
			break
		}
	}
	start := time.Now()
	segReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, segURL, nil)
	segResp, err := http.DefaultClient.Do(segReq)
	if err != nil {
		t.Fatalf("segment request failed: %v", err)
	}
	segData, _ := io.ReadAll(segResp.Body)
	segResp.Body.Close()
	if string(segData) != "segment-ok" {
		t.Fatalf("segment data = %q, want segment-ok", string(segData))
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("retry blocked on stalled 503 body for %v", time.Since(start))
	}
}

func TestConcurrentDownloadPipelinePreservesDiscoveryOrderCanonicalWinner(t *testing.T) {
	firstStarted := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	releaseV1 := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(releaseV1)

	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.mp4":
			select {
			case firstStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "identical-video-payload")
		case "/b.mp4":
			select {
			case <-firstStarted:
			case <-time.After(2 * time.Second):
			}
			_, _ = io.WriteString(w, "identical-video-payload")
			// Give worker B time to finish PrepareImport before A finishes downloading.
			time.AfterFunc(60*time.Millisecond, releaseV1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mediaServer.Close()

	body := fmt.Sprintf(`
base = %q
c = read()
send(c, "page", items=[
    dict(discovery_key="kA", source_id="sA", locator=dict(id="a")),
    dict(discovery_key="kB", source_id="sB", locator=dict(id="b")),
], next_cursor=None)
while True:
    c = read()
    if c["type"] == "stop":
        send(c, "stopped")
        break
    cid = c["candidate"]["locator"]["id"]
    title = "First Canonical" if cid == "a" else "Second Duplicate"
    send(c, "item", discovery_key=c["candidate"]["discovery_key"], source_id=c["candidate"]["source_id"],
         title=title, media=dict(type="url", url=base + "/" + cid + ".mp4"))
`, mediaServer.URL)

	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.DownloadConcurrency = 2
	})
	res, err := c.RunOnce(context.Background(), 2)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if res.NewVideos != 1 || res.Duplicates != 1 {
		t.Fatalf("result new=%d dup=%d, want 1 and 1", res.NewVideos, res.Duplicates)
	}
	canonicalID := importVideoID(res.DriveID, "sA")
	dupID := importVideoID(res.DriveID, "sB")
	if v, err := c.cfg.Catalog.GetVideo(context.Background(), canonicalID); err != nil || v.Title != "First Canonical" {
		t.Fatalf("expected discovery-first A to be canonical, got v=%+v err=%v", v, err)
	}
	if _, err := c.cfg.Catalog.GetVideo(context.Background(), dupID); err == nil {
		t.Fatal("discovery-second B should have been recorded as duplicate, not canonical")
	}
}

func TestStageTransitionPersistsImmediatelyDuringLongDownload(t *testing.T) {
	enteredDownload := make(chan struct{}, 1)
	releaseDownload := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseDownload:
		default:
			close(releaseDownload)
		}
	})

	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case enteredDownload <- struct{}{}:
		default:
		}
		select {
		case <-releaseDownload:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "slow-video-bytes")
	}))
	defer mediaServer.Close()

	body := fmt.Sprintf(`
base = %q
c = read()
send(c, "page", items=[dict(discovery_key="k1", source_id="s1", locator=dict(id="1"))], next_cursor=None)
while True:
    c = read()
    if c["type"] == "stop":
        send(c, "stopped")
        break
    send(c, "item", discovery_key="k1", source_id="s1", title="Slow Video",
         media=dict(type="url", url=base + "/slow.mp4"))
`, mediaServer.URL)

	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.DownloadConcurrency = 2
		cfg.ProgressSaveInterval = 10 * time.Second
	})

	done := make(chan error, 1)
	go func() {
		_, err := c.RunOnce(context.Background(), 1)
		done <- err
	}()

	select {
	case <-enteredDownload:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for download to start")
	}

	tasks, err := c.cfg.Catalog.LatestCrawlerTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[c.cfg.Driver.ID()]
	if task.Stage != "import" {
		t.Fatalf("persisted stage during long download = %q, want import", task.Stage)
	}
	close(releaseDownload)
	if err := <-done; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

// Keep unused dedupe/sync imports clean when verifying race freedom.
var _ = dedupe.ReasonSignature
var _ sync.Mutex
