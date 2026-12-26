package scriptcrawler

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/fingerprint"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/preview"
)

const (
	scriptCrawlerDuplicateBytes = "duplicate-video-bytes"
	scriptCrawlerUniqueBytes    = "unique-video-bytes"
	scriptCrawlerWebPBase64     = "UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA=="
	nearDuplicateTestDuration   = 12
	nearDuplicateTestContent    = -0.743643887037151
	letterbox                   = "scale=240:136,pad=240:180:0:22:black"
)

func writeScriptCrawlerFFprobeStub(t *testing.T, dir string, ok bool) string {
	t.Helper()
	name, body := "ffprobe-ok.sh", "#!/bin/sh\necho video\nexit 0\n"
	if !ok {
		name, body = "ffprobe-fail.sh", "#!/bin/sh\necho 'moov atom not found' >&2\nexit 1\n"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeScriptCrawlerFFmpegStub(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "ffmpeg-hls.sh")
	body := `#!/bin/sh
if [ "$#" -eq 3 ] && [ "$1" = "-hide_banner" ] && [ "$2" = "-h" ] && [ "$3" = "demuxer=hls" ]; then
  if [ "${GO_SCRIPTCRAWLER_FFMPEG_HELP_FAIL:-}" = "1" ]; then
    echo "hls help unavailable" >&2
    exit 1
  fi
  if [ -n "${GO_SCRIPTCRAWLER_FFMPEG_HLS_HELP:-}" ]; then
    printf '%s\n' "$GO_SCRIPTCRAWLER_FFMPEG_HLS_HELP"
  else
    printf '%s\n' \
      '  -allowed_extensions <string> .D.........' \
      '  -allowed_segment_extensions <string> .D.........' \
      '  -extension_picky <boolean> .D.........'
  fi
  exit 0
fi
if [ -n "$GO_SCRIPTCRAWLER_FFMPEG_ARGS_FILE" ]; then printf '%s\n' "$@" > "$GO_SCRIPTCRAWLER_FFMPEG_ARGS_FILE"; fi
out=""
for arg do out="$arg"; done
printf 'hls-video-bytes' > "$out"
`
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeScriptCrawlerWebP(t *testing.T, path string) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(scriptCrawlerWebPBase64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func serveScriptCrawlerMedia(t *testing.T, payload string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, payload)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/video.mp4"
}

func serveScriptCrawlerFiles(t *testing.T, dir string) string {
	t.Helper()
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(server.Close)
	return server.URL
}

func requireFFmpeg(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	return ffmpeg
}

func renderClip(t *testing.T, ffmpeg, path string, duration int, startX float64, filter string) {
	t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("mandelbrot=size=240x180:rate=10:maxiter=150:end_pts=60:start_x=%g", startX),
		"-t", fmt.Sprint(duration)}
	if filter != "" {
		args = append(args, "-vf", filter)
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-crf", "30", path)
	if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("render %s: %v: %s", filepath.Base(path), err, out)
	}
}

func sampleClip(t *testing.T, ffmpeg, path string, duration int) *mediasig.Signature {
	t.Helper()
	windows := preview.TeaserSourceWindows(float64(duration))
	clips := make([]mediasig.Clip, 0, len(windows))
	for _, w := range windows {
		clips = append(clips, mediasig.Clip{Path: path, Offset: w.Start, Window: w})
	}
	sig, err := mediasig.Extract(context.Background(), ffmpeg, time.Duration(duration)*time.Second, clips)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func seedSignedCandidate(t *testing.T, cat *catalog.Catalog, id string, duration int, sig *mediasig.Signature) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	video := &catalog.Video{
		ID: id, DriveID: "storage", FileID: id + "-file", Title: "Unrelated " + id, Size: 1000,
		DurationSeconds: duration, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatal(err)
	}
	stored, err := cat.GetVideo(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.CompleteMediaForSource(ctx, stored, sig); err != nil {
		t.Fatal(err)
	}
}

func assertCrawlerDuplicateRecord(t *testing.T, path, sourceID, canonicalID, reason, outcome string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var gotReason, gotOutcome, gotCanonical, encoded string
	if err := db.QueryRow(`SELECT reason,outcome,canonical_video_id,evidence FROM duplicate_records WHERE video_id=?`, sourceID).Scan(&gotReason, &gotOutcome, &gotCanonical, &encoded); err != nil {
		t.Fatal(err)
	}
	if gotReason != reason || gotOutcome != outcome || gotCanonical != canonicalID {
		t.Fatalf("decision=%s/%s/%s, want %s/%s/%s", gotReason, gotOutcome, gotCanonical, reason, outcome, canonicalID)
	}
	var evidence dedupe.Evidence
	if err := json.Unmarshal([]byte(encoded), &evidence); err != nil || evidence.MatchedVideoID != canonicalID {
		t.Fatalf("evidence=%+v err=%v", evidence, err)
	}
	if reason == dedupe.ReasonSignature && (evidence.Match == nil || evidence.Match.Signature == nil) {
		t.Fatalf("dropped signature evidence: %+v", evidence)
	}
}

func TestCrawlerRunOnceDownloadsSkipsValidatesAndAbsoluteJobPaths(t *testing.T) {
	ctx := context.Background()
	mediaURL := serveScriptCrawlerMedia(t, "helper-video")

	// Core download: checks preview pending, fingerprint ready, tags, timestamps, ignored description, abs job paths, and second-run skip.
	tmp := t.TempDir()
	t.Chdir(tmp)
	scriptDir := filepath.Join(tmp, "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`assert os.path.isabs(sys.argv[sys.argv.index("--job")+1]) and os.path.isabs(job["work_dir"])
c=read(); send(c,"page",items=[dict(discovery_key="detail:abc-123",source_id="abc-123",locator={})],next_cursor=None)
c=read()
if c["type"]=="resolve":
    send(c,"item",discovery_key="detail:abc-123",source_id="abc-123",title="Imported Video",author="helper",duration_seconds=42,description="Legacy",media=dict(type="url",url=%q))
    stop()
else:
    assert c["type"]=="stop"
    send(c,"stopped")
`, mediaURL)
	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.Driver = New(Config{ID: "demo", RootDir: filepath.Join("data", "crawler")})
		cfg.CrawlerName = "Demo Crawler"
		cfg.WorkDir = scriptDir
	})
	res, err := c.RunOnce(ctx, 1)
	if err != nil || res.NewVideos != 1 || res.Known != 0 || res.Failed != 0 {
		t.Fatalf("first run: %+v %v", res, err)
	}
	v, err := c.cfg.Catalog.GetVideo(ctx, importVideoID("demo", "abc-123"))
	if err != nil || v.Title != "Imported Video" || v.Author != "helper" || v.DurationSeconds != 42 || v.FileID != mediaFileStem("abc-123")+".mp4" || v.Size == 0 {
		t.Fatalf("video = %+v err=%v", v, err)
	}
	if !v.PublishedAt.Equal(v.CreatedAt) || v.PreviewStatus != "pending" || v.FingerprintStatus != "ready" || v.SampledSHA256 == "" || !slices.Contains(v.Tags, "Demo Crawler") {
		t.Fatalf("video state = %+v", v)
	}
	if counts, err := c.cfg.Catalog.CountDueGeneration(ctx, "demo", true, time.Now()); err != nil || counts.Media != 1 {
		t.Fatalf("due generation=%+v err=%v", counts, err)
	}
	if encoded, err := json.Marshal(v); err != nil || strings.Contains(string(encoded), `"description"`) {
		t.Fatalf("unexpected description field: %s %v", encoded, err)
	}
	if res, err = c.RunOnce(ctx, 1); err != nil || res.NewVideos != 0 || res.Known != 1 || res.ResolveCalls != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}

	// Invalid downloaded video (ffprobe failure) is rejected, removed, and not marked seen.
	cBad := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.Driver = New(Config{ID: "demo-bad", RootDir: filepath.Join(t.TempDir(), "crawler")})
		cfg.FFprobePath = writeScriptCrawlerFFprobeStub(t, t.TempDir(), false)
	})
	resBad, err := cBad.RunOnce(ctx, 1)
	if err == nil || resBad.NewVideos != 0 || resBad.Failed != 1 {
		t.Fatalf("invalid download: %+v %v", resBad, err)
	}
	if _, err := cBad.cfg.Catalog.GetVideo(ctx, importVideoID("demo-bad", "abc-123")); err == nil {
		t.Fatal("invalid video imported")
	}
	if _, err := os.Stat(filepath.Join(cBad.cfg.Driver.VideosDir(), mediaFileStem("abc-123")+".mp4")); !os.IsNotExist(err) {
		t.Fatalf("invalid file retained: %v", err)
	}
	if seen, err := cBad.cfg.Catalog.ListCrawlerSourceIDs(ctx, Kind, "demo-bad"); err != nil || len(seen) != 0 {
		t.Fatalf("invalid source marked seen: %v %v", seen, err)
	}
}

func TestCrawlerRunOnceSkipsThenRestoresRetainedLocalVideo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var requests atomic.Int32
	var failRemote atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if failRemote.Load() {
			http.Error(w, "remote unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("restored-video-bytes"))
	}))
	defer srv.Close()

	body := fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="detail:abc-123",source_id="abc-123",locator={})],next_cursor=None)
c=read()
if c["type"]=="resolve":
    send(c,"item",discovery_key="detail:abc-123",source_id="abc-123",title="Restorable",media=dict(type="url",url=%q))
    stop()
else:
    assert c["type"]=="stop"
    send(c,"stopped")
`, srv.URL+"/video.mp4?token=restore")
	c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
		cfg.Driver = New(Config{ID: "demo", RootDir: filepath.Join(t.TempDir(), "crawler")})
		cfg.HTTPClient = srv.Client()
	})
	cat, drv := c.cfg.Catalog, c.cfg.Driver
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: drv.ID(), Kind: Kind, Name: "Demo"}); err != nil {
		t.Fatal(err)
	}
	if res, err := c.RunOnce(ctx, 1); err != nil || res.NewVideos != 1 || requests.Load() != 1 {
		t.Fatalf("initial run: %+v reqs=%d err=%v", res, requests.Load(), err)
	}
	videos, err := cat.ListVideosByDrive(ctx, "demo")
	if err != nil || len(videos) != 1 {
		t.Fatalf("videos=%v err=%v", videos, err)
	}
	v := videos[0]
	v.PublishedAt = v.CreatedAt.Add(-365 * 24 * time.Hour)
	if err := cat.UpsertVideo(ctx, v); err != nil {
		t.Fatal(err)
	}
	_, _ = cat.EnsureTag(ctx, "保留标签", "user")
	deletedTag, _ := cat.EnsureTag(ctx, "已删除标签", "user")
	_ = cat.SetManualVideoTags(ctx, v.ID, []string{"保留标签", "已删除标签"})
	crawlerTag, _ := cat.EnsureCrawlerTag(ctx, "Demo")
	_, _ = cat.EnsureCrawlerTagForVideo(ctx, v.ID, crawlerTag.Label)
	_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, catalog.DeleteVideoTombstoneOptions{})
	_ = cat.ReconcileVideoTags(ctx)
	if _, found, err := cat.LookupTagLabel(ctx, crawlerTag.Label); err != nil || !found {
		t.Fatalf("crawler tag removed: found=%v err=%v", found, err)
	}
	_, _ = cat.DeleteTag(ctx, deletedTag.ID)
	_ = cat.RemoveDeletedVideo(ctx, v.ID)

	failRemote.Store(true)
	if res, err := c.RunOnce(ctx, 1); err != nil || res.NewVideos != 0 || res.Known != 1 || requests.Load() != 1 {
		t.Fatalf("second crawl: %+v reqs=%d err=%v", res, requests.Load(), err)
	}
	if _, err := cat.GetVideo(ctx, v.ID); err == nil {
		t.Fatal("restored prematurely during crawl")
	}
	if restoredCount, err := c.RestoreRequestedVideos(ctx); err != nil || restoredCount != 1 {
		t.Fatalf("restore count=%d err=%v", restoredCount, err)
	}
	restored, err := cat.GetVideo(ctx, v.ID)
	if err != nil || restored.FileID != v.FileID || restored.PreviewStatus != "pending" || !restored.PublishedAt.Equal(restored.CreatedAt) {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
	if len(restored.Tags) != 2 || restored.Tags[0] != crawlerTag.Label || restored.Tags[1] != "保留标签" {
		t.Fatalf("restored tags=%v", restored.Tags)
	}
	if _, found, err := cat.LookupTagLabel(ctx, "已删除标签"); err != nil || found {
		t.Fatalf("recreated deleted tag: found=%v err=%v", found, err)
	}
	metadata, err := cat.ListVideoTagMetadata(ctx, []string{v.ID})
	if err != nil || metadata[v.ID]["保留标签"].Source != "manual" || metadata[v.ID][crawlerTag.Label].Source != "crawler" {
		t.Fatalf("tag metadata=%#v err=%v", metadata, err)
	}
	if deleted, err := cat.IsVideoDeleted(ctx, v.ID); err != nil || deleted {
		t.Fatalf("tombstone remains: %v %v", deleted, err)
	}
}

func TestImporterRestoreRequestedVideosMatchesCurrentRulesForTaglessVideo(t *testing.T) {
	t.Parallel()
	for _, manual := range []bool{false, true} {
		name := "automatic"
		if manual {
			name = "manual_empty"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			cat, err := catalog.Open(filepath.Join(root, "catalog.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cat.Close() })
			drv := New(Config{ID: "tagless", RootDir: filepath.Join(root, "crawler")})
			if err := drv.Init(ctx); err != nil {
				t.Fatal(err)
			}
			_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: drv.ID(), Kind: Kind, Name: "Crawler", RootID: "/"})
			media := []byte("retained media")
			_ = os.WriteFile(filepath.Join(drv.VideosDir(), "retained.mp4"), media, 0o600)
			now := time.Now()
			video := &catalog.Video{ID: BuildVideoID(drv.ID(), "source-1"), DriveID: drv.ID(), FileID: "retained.mp4", FileName: "retained.mp4", Title: "travel clip", Size: int64(len(media)), PublishedAt: now, CreatedAt: now}
			_ = cat.UpsertVideo(ctx, video)
			if manual {
				_ = cat.SetManualVideoTags(ctx, video.ID, nil)
			}
			_ = cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, catalog.DeleteVideoTombstoneOptions{})
			_, _ = cat.CreateTagAndClassify(ctx, "travel", "user")
			_ = cat.RemoveDeletedVideo(ctx, video.ID)

			importer := &Importer{cfg: ImporterConfig{Driver: drv, Catalog: cat}}
			if count, err := importer.RestoreRequestedVideos(ctx); err != nil || count != 1 {
				t.Fatalf("restore=%d err=%v", count, err)
			}
			saved, err := cat.GetVideo(ctx, video.ID)
			if err != nil {
				t.Fatal(err)
			}
			if manual && len(saved.Tags) != 0 {
				t.Fatalf("restore filled manually cleared tags: %v", saved.Tags)
			}
			if !manual && (len(saved.Tags) != 1 || saved.Tags[0] != "travel") {
				t.Fatalf("restore missed rule tag: %v", saved.Tags)
			}
		})
	}
}

func TestCrawlerRunOnceSkipsExactDuplicateAndBlacklisted(t *testing.T) {
	t.Parallel()
	for _, blacklisted := range []bool{false, true} {
		name := "live_duplicate"
		if blacklisted {
			name = "blacklisted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/dup.mp4" {
					fmt.Fprint(w, scriptCrawlerDuplicateBytes)
					return
				}
				fmt.Fprint(w, scriptCrawlerUniqueBytes)
			}))
			defer srv.Close()

			body := fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="d:dup",source_id="dup-source",locator={}),dict(discovery_key="d:uniq",source_id="unique-source",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="d:dup",source_id="dup-source",title="Dup",media=dict(type="url",url=%q))
c=read(); send(c,"item",discovery_key="d:uniq",source_id="unique-source",title="Uniq",media=dict(type="url",url=%q))
stop()
`, srv.URL+"/dup.mp4", srv.URL+"/uniq.mp4")
			c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
				cfg.Driver = New(Config{ID: "demo", RootDir: filepath.Join(t.TempDir(), "crawler")})
			})
			cat, drv := c.cfg.Catalog, c.cfg.Driver
			_ = drv.Init(ctx)

			seedFile := "seed-canonical.mp4"
			_ = os.WriteFile(filepath.Join(drv.VideosDir(), seedFile), []byte(scriptCrawlerDuplicateBytes), 0o644)
			sampled, err := fingerprint.Compute(ctx, drv, &catalog.Video{ID: "seed-for-hash", DriveID: drv.ID(), FileID: seedFile, Size: int64(len(scriptCrawlerDuplicateBytes))}, fingerprint.Config{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(drv.VideosDir(), seedFile))

			now := time.Now()
			_ = cat.UpsertVideo(ctx, &catalog.Video{
				ID: "existing-canonical", DriveID: "other-drive", FileID: "existing.mp4", FileName: "existing.mp4", Title: "Existing",
				Size: int64(len(scriptCrawlerDuplicateBytes)), Ext: "mp4", SampledSHA256: sampled, FingerprintStatus: "ready",
				PublishedAt: now, CreatedAt: now, UpdatedAt: now,
			})
			if blacklisted {
				if err := cat.DeleteVideoGroup(ctx, "existing-canonical", catalog.VideoDeletionOptions{}, time.Time{}, nil, nil); err != nil {
					t.Fatal(err)
				}
			}

			res, err := c.RunOnce(ctx, 1)
			if err != nil || res.NewVideos != 1 || res.Duplicates != 1 || res.Failed != 0 || res.Checked != 2 {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			if _, err := cat.GetVideo(ctx, importVideoID("demo", "dup-source")); err == nil {
				t.Fatal("duplicate imported")
			}
			if _, err := os.Stat(filepath.Join(drv.VideosDir(), mediaFileStem("dup-source")+".mp4")); !os.IsNotExist(err) {
				t.Fatalf("duplicate local file retained: %v", err)
			}
			if v, err := cat.GetVideo(ctx, importVideoID("demo", "unique-source")); err != nil || v.FingerprintStatus != "ready" {
				t.Fatalf("unique video=%+v err=%v", v, err)
			}
			seen, err := cat.ListCrawlerSourceIDs(ctx, Kind, "demo")
			if err != nil || !slices.Contains(seen, "dup-source") || !slices.Contains(seen, "unique-source") {
				t.Fatalf("seen=%v err=%v", seen, err)
			}
			if !blacklisted {
				assertCrawlerDuplicateRecord(t, filepath.Join(filepath.Dir(c.cfg.ScriptPath), "catalog.db"), importVideoID("demo", "dup-source"), "existing-canonical", "sampled_sha256", "skipped_import")
			}
		})
	}
}

func TestNearDuplicateSamplesOnlyWhenSignaturesExist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	cat, err := catalog.Open(filepath.Join(dir, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	sourcePath := filepath.Join(dir, "source.mp4")
	_ = os.WriteFile(sourcePath, []byte("video"), 0o644)
	marker := filepath.Join(dir, "ffmpeg-ran")
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	_ = os.WriteFile(ffmpegPath, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o755)
	importer := &Importer{cfg: ImporterConfig{Driver: New(Config{ID: "crawler", RootDir: dir}), Catalog: cat, FFmpegPath: ffmpegPath}}
	source := &catalog.Video{ID: "source", Title: "New title", DurationSeconds: 600}

	seedSignedCandidate(t, cat, "unsigned", 600, nil)
	if match, err := importer.findNearDuplicateVideo(ctx, source, sourcePath); err != nil || match != nil {
		t.Fatalf("match=%v err=%v", match, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("sampled download without stored signatures")
	}
	seedSignedCandidate(t, cat, "candidate", 600, &mediasig.Signature{Duration: 600 * time.Second, Frames: []mediasig.Frame{{Informative: true}}})
	if match, err := importer.findNearDuplicateVideo(ctx, source, sourcePath); err != nil || match != nil {
		t.Fatalf("match=%v err=%v", match, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("did not sample download when stored signature existed")
	}
}

func TestCrawlerImportNearDuplicateKeepsExistingCanonical(t *testing.T) {
	t.Parallel()
	ffmpeg := requireFFmpeg(t)
	sharedDir := t.TempDir()
	libraryClip := filepath.Join(sharedDir, "library.mp4")
	reencodedClip := filepath.Join(sharedDir, "reencoded.mp4")
	renderClip(t, ffmpeg, libraryClip, nearDuplicateTestDuration, nearDuplicateTestContent, "")
	renderClip(t, ffmpeg, reencodedClip, nearDuplicateTestDuration, nearDuplicateTestContent, letterbox)
	librarySig := sampleClip(t, ffmpeg, libraryClip, nearDuplicateTestDuration)
	writeScriptCrawlerWebP(t, filepath.Join(sharedDir, "thumb.jpg"))
	mediaURL := serveScriptCrawlerFiles(t, sharedDir)

	for _, location := range []string{"local", "uploaded"} {
		t.Run(location, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "catalog.db")
			cat, err := catalog.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cat.Close() })
			drv := New(Config{ID: "demo", RootDir: filepath.Join(tmp, "crawler")})
			_ = drv.Init(ctx)
			commonThumbDir := filepath.Join(tmp, "common-thumbs")
			_ = os.MkdirAll(commonThumbDir, 0o755)

			now := time.Now()
			smallerID := "smaller-canonical"
			existingDrive, existingFile := drv.ID(), filepath.Join(drv.VideosDir(), "smaller.mp4")
			if location == "uploaded" {
				existingDrive, existingFile = "remote-drive", filepath.Join(t.TempDir(), "remote-smaller.mp4")
			}
			_ = os.WriteFile(existingFile, []byte("small"), 0o600)
			previewFile := filepath.Join(commonThumbDir, "existing-preview.mp4")
			_ = os.WriteFile(previewFile, []byte("preview"), 0o600)
			_ = cat.UpsertVideo(ctx, &catalog.Video{
				ID: smallerID, DriveID: existingDrive, FileID: "smaller.mp4", FileName: "smaller.mp4",
				Title: "Library title", DurationSeconds: nearDuplicateTestDuration, Size: 5, Ext: "mp4",
				ThumbnailURL: "/p/thumb/" + smallerID, Views: 7, Favorites: 3, PreviewStatus: "ready", PreviewLocal: "existing-preview.mp4",
				PublishedAt: now, CreatedAt: now, UpdatedAt: now,
			})
			writeScriptCrawlerWebP(t, mediaasset.ThumbnailPathInDir(commonThumbDir, smallerID))
			if v, err := cat.GetVideo(ctx, smallerID); err != nil || cat.CompleteMediaForSource(ctx, v, librarySig) != nil {
				t.Fatalf("seed signature failed: %v", err)
			}
			userID, _ := cat.CreateUser(ctx, "viewer", "hash", "user")
			_, _ = cat.SetUserReaction(ctx, userID, smallerID, catalog.VideoReactionLike)
			_ = cat.CreateVideoShare(ctx, "share", "share-token", smallerID, time.Now())
			before, _ := cat.GetVideo(ctx, smallerID)

			c := NewCrawler(CrawlerConfig{
				Driver: drv, Catalog: cat, FFmpegPath: ffmpeg,
				FFprobePath: writeScriptCrawlerFFprobeStub(t, tmp, true), CommonThumbDir: commonThumbDir,
			})
			imported, err := c.Import(ctx, ctx, Item{
				DiscoveryKey: "detail:test", SourceID: "larger-source", Title: "Different title",
				DurationSeconds: nearDuplicateTestDuration,
				Media:           MediaRef{Type: "url", URL: mediaURL + "/reencoded.mp4"},
				Thumbnail:       &MediaRef{Type: "url", URL: mediaURL + "/thumb.jpg"},
			})
			if err != nil || imported != ImportDuplicate {
				t.Fatalf("outcome=%s err=%v, want duplicate", imported, err)
			}
			existing, err := cat.GetVideo(ctx, smallerID)
			if err != nil || existing.Size != 5 || existing.DriveID != before.DriveID || existing.Likes != 1 || existing.Views != 7 || existing.Favorites != 3 || !existing.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("existing changed: before=%+v after=%+v err=%v", before, existing, err)
			}
			if _, err := cat.GetVideo(ctx, importVideoID("demo", "larger-source")); err == nil {
				t.Fatal("duplicate imported")
			}
			for _, p := range []string{existingFile, previewFile, mediaasset.ThumbnailPathInDir(commonThumbDir, smallerID)} {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("existing asset removed: %s %v", p, err)
				}
			}
			for _, p := range []string{filepath.Join(drv.VideosDir(), mediaFileStem("larger-source")+".mp4"), mediaasset.ThumbnailPathInDir(commonThumbDir, importVideoID("demo", "larger-source"))} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Fatalf("candidate asset retained: %s", p)
				}
			}
			if known, err := cat.KnownCrawlerCandidates(ctx, drv.ID(), []catalog.CrawlerIdentity{{DiscoveryKey: "detail:test"}}); err != nil || !known["detail:test"] {
				t.Fatalf("missing discovery alias: %v %v", known, err)
			}
			assertCrawlerDuplicateRecord(t, dbPath, importVideoID("demo", "larger-source"), smallerID, dedupe.ReasonSignature, "skipped_import")
		})
	}
}

func TestProbeDurationEnablesNearDupeAndPersistsSignatureWhenScriptOmitsDuration(t *testing.T) {
	t.Parallel()
	ffmpeg := requireFFmpeg(t)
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
	renderClip(t, ffmpeg, clipA, 12, nearDuplicateTestContent, "")
	renderClip(t, ffmpeg, clipALetterbox, 12, nearDuplicateTestContent, letterbox)
	renderClip(t, ffmpeg, clipB, 12, -1.25, "")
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
	_ = drv.Init(ctx)
	imp := &Importer{cfg: ImporterConfig{Driver: drv, Catalog: cat, CrawlerName: "ProbeCrawler", FFmpegPath: ffmpeg, FFprobePath: ffprobe, FFmpegThreads: 1, HTTPClient: server.Client()}}

	if outcome, err := imp.Import(ctx, ctx, Item{DiscoveryKey: "dup-key", SourceID: "dup-src", Title: "Reencoded", Media: MediaRef{Type: "url", URL: server.URL + "/reencode.mp4"}}); err != nil || outcome != ImportDuplicate {
		t.Fatalf("reencoded without duration: %s %v", outcome, err)
	}
	if outcome, err := imp.Import(ctx, ctx, Item{DiscoveryKey: "uniq-key", SourceID: "uniq-src", Title: "Unique", Media: MediaRef{Type: "url", URL: server.URL + "/unique.mp4"}}); err != nil || outcome != ImportAdded {
		t.Fatalf("unique without duration: %s %v", outcome, err)
	}
	stored, err := cat.GetVideo(ctx, importVideoID("probe-crawler", "uniq-src"))
	if err != nil || stored.DurationSeconds < 11 || stored.DurationSeconds > 13 || stored.MediaStatus != "ready" {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
	if sigs, err := cat.LoadVideoSignatures(ctx, []string{stored.ID}); err != nil || sigs[stored.ID] == nil || sigs[stored.ID].InformativeFrames() < mediasig.MinComparableFrames {
		t.Fatalf("persisted signature invalid: %v %v", sigs, err)
	}
	entries, _ := os.ReadDir(drv.VideosDir())
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("leftover staged part file: %s", e.Name())
		}
	}
}

func TestProbeDownloadedVideoPrefersVideoStreamDurationOverLongerAudio(t *testing.T) {
	t.Parallel()
	ffmpeg := requireFFmpeg(t)
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	mediaPath := filepath.Join(t.TempDir(), "audio-longer.mp4")
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=3",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "8",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", mediaPath).CombinedOutput(); err != nil {
		t.Fatalf("synthesize mp4: %v (%s)", err, out)
	}
	imp := &Importer{cfg: ImporterConfig{FFprobePath: ffprobe}}
	if dur, err := imp.probeDownloadedVideo(context.Background(), mediaPath); err != nil || dur < 2.5 || dur > 3.5 {
		t.Fatalf("probed duration = %.2fs err=%v, want ~3.0s", dur, err)
	}
}

func TestFailedPublishCompensatesAdmissionSoNextCrawlRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	cat, err := catalog.Open(filepath.Join(tmp, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	drv := New(Config{ID: "publish-fail", RootDir: filepath.Join(tmp, "crawler")})
	_ = drv.Init(ctx)
	imp := &Importer{cfg: ImporterConfig{Driver: drv, Catalog: cat, CrawlerName: "PublishFail", FFprobePath: writeScriptCrawlerFFprobeStub(t, tmp, true), HTTPClient: http.DefaultClient}}

	sourceID := "retry-after-publish-fail"
	finalPath, _ := drv.VideoPath(mediaFileStem(sourceID) + ".mp4")
	_ = os.MkdirAll(filepath.Join(finalPath, "blocker"), 0o755)

	item := Item{DiscoveryKey: "dk-1", SourceID: sourceID, Title: "Retryable", Media: MediaRef{Type: "url", URL: serveScriptCrawlerMedia(t, "valid-video-payload")}}
	if _, err := imp.Import(ctx, ctx, item); err == nil {
		t.Fatal("expected publish failure when destination is a directory")
	}
	if known, err := cat.KnownCrawlerCandidates(ctx, drv.ID(), []catalog.CrawlerIdentity{{DiscoveryKey: "dk-1", SourceID: sourceID}}); err != nil || known["dk-1"] {
		t.Fatalf("failed publish left source known: %v %v", known, err)
	}
	if _, err := cat.GetVideo(ctx, importVideoID(drv.ID(), sourceID)); err == nil {
		t.Fatal("failed publish left orphan catalog row")
	}
	_ = os.RemoveAll(finalPath)
	if outcome, err := imp.Import(ctx, ctx, item); err != nil || outcome != ImportAdded {
		t.Fatalf("retry outcome=%s err=%v", outcome, err)
	}
	if _, err := os.Stat(finalPath); err != nil {
		t.Fatalf("published video missing after retry: %v", err)
	}
}

func TestConcurrentDownloadPipeline(t *testing.T) {
	t.Parallel()
	t.Run("strict_target_and_ordered_commits", func(t *testing.T) {
		var inFlight, maxInFlight, importedEvents atomic.Int32
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		releaseV1 := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
		t.Cleanup(releaseV1)
		firstStarted := make(chan struct{}, 1)

		mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := inFlight.Add(1)
			for prev := maxInFlight.Load(); cur > prev && !maxInFlight.CompareAndSwap(prev, cur); prev = maxInFlight.Load() {
			}
			defer inFlight.Add(-1)
			switch r.URL.Path {
			case "/v1.mp4":
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseFirst:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "video-payload-1")
			case "/v2.mp4":
				select {
				case <-firstStarted:
				case <-time.After(2 * time.Second):
				}
				_, _ = io.WriteString(w, "video-payload-2")
			case "/v3.mp4":
				_, _ = io.WriteString(w, "video-payload-2")
				time.AfterFunc(40*time.Millisecond, releaseV1)
			case "/v4.mp4":
				w.WriteHeader(http.StatusInternalServerError)
			case "/v5.mp4", "/v6.mp4":
				_, _ = io.WriteString(w, "video-payload-"+r.URL.Path)
			default:
				http.NotFound(w, r)
			}
		}))
		defer mediaServer.Close()

		body := fmt.Sprintf(`base = %q
c = read()
send(c, "page", items=[dict(discovery_key="k"+str(i), source_id="s"+str(i), locator=dict(id=str(i))) for i in range(1,7)], next_cursor=None)
while True:
    c = read()
    if c["type"] == "stop":
        send(c, "stopped"); break
    cid = c["candidate"]["locator"]["id"]
    send(c, "item", discovery_key=c["candidate"]["discovery_key"], source_id=c["candidate"]["source_id"], title="Video "+cid, media=dict(type="url", url=base+"/v"+cid+".mp4"))
`, mediaServer.URL)
		c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
			cfg.DownloadConcurrency = 2
			cfg.ProgressSaveInterval = 500 * time.Millisecond
			cfg.OnVideoImported = func(string) { importedEvents.Add(1) }
		})
		result, err := c.RunOnce(context.Background(), 3)
		if err == nil || result.State != "partial" || result.NewVideos != 3 || !result.TargetReached || result.StopReason != "target_reached" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if result.Duplicates != 1 || result.Failed != 1 || result.ResolveCalls != 5 || maxInFlight.Load() < 2 || importedEvents.Load() != 3 {
			t.Fatalf("accounting: dup=%d fail=%d resolves=%d maxInFlight=%d events=%d", result.Duplicates, result.Failed, result.ResolveCalls, maxInFlight.Load(), importedEvents.Load())
		}
		wantOrder := []string{importVideoID(result.DriveID, "s1"), importVideoID(result.DriveID, "s2"), importVideoID(result.DriveID, "s5")}
		if !slices.Equal(result.ImportedVideoIDs, wantOrder) {
			t.Fatalf("imported IDs = %v, want %v", result.ImportedVideoIDs, wantOrder)
		}
	})

	t.Run("stage_transition_persists_during_long_download", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unlock := func() { releaseOnce.Do(func() { close(release) }) }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "slow-video-bytes")
		}))
		defer srv.Close()
		body := fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="k1",source_id="s1",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="k1",source_id="s1",title="Slow",media=dict(type="url",url=%q))
stop()
`, srv.URL+"/slow.mp4")
		c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) {
			cfg.DownloadConcurrency = 2
			cfg.ProgressSaveInterval = 10 * time.Second
		})
		done := make(chan struct{})
		var runErr error
		go func() { defer close(done); _, runErr = c.RunOnce(context.Background(), 1) }()
		t.Cleanup(func() { unlock(); <-done })
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for download")
		}
		if tasks, err := c.cfg.Catalog.LatestCrawlerTasks(context.Background()); err != nil || tasks[c.cfg.Driver.ID()].Stage != "import" {
			t.Fatalf("persisted stage = %q err=%v, want import", tasks[c.cfg.Driver.ID()].Stage, err)
		}
		unlock()
		<-done
		if runErr != nil {
			t.Fatalf("RunOnce: %v", runErr)
		}
	})

	t.Run("discovery_order_canonical_winner", func(t *testing.T) {
		firstStarted := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var releaseOnce sync.Once
		releaseA := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
		t.Cleanup(releaseA)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/a.mp4" {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseFirst:
				case <-r.Context().Done():
					return
				}
			} else {
				select {
				case <-firstStarted:
				case <-time.After(2 * time.Second):
				}
				time.AfterFunc(60*time.Millisecond, releaseA)
			}
			_, _ = io.WriteString(w, "identical-video-payload")
		}))
		defer srv.Close()

		body := fmt.Sprintf(`base = %q
c = read()
send(c, "page", items=[dict(discovery_key="kA", source_id="sA", locator=dict(id="a")), dict(discovery_key="kB", source_id="sB", locator=dict(id="b"))], next_cursor=None)
while True:
    c = read()
    if c["type"] == "stop":
        send(c, "stopped"); break
    cid = c["candidate"]["locator"]["id"]
    send(c, "item", discovery_key=c["candidate"]["discovery_key"], source_id=c["candidate"]["source_id"], title=("First" if cid=="a" else "Second"), media=dict(type="url", url=base+"/"+cid+".mp4"))
`, srv.URL)
		c := newRuntimeTestCrawler(t, body, ProtocolV3, func(cfg *CrawlerConfig) { cfg.DownloadConcurrency = 2 })
		res, err := c.RunOnce(context.Background(), 2)
		if err != nil || res.NewVideos != 1 || res.Duplicates != 1 {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		if v, err := c.cfg.Catalog.GetVideo(context.Background(), importVideoID(res.DriveID, "sA")); err != nil || v.Title != "First" {
			t.Fatalf("expected sA canonical, got %+v %v", v, err)
		}
		if _, err := c.cfg.Catalog.GetVideo(context.Background(), importVideoID(res.DriveID, "sB")); err == nil {
			t.Fatal("sB should be duplicate")
		}
	})
}

func hijackTruncated200(w http.ResponseWriter, totalLen int, etag, chunk string) {
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	hdr := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n", totalLen)
	if etag != "" {
		hdr += "ETag: " + etag + "\r\n"
	}
	_, _ = fmt.Fprintf(rw, "%s\r\n%s", hdr, chunk)
	_ = rw.Flush()
	_ = conn.Close()
}

func TestHTTPDownloadStallWatchdogAndRangeResume(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("0123456789abcdef", 64)

	t.Run("stall_watchdog_aborts_promptly", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100000")
			_, _ = io.WriteString(w, "initial-chunk")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		defer server.Close()
		dir := t.TempDir()
		c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: "stall", RootDir: dir}), DownloadTimeout: 10 * time.Second, DownloadStallTimeout: 120 * time.Millisecond})
		start := time.Now()
		_, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/stall.mp4"}, filepath.Join(dir, "stall.mp4.part"))
		if !errors.Is(err, errDownloadStalled) || time.Since(start) > 3*time.Second {
			t.Fatalf("stall err=%v elapsed=%v", err, time.Since(start))
		}
	})

	t.Run("multi_chunk_range_resume_with_if_range", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("ETag", `"v1"`)
			switch requests.Add(1) {
			case 1:
				hijackTruncated200(w, len(full), `"v1"`, full[:256])
			case 2:
				if r.Header.Get("Range") != "bytes=256-" || r.Header.Get("If-Range") != `"v1"` {
					t.Errorf("chunk 2 headers: Range=%q If-Range=%q", r.Header.Get("Range"), r.Header.Get("If-Range"))
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-511/%d", len(full)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, full[256:512])
			case 3:
				if r.Header.Get("Range") != "bytes=512-" {
					t.Errorf("chunk 3 Range=%q", r.Header.Get("Range"))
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
		if size, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath); err != nil || size != int64(len(full)) {
			t.Fatalf("size=%d err=%v", size, err)
		}
		if got, err := os.ReadFile(partPath); err != nil || string(got) != full {
			t.Fatalf("content mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("rejects_truncated_206_and_mutated_etag", func(t *testing.T) {
		for _, mode := range []string{"truncated", "mutated_etag"} {
			t.Run(mode, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Accept-Ranges", "bytes")
					switch requests.Add(1) {
					case 1:
						hijackTruncated200(w, len(full), `"v1"`, full[:256])
					case 2:
						if mode == "mutated_etag" {
							w.Header().Set("ETag", `"v2-changed"`)
							w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-%d/%d", len(full)-1, len(full)))
							w.WriteHeader(http.StatusPartialContent)
							_, _ = io.WriteString(w, full[256:])
							return
						}
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 256-511/%d", len(full)))
						w.WriteHeader(http.StatusPartialContent)
						_, _ = io.WriteString(w, full[256:512])
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()
				dir := t.TempDir()
				partPath := filepath.Join(dir, mode+".mp4.part")
				c := NewCrawler(CrawlerConfig{Driver: New(Config{ID: mode, RootDir: dir})})
				if _, err := c.downloadToPart(context.Background(), MediaRef{Type: "url", URL: server.URL + "/video.mp4"}, partPath); err == nil {
					t.Fatalf("%s download unexpectedly succeeded", mode)
				}
				if _, err := os.Stat(partPath); !os.IsNotExist(err) {
					t.Fatalf(".part file not cleaned up: %v", err)
				}
			})
		}
	})
}
