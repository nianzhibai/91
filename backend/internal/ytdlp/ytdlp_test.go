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
	"slices"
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

func TestURLNormalizationSSRFAndCookies(t *testing.T) {
	ctx := context.Background()
	if urls := ExternalURLs("【超清】https://b23.tv/BV1xx411c7mD】", nil); !slices.Equal(urls, []string{"https://b23.tv/BV1xx411c7mD"}) {
		t.Fatalf("share URL extraction = %q", urls)
	}
	if len(ExternalURLs("https://t.me/channel/123", nil)) != 0 {
		t.Fatal("Telegram link treated as external URL")
	}
	norm, label, err := NormalizeURL("https://fxtwitter.com/alice/status/999?s=20#frag")
	if err != nil || norm.Host != "x.com" || norm.Fragment != "" || label != "X" {
		t.Fatalf("X normalize = %v label=%q err=%v", norm, label, err)
	}
	ytWatch, _, err := NormalizeURL("https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PL12345")
	if err != nil || !ShouldUseNoPlaylist(ytWatch) {
		t.Fatalf("watch URL with list= must enforce --no-playlist: %v %v", ytWatch, err)
	}
	if ytPl, _, err := NormalizeURL("https://www.youtube.com/playlist?list=PL12345"); err != nil || ShouldUseNoPlaylist(ytPl) {
		t.Fatalf("playlist URL forced --no-playlist: %v %v", ytPl, err)
	}

	// SSRF boundaries.
	for _, raw := range []string{
		"http://127.0.0.1/v.mp4", "http://localhost:9191/admin", "http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.10/v.mp4", "http://[::1]/v.mp4", "http://user:pass@example.com/v",
		"file:///etc/passwd", "ftp://example.com/v.mp4", "http://metadata.google.internal/",
	} {
		if _, _, err := ValidateTargetURL(ctx, raw, true); err == nil {
			t.Fatalf("SSRF URL accepted: %s", raw)
		}
	}

	// Cookie storage validation, alias normalization, subdomain resolution, and deletion.
	root := t.TempDir()
	valid := "# Netscape HTTP Cookie File\n.pornhub.com\tTRUE\t/\tTRUE\t0\tsession\tsecret\n"
	if _, err := SaveCookie(root, "../evil", []byte(valid)); err == nil {
		t.Fatal("accepted path traversal domain")
	}
	if _, err := SaveCookie(root, "pornhub.com", []byte("not a cookie file")); err == nil {
		t.Fatal("accepted invalid cookie content")
	}
	if entry, err := SaveCookie(root, "twitter.com", []byte(valid)); err != nil || entry.Domain != "x.com" {
		t.Fatalf("twitter alias: %+v err=%v", entry, err)
	}
	_, _ = SaveCookie(root, "pornhub.com", []byte(valid))
	_, _ = SaveCookie(root, "default", []byte(valid))
	if got := ResolveCookieFile(root, "https://cn.pornhub.com/view_video.php?viewkey=1"); filepath.Base(got) != "pornhub.com.txt" {
		t.Fatalf("subdomain resolution = %q", got)
	}
	_ = DeleteCookie(root, "pornhub.com")
	if got := ResolveCookieFile(root, "https://cn.pornhub.com/view_video.php?viewkey=1"); filepath.Base(got) != "default.txt" {
		t.Fatalf("deleted cookie fallback = %q", got)
	}
}

func TestProgressStderrCaptureAndErrorClassification(t *testing.T) {
	if p, ok := parseProgressLine("91PROG\tdownloading\t5242880\tNA\tNA\t1048576\t5\t10"); !ok || p.TotalBytes != 10485760 {
		t.Fatalf("progress parse = %+v ok=%v", p, ok)
	}
	if path, ok := parseFileLine("91FILE\t/tmp/media.mp4"); !ok || path != "/tmp/media.mp4" {
		t.Fatalf("file parse = %q %v", path, ok)
	}

	// Ring/tail stderr capture keeps final error after warnings.
	const failure = "ERROR: HTTP Error 412: Precondition Failed"
	buf := limitedBuffer{limit: len(failure)}
	_, _ = buf.Write([]byte("WARNING: retrying\n"))
	_, _ = buf.Write([]byte(failure))
	if buf.String() != failure {
		t.Fatalf("lost final error: %q", buf.String())
	}

	// Terminal HTTP 401/403/412 and bot-check errors are redacted and not retried; 429 and 503 after 403 warning ARE retried.
	for _, tc := range []struct {
		name      string
		stderr    string
		wantRetry bool
		wantSub   string
		noSub     string
	}{
		{"bot_check", "ERROR: [youtube] Sign in to confirm you're not a bot proxy=http://u:SECRET@p", false, "Cookie", "SECRET"},
		{"http_401", "ERROR: [generic] 401: HTTP Error 401: Unauthorized url=https://e/?token=SECRET", false, "401", "SECRET"},
		{"http_403", "WARNING: [Douyin] HTTP Error 403: Forbidden\nERROR: [Douyin] Fresh cookies are needed", false, "403", "SECRET"},
		{"http_412", "ERROR: [generic] Unable to download webpage: HTTP Error 412: Precondition Failed", false, "412", "SECRET"},
		{"http_429", "ERROR: HTTP Error 429: Too Many Requests", true, "", ""},
		{"warning_403_then_503", "WARNING: thumbnail HTTP Error 403: Forbidden\nERROR: HTTP Error 503: Service Unavailable", true, "", "403"},
		{"title_403_then_503", "ERROR: [youtube] Fix HTTP 403 guide: HTTP Error 503: Service Unavailable", true, "", "403"},
		{"warning_403_then_opt_err", "WARNING: HTTP Error 403: Forbidden\nyt-dlp: error: no such option: --bad", false, "", "403"},
	} {
		err := classifyCommandError(errors.New("exit status 1"), tc.stderr, false, false, false)
		var se *mediaimport.SourceError
		if !errors.As(err, &se) || (se.RetryAfter > 0) != tc.wantRetry ||
			(tc.wantSub != "" && !strings.Contains(se.Message, tc.wantSub)) ||
			(tc.noSub != "" && strings.Contains(se.Message, tc.noSub)) {
			t.Fatalf("%s: got %+v", tc.name, se)
		}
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
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c="+colorName+":s=32x32:d=0.3", "-c:v", "mpeg4", "-y", p).CombinedOutput(); err != nil {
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
	for y := range 16 {
		for x := range 16 {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	return p
}

func waitForJobState(t *testing.T, cat *catalog.Catalog, id, want string) *catalog.RemoteUploadJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := cat.GetRemoteUploadJob(context.Background(), id); err == nil && j.State == want {
			return j
		}
		time.Sleep(25 * time.Millisecond)
	}
	j, err := cat.GetRemoteUploadJob(context.Background(), id)
	t.Fatalf("job %s did not reach %s: state=%v err=%v", id, want, j, err)
	return nil
}

func TestYTDLPPipelineImportsDeduplicatesAndExpandsMultiVideo(t *testing.T) {
	ctx := context.Background()
	videoA, videoB := makeTestMP4(t, "blue"), makeTestMP4(t, "red")
	root := t.TempDir()
	tgDir, uploadDir, thumbDir := filepath.Join(root, "telegram"), filepath.Join(root, "uploads"), filepath.Join(root, "thumbs")
	cfgPath := filepath.Join(root, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("storage:\n  data_dir: "+root+"\ntelegram:\n  storage_directory: "+tgDir+"\nytdlp:\n  enabled: true\n  proxy: http://proxy.example:7890\n  concurrency: 2\n"), 0o600)
	cfgManager, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(filepath.Join(root, "91.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	_, _ = cat.EnsureTag(ctx, "4K", "user")

	var downloads atomic.Int32
	runner := &fakeRunner{
		probe: func(_ context.Context, _ config.YTDLP, targetURL string) (*ProbeResult, error) {
			switch {
			case strings.Contains(targetURL, "youtu.be/abc"), strings.Contains(targetURL, "youtube.com/watch?v=abc"):
				return &ProbeResult{Entries: []ProbeEntry{{URL: "https://www.youtube.com/watch?v=abc", Extractor: "Youtube", ID: "abc", Title: "YT Demo", Author: "DemoChannel", Duration: 120, Tags: []string{"4K", "UntrackedTag"}, SourceLabel: "YouTube"}}}, nil
			case strings.Contains(targetURL, "888/video/2"):
				return &ProbeResult{Entries: []ProbeEntry{{URL: targetURL, Extractor: "Twitter", ID: "888_2", Title: "Alice Tweet", Author: "alice", Duration: 12, SourceLabel: "X"}}}, nil
			case strings.Contains(targetURL, "x.com/alice/status/888"):
				return &ProbeResult{IsPlaylist: true, GroupTitle: "Alice Tweet", Entries: []ProbeEntry{
					{URL: "https://x.com/alice/status/888/video/1", Extractor: "Twitter", ID: "888_1", Title: "Alice Tweet", Author: "alice", Duration: 10, SourceLabel: "X"},
					{URL: "https://x.com/alice/status/888/video/2", Extractor: "Twitter", ID: "888_2", Title: "Alice Tweet", Author: "alice", Duration: 12, SourceLabel: "X"},
				}}, nil
			default:
				return &ProbeResult{Entries: []ProbeEntry{{URL: targetURL, Extractor: "PornHub", ID: "ph999", Title: "Dup", Author: "Creator", Duration: 120, SourceLabel: "Pornhub"}}}, nil
			}
		},
		download: func(_ context.Context, _ config.YTDLP, req DownloadRequest, onProgress func(Progress)) (*DownloadResult, error) {
			downloads.Add(1)
			tmpDir := t.TempDir()
			payload := videoA
			if strings.Contains(req.URL, "video/2") {
				payload = videoB
			}
			mediaPath := filepath.Join(tmpDir, "media.mp4")
			_ = os.WriteFile(mediaPath, payload, 0o600)
			if onProgress != nil {
				onProgress(Progress{Status: "finished", DownloadedBytes: int64(len(payload)), TotalBytes: int64(len(payload))})
			}
			return &DownloadResult{FilePath: mediaPath, ThumbnailPath: makeTestJPEG(t, tmpDir), Size: int64(len(payload)), TempDir: tmpDir}, nil
		},
	}

	svc := NewService(ServiceConfig{Catalog: cat, ConfigManager: cfgManager, DiskReserve: 1, Runner: runner})
	saved := make(chan *catalog.Video, 8)
	mgr, err := mediaimport.New(mediaimport.Config{Catalog: cat, YTDLPSource: svc, UploadDir: uploadDir, CommonThumbDir: thumbDir, DiskReserve: 1, OnVideoUploaded: func(v *catalog.Video) { saved <- v }})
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

	accept := func(updateID int64, rawURL, jobID, label string) {
		if err := cat.AcceptTelegramExternalLink(ctx,
			catalog.TelegramReceipt{BotID: 123, UpdateID: updateID, ChatID: 42, MessageID: updateID, SenderID: 42},
			&catalog.YTDLPSource{Origin: catalog.YTDLPOriginTelegram, BotID: 123, SenderID: 42, URL: rawURL, StorageTarget: telegramstorage.DriveID},
			jobID, label, 100,
		); err != nil {
			t.Fatal(err)
		}
		mgr.Wake()
	}

	// 1. Single YouTube import with matched pool tag + provided thumbnail.
	accept(1, "https://youtu.be/abc", "ytdlp-1", "YouTube")
	var v1 *catalog.Video
	select {
	case v1 = <-saved:
	case <-time.After(5 * time.Second):
		t.Fatal("YouTube video not imported")
	}
	if v1.DriveID != telegramstorage.DriveID || v1.Author != "DemoChannel" || v1.ThumbnailSource != catalog.ThumbnailProvided || v1.SampledSHA256 == "" {
		t.Fatalf("metadata mismatch: %+v", v1)
	}
	if _, err := os.Stat(mediaasset.ThumbnailPathInDir(thumbDir, v1.ID)); err != nil {
		t.Fatalf("thumbnail missing: %v", err)
	}
	if !slices.Contains(v1.Tags, "TG") || !slices.Contains(v1.Tags, "4K") || slices.Contains(v1.Tags, "UntrackedTag") {
		t.Fatalf("tags = %v", v1.Tags)
	}

	// 2. Canonical external duplicate skips download.
	beforeDL := downloads.Load()
	accept(2, "https://www.youtube.com/watch?v=abc", "ytdlp-2", "YouTube")
	if j2 := waitForJobState(t, cat, "ytdlp-2", catalog.RemoteUploadCompleted); j2.Stage != "duplicate" || j2.CompletedVideoID != v1.ID || downloads.Load() != beforeDL {
		t.Fatalf("canonical dup = %+v dl=%d/%d", j2, downloads.Load(), beforeDL)
	}

	// 3. Byte-identical different external ID collapses via sampled_sha256.
	accept(3, "https://www.pornhub.com/view_video.php?viewkey=ph999", "ytdlp-3", "Pornhub")
	if j3 := waitForJobState(t, cat, "ytdlp-3", catalog.RemoteUploadCompleted); j3.Stage != "duplicate" || j3.CompletedVideoID != v1.ID {
		t.Fatalf("byte dup = %+v", j3)
	}

	// 4. Multi-video X tweet expands into sibling jobs sharing group directory & receipt.
	accept(4, "https://x.com/alice/status/888", "ytdlp-4", "X")
	var v2 *catalog.Video
	select {
	case v2 = <-saved:
	case <-time.After(5 * time.Second):
		t.Fatal("expanded X video not imported")
	}
	if !strings.HasPrefix(v2.ParentID, "Alice Tweet-") {
		t.Fatalf("expanded group dir = %q", v2.ParentID)
	}
	if j4 := waitForJobState(t, cat, "ytdlp-4", catalog.RemoteUploadCompleted); j4.Stage != "duplicate" || j4.CompletedVideoID != v1.ID {
		t.Fatalf("entry 1 dup = %+v", j4)
	}
	if stats, err := cat.CountTelegramImports(ctx, time.Now()); err != nil || stats.TotalCompleted != 2 {
		t.Fatalf("import stats = %+v err=%v", stats, err)
	}
}

func TestDownloadSpaceAndGroupDirConcurrency(t *testing.T) {
	// Disk claim accounting avoids double-counting on-disk bytes and reserves cross-fs destinations atomically.
	dir := t.TempDir()
	const reserve = 1000
	avail := int64(2500)
	newSpace := func(estimate int64, withDest bool) *downloadSpace {
		work, err := mediaimport.ClaimDisk(dir)
		if err != nil {
			t.Fatal(err)
		}
		sp := &downloadSpace{reserve: reserve, estimate: estimate, workDir: dir, work: work, destDir: dir, available: func(string) (int64, error) { return avail, nil }}
		if withDest {
			sp.dest, err = mediaimport.ClaimDisk(dir)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !sp.admit(sp.work, dir, estimate) || (sp.dest != nil && !sp.admit(sp.dest, dir, estimate)) {
			t.Fatal("admit failed")
		}
		return sp
	}
	s1, s2 := newSpace(600, false), newSpace(600, false)
	defer s1.release()
	defer s2.release()
	for _, written := range []int64{230, 460} {
		avail = 2500 - written - (written - 230)
		if s1.syncAndCheckLow(written) {
			t.Fatalf("s1 false disk-low at %d", written)
		}
		avail = 2500 - 2*written
		if s2.syncAndCheckLow(written) {
			t.Fatalf("s2 false disk-low at %d", written)
		}
	}
	avail = 1100
	if !s1.low() {
		t.Fatal("expected disk low under pressure")
	}
	s1.release()
	s2.release()

	avail = 1800
	d1, d2 := newSpace(0, true), newSpace(0, true)
	defer d1.release()
	defer d2.release()
	d1.finishDownload()
	d2.finishDownload()
	if !d1.admitDestination(600) || d2.admitDestination(600) {
		t.Fatal("destination admission did not serialize space")
	}
	var sink bytes.Buffer
	_, _ = (diskClaimWriter{dst: &sink, claim: d1.dest}).Write(make([]byte, 400))
	avail = 1400
	if !d2.admitDestination(200) {
		t.Fatal("second destination should fit after partial copy")
	}

	// Group directory removal race during concurrent storeDownloadedFile.
	ctx := context.Background()
	cat, err := catalog.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	tgRoot := filepath.Join(t.TempDir(), "telegram")
	_ = os.MkdirAll(tgRoot, 0o750)
	svc := NewService(ServiceConfig{Catalog: cat})
	drv := telegramstorage.New(cat, func() string { return tgRoot })
	src := catalog.YTDLPSource{GroupKey: "shared-group", GroupTitle: "Multi Video", GroupDate: 1700000000}

	const iterations = 20
	var wg sync.WaitGroup
	errCh := make(chan error, iterations*2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range iterations {
			id := fmt.Sprintf("dup-%d", i)
			local, err := cat.ReserveTelegramLocalFile(ctx, catalog.TelegramLocalFile{FileID: id + ".media", JobID: id, Directory: externalGroupDirectory(src.GroupTitle, src.GroupDate, src.GroupKey), GroupKey: src.GroupKey})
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
	go func() {
		defer wg.Done()
		workDir := t.TempDir()
		for i := range iterations {
			jobID := fmt.Sprintf("keep-%d", i)
			srcFile := filepath.Join(workDir, jobID+".mp4")
			payload := []byte("payload-" + jobID)
			_ = os.WriteFile(srcFile, payload, 0o600)
			_, dst, err := svc.storeDownloadedFile(ctx, jobID, src, tgRoot, srcFile, nil)
			if err != nil {
				errCh <- err
				return
			}
			if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, payload) {
				errCh <- fmt.Errorf("stored mismatch: %q %v", got, err)
				return
			}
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
