package ytdlp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

func TestExtractAndNormalizeExternalURLs(t *testing.T) {
	urls := ExternalURLs("【超清合集】快来看看 https://b23.tv/BV1xx411c7mD】 复制打开", nil)
	if len(urls) != 1 || urls[0] != "https://b23.tv/BV1xx411c7mD" {
		t.Fatalf("unexpected share URL extraction: %q", urls)
	}
	if len(ExternalURLs("https://t.me/channel/123", nil)) != 0 {
		t.Fatal("Telegram message link should not be treated as external URL")
	}
	urls = ExternalURLs("https://example.com/a https://fxtwitter.com/user/status/123456", []string{"https://fxtwitter.com/user/status/123456"})
	if len(urls) != 2 || urls[0] != "https://fxtwitter.com/user/status/123456" || urls[1] != "https://example.com/a" {
		t.Fatalf("entity priority or deduplication failed: %q", urls)
	}

	norm, label, err := NormalizeURL("https://fxtwitter.com/alice/status/999?s=20#frag")
	if err != nil {
		t.Fatal(err)
	}
	if norm.Host != "x.com" || norm.Fragment != "" || label != "X" {
		t.Fatalf("unexpected normalized X URL: %s label=%q", norm.String(), label)
	}

	ytWatch, label, err := NormalizeURL("https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PL12345")
	if err != nil || label != "YouTube" || !ShouldUseNoPlaylist(ytWatch) {
		t.Fatalf("watch URL with list= must enforce --no-playlist: url=%v label=%q err=%v", ytWatch, label, err)
	}
	ytPlaylist, _, err := NormalizeURL("https://www.youtube.com/playlist?list=PL12345")
	if err != nil || ShouldUseNoPlaylist(ytPlaylist) {
		t.Fatalf("explicit playlist URL should not force --no-playlist: %v", err)
	}

	ph, label, err := NormalizeURL("https://cn.pornhub.com/view_video.php?viewkey=ph123")
	if err != nil || label != "Pornhub" || BaseDomain(ph.Hostname()) != "pornhub.com" {
		t.Fatalf("Pornhub normalization failed: %v label=%q err=%v", ph, label, err)
	}
}

func TestValidateTargetURLBlocksSSRF(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{
		"http://127.0.0.1/video.mp4",
		"http://localhost:9191/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.10/video.mp4",
		"http://[::1]/video.mp4",
		"http://user:pass@example.com/v",
		"file:///etc/passwd",
		"ftp://example.com/v.mp4",
		"http://metadata.google.internal/",
	} {
		if _, _, err := ValidateTargetURL(ctx, raw, true); err == nil {
			t.Fatalf("SSRF URL was accepted in proxy mode: %s", raw)
		}
	}
}

func TestCookieStorageValidationAndResolution(t *testing.T) {
	root := t.TempDir()
	valid := "# Netscape HTTP Cookie File\n.pornhub.com\tTRUE\t/\tTRUE\t0\tsession\tsecret_value\n"

	if _, err := SaveCookie(root, "../evil", []byte(valid)); err == nil {
		t.Fatal("accepted path traversal domain")
	}
	if _, err := SaveCookie(root, "pornhub.com", []byte("not a cookie file")); err == nil {
		t.Fatal("accepted invalid cookie content")
	}
	entry, err := SaveCookie(root, "twitter.com", []byte(valid))
	if err != nil || entry.Domain != "x.com" {
		t.Fatalf("twitter.com alias failed: entry=%+v err=%v", entry, err)
	}
	if _, err := SaveCookie(root, "pornhub.com", []byte(valid)); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveCookie(root, "default", []byte(valid)); err != nil {
		t.Fatal(err)
	}

	list, err := ListCookies(root)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListCookies=%+v err=%v", list, err)
	}
	if got := ResolveCookieFile(root, "https://cn.pornhub.com/view_video.php?viewkey=1"); filepath.Base(got) != "pornhub.com.txt" {
		t.Fatalf("subdomain resolution got %q", got)
	}
	if got := ResolveCookieFile(root, "https://x.com/user/status/1"); filepath.Base(got) != "x.com.txt" {
		t.Fatalf("x.com resolution got %q", got)
	}
	if got := ResolveCookieFile(root, "https://unknown.example/video"); filepath.Base(got) != "default.txt" {
		t.Fatalf("fallback resolution got %q", got)
	}
	if err := DeleteCookie(root, "pornhub.com"); err != nil {
		t.Fatal(err)
	}
	if got := ResolveCookieFile(root, "https://cn.pornhub.com/view_video.php?viewkey=1"); filepath.Base(got) != "default.txt" {
		t.Fatalf("deleted cookie still resolved: %q", got)
	}
}

func TestProgressAndErrorClassification(t *testing.T) {
	p, ok := parseProgressLine("91PROG\tdownloading\t5242880\tNA\tNA\t1048576\t5\t10")
	if !ok || p.Status != "downloading" || p.DownloadedBytes != 5242880 || p.TotalBytes != 10485760 || p.SpeedBytesPerS != 1048576 {
		t.Fatalf("HLS fragment progress estimate failed: %+v", p)
	}
	path, ok := parseFileLine("91FILE\t/tmp/media.mp4")
	if !ok || path != "/tmp/media.mp4" {
		t.Fatalf("file line parse failed: %q %v", path, ok)
	}

	err := classifyCommandError(errors.New("exit status 1"), "ERROR: [youtube] Sign in to confirm you're not a bot proxy=http://u:SECRET@p", false, false, false)
	var se *mediaimport.SourceError
	if !errors.As(err, &se) || !strings.Contains(se.Message, "Cookie") || strings.Contains(se.Message, "SECRET") || se.RetryAfter > 0 {
		t.Fatalf("unexpected bot-check error: %+v", se)
	}
	err = classifyCommandError(errors.New("exit status 1"), "ERROR: HTTP Error 429: Too Many Requests", false, false, false)
	if !errors.As(err, &se) || se.RetryAfter <= 0 {
		t.Fatalf("429 should be retryable: %+v", se)
	}
}

func TestAccessDenialsAreNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, status string
	}{
		{"webpage", "ERROR: [generic] Unable to download webpage: HTTP Error 412: Precondition Failed (caused by <HTTPError 412: Precondition Failed>)", "412"},
		{"forbidden", "ERROR: Unable to download webpage: HTTP Error 403: Forbidden (use --cookies)", "403"},
		{"unauthorized", "ERROR: [generic] 401: Unable to download webpage: HTTP Error 401: Unauthorized (caused by <HTTPError 401: Unauthorized>)", "401"},
		{"detail API", "WARNING: [Douyin] Failed to download web detail JSON: HTTP Error 403: Forbidden\nWARNING: [Douyin] Retrying fallback\nERROR: [Douyin] Fresh cookies (not necessarily logged in) are needed", "403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyCommandError(errors.New("exit status 1"), tc.stderr+" url=https://example.com/?token=SECRET", false, false, false)
			var se *mediaimport.SourceError
			if !errors.As(err, &se) || se.RetryAfter != 0 || se.WaitForAvailability ||
				!strings.Contains(se.Message, tc.status) || strings.Contains(se.Message, "SECRET") {
				t.Fatalf("want a redacted, terminal HTTP %s error, got %+v", tc.status, se)
			}
		})
	}
}

func TestAccessWarningDoesNotOverrideFinalError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stderr    string
		wantRetry bool
	}{
		{
			name:      "warning before 503",
			stderr:    "WARNING: Unable to download thumbnail: HTTP Error 403: Forbidden\nERROR: Unable to download webpage: HTTP Error 503: Service Unavailable",
			wantRetry: true,
		},
		{
			name:      "bare http in title before 503",
			stderr:    "ERROR: [youtube] Fix HTTP 403 guide: Unable to download webpage: HTTP Error 503: Service Unavailable",
			wantRetry: true,
		},
		{
			name:      "warning before non-ERROR failure",
			stderr:    "WARNING: Unable to download thumbnail: HTTP Error 403: Forbidden\nyt-dlp: error: no such option: --bad",
			wantRetry: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyCommandError(errors.New("exit status 1"), tc.stderr, false, false, false)
			var se *mediaimport.SourceError
			if !errors.As(err, &se) {
				t.Fatalf("expected *mediaimport.SourceError, got %T (%v)", err, err)
			}
			if (se.RetryAfter > 0) != tc.wantRetry || strings.Contains(se.Message, "403") {
				t.Fatalf("unexpected classification (wantRetry=%v): %+v", tc.wantRetry, se)
			}
		})
	}
}

type fakeRunner struct {
	probe    func(ctx context.Context, cfg config.YTDLP, targetURL string) (*ProbeResult, error)
	download func(ctx context.Context, cfg config.YTDLP, req DownloadRequest, onProgress func(Progress)) (*DownloadResult, error)
}

func (f *fakeRunner) Probe(ctx context.Context, cfg config.YTDLP, _, targetURL string) (*ProbeResult, error) {
	return f.probe(ctx, cfg, targetURL)
}

func (f *fakeRunner) Download(ctx context.Context, cfg config.YTDLP, _ string, req DownloadRequest, onProgress func(Progress)) (*DownloadResult, error) {
	return f.download(ctx, cfg, req, onProgress)
}

func makeTestMP4(t *testing.T, colorName string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	p := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c="+colorName+":s=32x32:d=0.3", "-c:v", "mpeg4", "-y", p)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func makeTestJPEG(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "thumb.jpg")
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestYTDLPPipelineImportsDeduplicatesAndExpandsMultiVideo(t *testing.T) {
	ctx := context.Background()
	videoA := makeTestMP4(t, "blue")
	videoB := makeTestMP4(t, "red")

	root := t.TempDir()
	tgDir := filepath.Join(root, "telegram")
	uploadDir := filepath.Join(root, "uploads")
	thumbDir := filepath.Join(root, "thumbs")
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\ntelegram:\n  storage_directory: "+tgDir+"\nytdlp:\n  enabled: true\n  proxy: http://proxy.example:7890\n  concurrency: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(filepath.Join(root, "91.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	// Seed one existing tag in the pool to verify source-tag matching without polluting the pool.
	if _, err := cat.EnsureTag(ctx, "4K", "user"); err != nil {
		t.Fatal(err)
	}

	var downloads atomic.Int32
	runner := &fakeRunner{
		probe: func(ctx context.Context, cfg config.YTDLP, targetURL string) (*ProbeResult, error) {
			switch {
			case strings.Contains(targetURL, "youtu.be/abc"), strings.Contains(targetURL, "youtube.com/watch?v=abc"):
				return &ProbeResult{
					Entries: []ProbeEntry{{
						URL:         "https://www.youtube.com/watch?v=abc",
						Extractor:   "Youtube",
						ID:          "abc",
						Title:       "YouTube Demo Video",
						Author:      "DemoChannel",
						Duration:    120,
						Tags:        []string{"4K", "UntrackedTag"},
						SourceLabel: "YouTube",
					}},
				}, nil
			case strings.Contains(targetURL, "888/video/2"):
				return &ProbeResult{
					Entries: []ProbeEntry{{URL: targetURL, Extractor: "Twitter", ID: "888_2", Title: "Alice Multi Video Tweet", Author: "alice", Duration: 12, SourceLabel: "X"}},
				}, nil
			case strings.Contains(targetURL, "x.com/alice/status/888"):
				return &ProbeResult{
					IsPlaylist: true,
					GroupTitle: "Alice Multi Video Tweet",
					Entries: []ProbeEntry{
						{URL: "https://x.com/alice/status/888/video/1", Extractor: "Twitter", ID: "888_1", Title: "Alice Multi Video Tweet", Author: "alice", Duration: 10, SourceLabel: "X"},
						{URL: "https://x.com/alice/status/888/video/2", Extractor: "Twitter", ID: "888_2", Title: "Alice Multi Video Tweet", Author: "alice", Duration: 12, SourceLabel: "X"},
					},
				}, nil
			default:
				return &ProbeResult{
					Entries: []ProbeEntry{{
						URL:         targetURL,
						Extractor:   "PornHub",
						ID:          "ph999",
						Title:       "Byte Duplicate Video",
						Author:      "Creator",
						Duration:    120,
						SourceLabel: "Pornhub",
					}},
				}, nil
			}
		},
		download: func(ctx context.Context, cfg config.YTDLP, req DownloadRequest, onProgress func(Progress)) (*DownloadResult, error) {
			downloads.Add(1)
			tmpDir := t.TempDir()
			payload := videoA
			if strings.Contains(req.URL, "video/2") {
				payload = videoB
			}
			mediaPath := filepath.Join(tmpDir, "media.mp4")
			if err := os.WriteFile(mediaPath, payload, 0o600); err != nil {
				return nil, err
			}
			thumbPath := makeTestJPEG(t, tmpDir)
			if onProgress != nil {
				onProgress(Progress{Status: "downloading", DownloadedBytes: int64(len(payload)), TotalBytes: int64(len(payload)), SpeedBytesPerS: 1024})
				onProgress(Progress{Status: "finished", DownloadedBytes: int64(len(payload)), TotalBytes: int64(len(payload))})
			}
			return &DownloadResult{FilePath: mediaPath, ThumbnailPath: thumbPath, Size: int64(len(payload)), TempDir: tmpDir}, nil
		},
	}

	svc := NewService(ServiceConfig{Catalog: cat, ConfigManager: cfgManager, DiskReserve: 1, Runner: runner})
	saved := make(chan *catalog.Video, 8)
	mgr, err := mediaimport.New(mediaimport.Config{
		Catalog:         cat,
		YTDLPSource:     svc,
		UploadDir:       uploadDir,
		CommonThumbDir:  thumbDir,
		DiskReserve:     1,
		OnVideoUploaded: func(v *catalog.Video) { saved <- v },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetWake(mgr.Wake)
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()

	// 1. Single YouTube link -> saved into telegram-local with TG + matched pool tag + provided thumbnail + author.
	err = cat.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 1, ChatID: 42, MessageID: 1, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://youtu.be/abc", StorageTarget: telegramstorage.DriveID},
		"ytdlp-1", "YouTube", 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Wake()
	var v1 *catalog.Video
	select {
	case v1 = <-saved:
	case <-time.After(5 * time.Second):
		t.Fatal("YouTube video was not imported")
	}
	if v1.DriveID != telegramstorage.DriveID || v1.Author != "DemoChannel" || v1.DurationSeconds != 120 || v1.ThumbnailSource != catalog.ThumbnailProvided || v1.SampledSHA256 == "" {
		t.Fatalf("unexpected imported video metadata: %+v", v1)
	}
	if _, err := os.Stat(mediaasset.ThumbnailPathInDir(thumbDir, v1.ID)); err != nil {
		t.Fatalf("expected normalized provided thumbnail on disk: %v", err)
	}
	hasTG, has4K, hasUntracked := false, false, false
	for _, tag := range v1.Tags {
		switch tag {
		case "TG":
			hasTG = true
		case "4K":
			has4K = true
		case "UntrackedTag":
			hasUntracked = true
		}
	}
	if !hasTG || !has4K || hasUntracked {
		t.Fatalf("unexpected tags: %v", v1.Tags)
	}
	localTG, err := cat.ListLocalTelegramVideos(ctx, "", 10)
	if err != nil || len(localTG) != 1 || localTG[0].ID != v1.ID {
		t.Fatalf("yt-dlp video not eligible for nightly telegramupload: %+v err=%v", localTG, err)
	}

	// 2. Resubmitting the same YouTube video via long URL deduplicates BEFORE download.
	beforeDownloads := downloads.Load()
	err = cat.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 2, ChatID: 42, MessageID: 2, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://www.youtube.com/watch?v=abc", StorageTarget: telegramstorage.DriveID},
		"ytdlp-2", "YouTube", 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Wake()
	waitForJobState(t, cat, "ytdlp-2", catalog.RemoteUploadCompleted)
	if downloads.Load() != beforeDownloads {
		t.Fatal("canonical external duplicate triggered a second download")
	}
	job2, _ := cat.GetRemoteUploadJob(ctx, "ytdlp-2")
	if job2.Stage != "duplicate" || job2.CompletedVideoID != v1.ID {
		t.Fatalf("duplicate job mismatch: %+v", job2)
	}

	// 3. Different external ID with identical bytes is caught by sampled_sha256 before saving.
	err = cat.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 3, ChatID: 42, MessageID: 3, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://www.pornhub.com/view_video.php?viewkey=ph999", StorageTarget: telegramstorage.DriveID},
		"ytdlp-3", "Pornhub", 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Wake()
	waitForJobState(t, cat, "ytdlp-3", catalog.RemoteUploadCompleted)
	job3, _ := cat.GetRemoteUploadJob(ctx, "ytdlp-3")
	if job3.Stage != "duplicate" || job3.CompletedVideoID != v1.ID {
		t.Fatalf("byte-duplicate job was not collapsed to existing video: %+v", job3)
	}

	// 4. Multi-video X tweet expands into 2 sibling jobs sharing a group directory & receipt.
	// Video 1 has identical bytes to videoA (duplicate), video 2 is distinct (videoB -> newly saved!).
	err = cat.AcceptTelegramExternalLink(ctx,
		catalog.TelegramReceipt{BotID: 123, UpdateID: 4, ChatID: 42, MessageID: 4, SenderID: 42},
		&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: "https://x.com/alice/status/888", StorageTarget: telegramstorage.DriveID},
		"ytdlp-4", "X", 100,
	)
	if err != nil {
		t.Fatal(err)
	}
	mgr.Wake()
	var v2 *catalog.Video
	select {
	case v2 = <-saved:
	case <-time.After(5 * time.Second):
		t.Fatal("second video from expanded X tweet was not imported")
	}
	if !strings.HasPrefix(v2.ParentID, "Alice Multi Video Tweet-") {
		t.Fatalf("expanded video did not get shared group directory: %+v", v2)
	}
	waitForJobState(t, cat, "ytdlp-4", catalog.RemoteUploadCompleted)
	job4, _ := cat.GetRemoteUploadJob(ctx, "ytdlp-4")
	if job4.Stage != "duplicate" || job4.CompletedVideoID != v1.ID {
		t.Fatalf("expected entry 1 of X tweet to be deduplicated against v1: %+v", job4)
	}
	receipts, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil {
		t.Fatal(err)
	}
	foundExpanded := false
	for _, r := range receipts {
		if r.UpdateID == 4 {
			foundExpanded = true
			if len(r.JobIDs) != 2 {
				t.Fatalf("expanded receipt did not link 2 jobs: %+v", r)
			}
		}
	}
	if !foundExpanded {
		t.Fatal("expanded Telegram receipt not found")
	}

	// Stats exclude duplicate-skipped jobs (only 2 real imports: v1 + v2).
	stats, err := cat.CountTelegramImports(ctx, time.Now())
	if err != nil || stats.TotalCompleted != 2 {
		t.Fatalf("unexpected telegram import stats: %+v err=%v", stats, err)
	}
}

func waitForJobState(t *testing.T, cat *catalog.Catalog, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := cat.GetRemoteUploadJob(context.Background(), id)
		if err == nil && j.State == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	j, err := cat.GetRemoteUploadJob(context.Background(), id)
	t.Fatalf("job %s did not reach %s: state=%v err=%v", id, want, j, err)
}

func TestDownloadSpaceSyncsOnDiskBytesAndReservesDestination(t *testing.T) {
	dir := t.TempDir()
	const reserve = 1000
	avail := int64(2500)
	availFn := func(string) (int64, error) { return avail, nil }

	newSpace := func(estimate int64, withDest bool) *downloadSpace {
		work, err := mediaimport.ClaimDisk(dir)
		if err != nil {
			t.Fatal(err)
		}
		space := &downloadSpace{
			reserve:   reserve,
			estimate:  estimate,
			workDir:   dir,
			work:      work,
			destDir:   dir,
			available: availFn,
		}
		if withDest {
			dest, err := mediaimport.ClaimDisk(dir)
			if err != nil {
				work.Release()
				t.Fatal(err)
			}
			space.dest = dest
		}
		if !space.admit(space.work, dir, estimate) {
			space.release()
			t.Fatalf("work admit failed for estimate=%d", estimate)
		}
		if space.dest != nil && !space.admit(space.dest, dir, estimate) {
			space.release()
			t.Fatalf("dest admit failed for estimate=%d", estimate)
		}
		return space
	}

	// Two concurrent 600-byte yt-dlp downloads fit comfortably in 1500 usable bytes.
	first := newSpace(600, false)
	defer first.release()
	second := newSpace(600, false)
	defer second.release()
	httpClaim, err := mediaimport.ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer httpClaim.Release()

	// Both write incrementally to 460 bytes each (920 total -> avail=1580,
	// 140 pending each). Without syncing on-disk bytes, each would double-count
	// the other's 600 and falsely trigger low() (1580 - 600 = 980 < 1000).
	for _, written := range []int64{230, 460} {
		avail = 2500 - written - (written - 230)
		if first.syncAndCheckLow(written) {
			t.Fatalf("first download falsely reported disk low at %d bytes", written)
		}
		avail = 2500 - written - written
		if second.syncAndCheckLow(written) {
			t.Fatalf("second download falsely reported disk low at %d bytes", written)
		}
	}
	if first.syncAndCheckLow(460) {
		t.Fatal("first download falsely reported disk low after both wrote 460 bytes")
	}
	if !httpClaim.Fits(avail, 100, reserve) {
		t.Fatal("concurrent HTTP chunk check must not double-count yt-dlp on-disk bytes")
	}

	// Real disk pressure still trips low().
	avail = 1100 // 1100 - second's 140 pending = 960 < 1000 reserve
	if !first.low() {
		t.Fatal("expected disk low when available minus other pending drops below reserve")
	}
	first.release()
	second.release()

	// Cross-filesystem move: unknown probe estimate (0) must still atomically
	// reserve actual size on destDir so two finishing jobs cannot both pass.
	avail = 1800 // 800 usable above reserve
	d1 := newSpace(0, true)
	defer d1.release()
	d2 := newSpace(0, true)
	defer d2.release()

	d1.finishDownload()
	d2.finishDownload()
	if !d1.admitDestination(600) {
		t.Fatal("first cross-fs destination admit should succeed")
	}
	if d2.admitDestination(600) {
		t.Fatal("second cross-fs destination admit must fail while first holds 600 pending")
	}

	// diskClaimWriter drains dest pending as bytes are copied.
	var sink bytes.Buffer
	if _, err := (diskClaimWriter{dst: &sink, claim: d1.dest}).Write(make([]byte, 400)); err != nil {
		t.Fatal(err)
	}
	avail = 1800 - 400 // 400 on disk, 200 pending left for d1
	if !d2.admitDestination(200) {
		t.Fatal("second destination admit should fit remaining space after partial write")
	}
}

func TestDirSizeBytesSumsRegularFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.part"), make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "nested")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.m4a"), make([]byte, 256), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dirSizeBytes(dir); got != 384 {
		t.Fatalf("dirSizeBytes = %d, want 384", got)
	}
	if got := dirSizeBytes(filepath.Join(dir, "does-not-exist")); got != 0 {
		t.Fatalf("missing dir size = %d, want 0", got)
	}
}

func TestStoreDownloadedFileRecoversWhenSiblingRemovesEmptyGroupDir(t *testing.T) {
	ctx := context.Background()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()

	tgRoot := filepath.Join(t.TempDir(), "telegram")
	if err := os.MkdirAll(tgRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceConfig{Catalog: cat})
	drv := telegramstorage.New(cat, func() string { return tgRoot })
	src := catalog.YTDLPSource{
		GroupKey:   "shared-group-key",
		GroupTitle: "Multi Video Post",
		GroupDate:  1700000000,
	}

	// Continuously create and discard sibling entries in the same group
	// directory while storing new files into that directory.
	const iterations = 25
	var wg sync.WaitGroup
	errCh := make(chan error, iterations*2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			id := fmt.Sprintf("dup-%d", i)
			local, err := cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{
				FileID:    id + ".media",
				JobID:     id,
				Directory: externalGroupDirectory(src.GroupTitle, src.GroupDate, src.GroupKey),
				GroupKey:  src.GroupKey,
			})
			if err != nil {
				errCh <- err
				return
			}
			if _, err := telegramstorage.Prepare(tgRoot, local); err != nil {
				errCh <- err
				return
			}
			if err := drv.Remove(ctx, local.FileID); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		workDir := t.TempDir()
		for i := 0; i < iterations; i++ {
			jobID := fmt.Sprintf("keep-%d", i)
			srcFile := filepath.Join(workDir, jobID+".mp4")
			payload := []byte("payload-" + jobID)
			if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
				errCh <- err
				return
			}
			_, dst, err := svc.storeDownloadedFile(ctx, jobID, src, tgRoot, srcFile, nil)
			if err != nil {
				errCh <- fmt.Errorf("iteration %d: %w", i, err)
				return
			}
			got, err := os.ReadFile(dst)
			if err != nil || !bytes.Equal(got, payload) {
				errCh <- fmt.Errorf("iteration %d: stored file mismatch: got=%q err=%v", i, got, err)
				return
			}
			// Clean up immediately so the group directory becomes empty again
			// for subsequent iterations to contend on.
			if err := drv.Remove(ctx, jobID+".media"); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
