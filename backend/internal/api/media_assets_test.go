package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/subtitles"
)

func TestUploadVideoSavesHandlesCollisionsAndServesFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat := openTestCatalog(t)
	for _, label := range []string{"奶子", "自定义上传"} {
		if _, err := cat.CreateTagAndClassify(ctx, label, "user"); err != nil {
			t.Fatal(err)
		}
	}

	var queued *catalog.Video
	srv := &Server{
		Catalog:         cat,
		LocalDir:        t.TempDir(),
		OnVideoUploaded: func(v *catalog.Video) { queued = v },
	}

	// Explicit title + tags + preview queuing.
	rr := doHandler(srv.handleUploadVideo, multipartUploadRequest(t, map[string]string{
		"title": "用户上传标题",
		"tags":  "奶子,自定义上传",
	}, "clip.mp4", "video-bytes"))
	if rr.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", rr.Code, rr.Body.String())
	}
	dto := mustDecode[VideoDTO](t, rr)
	got, err := cat.GetVideo(ctx, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DriveID != localUploadDriveID || got.Title != "用户上传标题" || got.Author != "" ||
		got.FileID != "用户上传标题.mp4" || got.PreviewStatus != "pending" ||
		!slices.Contains(got.Tags, "奶子") || !slices.Contains(got.Tags, "自定义上传") ||
		queued == nil || queued.ID != got.ID {
		t.Fatalf("uploaded video = %+v queued=%+v", got, queued)
	}
	if data, err := os.ReadFile(filepath.Join(srv.localUploadDir(), got.FileID)); err != nil || string(data) != "video-bytes" {
		t.Fatalf("uploaded file = %q err=%v", data, err)
	}

	// Serving uploaded file via /p/upload/{videoID}.
	serveRR := doHandler(srv.handleUploadedVideo, requestWithRouteParam(http.MethodGet, "/p/upload/"+got.ID, "videoID", got.ID, nil))
	if serveRR.Code != http.StatusOK || serveRR.Body.String() != "video-bytes" {
		t.Fatalf("serve upload = %d %q", serveRR.Code, serveRR.Body.String())
	}

	// Collision adds stable suffix and updates title.
	rr2 := doHandler(srv.handleUploadVideo, multipartUploadRequest(t, map[string]string{"title": "用户上传标题"}, "clip.mp4", "video-2"))
	if rr2.Code != http.StatusCreated {
		t.Fatalf("collision upload = %d %s", rr2.Code, rr2.Body.String())
	}
	got2, err := cat.GetVideo(ctx, mustDecode[VideoDTO](t, rr2).ID)
	if err != nil || !strings.HasPrefix(got2.FileID, "用户上传标题-") || got2.Title != strings.TrimSuffix(got2.FileID, ".mp4") {
		t.Fatalf("collision video = %+v err=%v", got2, err)
	}

	// Blank title falls back to original file name without extension.
	rr3 := doHandler(srv.handleUploadVideo, multipartUploadRequest(t, map[string]string{"title": "  "}, "holiday.clip.final.mp4", "video-3"))
	if rr3.Code != http.StatusCreated {
		t.Fatalf("blank title upload = %d %s", rr3.Code, rr3.Body.String())
	}
	got3, err := cat.GetVideo(ctx, mustDecode[VideoDTO](t, rr3).ID)
	if err != nil || got3.Title != "holiday.clip.final" || got3.FileID != "holiday.clip.final.mp4" {
		t.Fatalf("blank title video = %+v err=%v", got3, err)
	}
}

func TestUploadVideoRejectsUnsafeTitleAndInvalidTags(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	if _, err := cat.EnsureCrawlerTag(context.Background(), "爬虫来源"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Catalog: cat, LocalDir: t.TempDir()}
	for name, fields := range map[string]map[string]string{
		"unsafe title":    {"title": "bad/title"},
		"unsupported tag": {"tags": "不存在"},
		"generated tag":   {"tags": "爬虫来源"},
	} {
		t.Run(name, func(t *testing.T) {
			rr := doHandler(srv.handleUploadVideo, multipartUploadRequest(t, fields, "clip.mp4", "bytes"))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestHandleStreamDecodesEscapedWildcardFileID(t *testing.T) {
	t.Parallel()
	local := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(local, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	drv := &apiStreamFakeDrive{localPath: local}
	reg := proxy.NewRegistry()
	reg.Set("drive-1", drv)
	router := chi.NewRouter()
	router.Get("/p/stream/{driveID}/*", (&Server{Proxy: proxy.New(reg)}).handleStream)

	rr := doReq(router, http.MethodGet, "/p/stream/drive-1/fid%2Fwith%20space", "")
	if rr.Code != http.StatusOK || drv.fileID != "fid/with space" {
		t.Fatalf("stream = %d fileID=%q", rr.Code, drv.fileID)
	}
}

func TestHandlePreviewServesLocalFileCacheHeadersAndSwitch(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	localDir := filepath.Join(t.TempDir(), "previews")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localPreview := filepath.Join(localDir, "video-1.mp4")
	if err := os.WriteFile(localPreview, []byte("local teaser"), 0o644); err != nil {
		t.Fatal(err)
	}
	rev := time.UnixMilli(1778863000123)
	seedVideo(t, cat, &catalog.Video{
		ID: "video-1", PreviewStatus: "ready", PreviewFileID: "remote-preview-file",
		PreviewLocal: localPreview, PreviewUpdatedAt: rev,
	})

	// Also verify restored absolute preview path works when LocalDir is configured relatively.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relDir, err := filepath.Rel(wd, localDir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Catalog: cat, LocalDir: relDir, Proxy: proxy.New(proxy.NewRegistry())}

	for _, tc := range []struct {
		target string
		wantCC string
	}{
		{"/p/preview/video-1", "no-store"},
		{"/p/preview/video-1?v=1778863000123", "private, max-age=31536000, immutable"},
		{"/p/preview/video-1?v=stale", "no-store"},
	} {
		rr := doHandler(srv.handlePreview, requestWithRouteParam(http.MethodGet, tc.target, "videoID", "video-1", nil))
		if rr.Code != http.StatusOK || rr.Body.String() != "local teaser" || rr.Header().Get("Cache-Control") != tc.wantCC {
			t.Fatalf("%s: status=%d cc=%q body=%q", tc.target, rr.Code, rr.Header().Get("Cache-Control"), rr.Body.String())
		}
	}

	srv.PreviewEnabled = func() bool { return false }
	if rr := doHandler(srv.handlePreview, requestWithRouteParam(http.MethodGet, "/p/preview/video-1", "videoID", "video-1", nil)); rr.Code != http.StatusNotFound {
		t.Fatalf("disabled preview = %d, want 404", rr.Code)
	}
}

func TestHandleThumbHashedPathCachingAndShortsBackground(t *testing.T) {
	t.Parallel()
	localDir := t.TempDir()
	longID := "localstorage-" + strings.Repeat("x", 240)
	longPath := mediaasset.ThumbnailPath(localDir, longID)
	if err := os.MkdirAll(filepath.Dir(longPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(longPath, []byte("thumb-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &Server{LocalDir: localDir, Proxy: proxy.New(proxy.NewRegistry())}
	rr := doHandler(srv.handleThumb, requestWithRouteParam(http.MethodGet, "/p/thumb/"+longID, "videoID", longID, nil))
	if rr.Code != http.StatusOK || rr.Body.String() != "thumb-bytes" || rr.Header().Get("Cache-Control") != "private, max-age=86400" {
		t.Fatalf("unversioned thumb = %d cc=%q", rr.Code, rr.Header().Get("Cache-Control"))
	}
	vRR := doHandler(srv.handleThumb, requestWithRouteParam(http.MethodGet, "/p/thumb/"+longID+"?v=123", "videoID", longID, nil))
	if vRR.Code != http.StatusOK || vRR.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" {
		t.Fatalf("versioned thumb = %d cc=%q", vRR.Code, vRR.Header().Get("Cache-Control"))
	}

	// Preblurred shorts background variant is generated on demand and cached.
	thumbPath := mediaasset.ThumbnailPath(localDir, "video-1")
	frame := image.NewRGBA(image.Rect(0, 0, 480, 270))
	for y := 0; y < 270; y++ {
		for x := 0; x < 480; x++ {
			frame.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x + y), A: 255})
		}
	}
	f, err := os.Create(thumbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, frame, &jpeg.Options{Quality: 80}); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	bgRR := doHandler(srv.handleThumb, requestWithRouteParam(http.MethodGet, "/p/thumb/video-1?variant=shorts-bg", "videoID", "video-1", nil))
	if bgRR.Code != http.StatusOK {
		t.Fatalf("shorts-bg = %d %s", bgRR.Code, bgRR.Body.String())
	}
	decoded, err := jpeg.Decode(bytes.NewReader(bgRR.Body.Bytes()))
	if err != nil || max(decoded.Bounds().Dx(), decoded.Bounds().Dy()) > 96 {
		t.Fatalf("shorts-bg image = %v err=%v", decoded, err)
	}
	if _, err := os.Stat(mediaasset.ShortsBackgroundPath(localDir, "video-1")); err != nil {
		t.Fatalf("shorts-bg cache file missing: %v", err)
	}
}

func TestHandleVideoSubtitlesFiltersAndCachesResults(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	const contentHash = "0123456789abcdef0123456789abcdef01234567"
	seedVideo(t, cat, &catalog.Video{
		ID: "video-1", DriveID: "unmounted-drive", FileID: "file-1",
		FileName: "movie HND-970.mp4", ContentHash: contentHash, DurationSeconds: 257,
	})

	now := time.Unix(1000, 0)
	client := &apiFakeSubtitleClient{subtitles: []subtitles.Subtitle{
		{Name: "简体中文", Ext: "srt", Language: "zh-CN", URL: "https://subtitle.example/movie.srt", SourceLabel: "inner"},
		{Name: "繁体中文", Ext: "ssa", Language: "zh-TW", URL: "https://subtitle.example/movie.ssa", SourceLabel: "online"},
		{Name: "PGS", Ext: "sup", Language: "ja", URL: "https://subtitle.example/movie.sup"},
		{Name: "empty-url", Ext: "srt", Language: "en"},
	}}
	srv := &Server{Catalog: cat, SubtitleClient: client, subtitleCacheNow: func() time.Time { return now }}
	router := chi.NewRouter()
	router.Get("/api/video/{id}/subtitles", srv.handleVideoSubtitles)

	rr := doReq(router, http.MethodGet, "/api/video/video-1/subtitles", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("subtitles = %d %s", rr.Code, rr.Body.String())
	}
	if req := client.subtitleReq; req.FileID != "file-1" || req.ContentHash != contentHash ||
		req.DurationSeconds != 257 || !reflect.DeepEqual(req.LookupNames, []string{"HND-970"}) {
		t.Fatalf("subtitle request = %+v", req)
	}
	got := mustDecode[[]SubtitleDTO](t, rr)
	if len(got) != 2 || got[0].URL != "/p/subtitle/video-1/0" || got[0].Type != "srt" ||
		got[1].URL != "/p/subtitle/video-1/1" || got[1].Type != "ass" {
		t.Fatalf("subtitles = %+v", got)
	}

	// Positive cache hit avoids second upstream call until TTL expires.
	_ = doReq(router, http.MethodGet, "/api/video/video-1/subtitles", "")
	if client.subtitleCalls != 1 {
		t.Fatalf("positive calls = %d, want 1", client.subtitleCalls)
	}
	now = now.Add(5*time.Minute + time.Second)
	_ = doReq(router, http.MethodGet, "/api/video/video-1/subtitles", "")
	if client.subtitleCalls != 2 {
		t.Fatalf("expired positive calls = %d, want 2", client.subtitleCalls)
	}

	// Client errors become short-TTL cached empty results; nil client returns empty.
	errClient := &apiFakeSubtitleClient{subtitleErr: errors.New("upstream down")}
	srv.SubtitleClient = errClient
	errVid := &catalog.Video{ID: "video-err", DriveID: "d", FileID: "f", FileName: "m.mp4"}
	for range 2 {
		if subs, err := srv.loadVideoSubtitles(context.Background(), errVid); err != nil || len(subs) != 0 {
			t.Fatalf("error fallback = %+v err=%v", subs, err)
		}
	}
	if errClient.subtitleCalls != 1 {
		t.Fatalf("cached error calls = %d, want 1", errClient.subtitleCalls)
	}
	now = now.Add(time.Minute + time.Second)
	_, _ = srv.loadVideoSubtitles(context.Background(), errVid)
	if errClient.subtitleCalls != 2 {
		t.Fatalf("expired error calls = %d, want 2", errClient.subtitleCalls)
	}
	if subs, err := (&Server{}).loadVideoSubtitles(context.Background(), errVid); err != nil || len(subs) != 0 {
		t.Fatalf("nil client = %+v err=%v", subs, err)
	}
}

func TestFilterSupportedSubtitlesRankingAndAliases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		video catalog.Video
		want  string
	}{
		{catalog.Video{FileName: "prefix DASS-984.mp4", ID: "video-HND-970", Title: "SSIS-001"}, "DASS-984"},
		{catalog.Video{FileName: "ordinary.mp4", ID: "crawler-HND-970", Title: "SSIS-001"}, "HND-970"},
		{catalog.Video{FileName: "ordinary.mp4", ID: "opaque", Title: "title SSIS-001"}, "SSIS-001"},
	} {
		if got := subtitleLookupAliases(&tc.video); len(got) != 1 || got[0] != tc.want {
			t.Errorf("subtitleLookupAliases(%+v) = %v, want [%s]", tc.video, got, tc.want)
		}
	}

	idsOf := func(subs []subtitles.Subtitle) []string {
		out := make([]string, len(subs))
		for i, s := range subs {
			out[i] = s.ID
		}
		return out
	}

	withDur := filterSupportedSubtitles([]subtitles.Subtitle{
		{ID: "mismatch", Name: "中字", Ext: "srt", URL: "https://s/1.srt", DurationSeconds: 900},
		{ID: "unknown", Name: "unknown", Ext: "srt", Language: "zh-CN", URL: "https://s/2.srt"},
		{ID: "close", Name: "movie.chs", Ext: "srt", URL: "https://s/3.srt", DurationSeconds: 1010},
		{ID: "exact-en", Name: "English", Ext: "srt", Language: "en", URL: "https://s/4.srt", DurationSeconds: 1000},
		{ID: "exact-zh", Name: "Chinese", Ext: "srt", Language: "zh_TW", URL: "https://s/5.srt", DurationSeconds: 1000},
		{ID: "pgs", Name: "PGS", Ext: "sup", URL: "https://s/6.sup", DurationSeconds: 1000},
	}, 1000)
	if got, want := idsOf(withDur), []string{"exact-zh", "exact-en", "close", "unknown"}; !slices.Equal(got, want) {
		t.Fatalf("with duration = %v, want %v", got, want)
	}

	noDur := filterSupportedSubtitles([]subtitles.Subtitle{
		{ID: "en", Name: "English", Ext: "srt", Language: "en", URL: "https://s/1.srt"},
		{ID: "unknown", Name: "plain", Ext: "srt", URL: "https://s/2.srt"},
		{ID: "inferred", Name: "movie.zh-CN.srt", Ext: "srt", URL: "https://s/3.srt"},
		{ID: "explicit", Name: "Chinese", Ext: "srt", Language: "zh", URL: "https://s/4.srt"},
	}, 0)
	if got, want := idsOf(noDur), []string{"explicit", "inferred", "unknown", "en"}; !slices.Equal(got, want) {
		t.Fatalf("without duration = %v, want %v", got, want)
	}
}

func TestHandleSubtitleFileProxiesTranscodesAndRefreshesExpiredURL(t *testing.T) {
	t.Parallel()
	cat := openTestCatalog(t)
	seedVideo(t, cat, &catalog.Video{ID: "v1", FileName: "movie.mp4"})

	const subtitleText = "1\n00:00:00,000 --> 00:00:01,000\n中文字幕\n"
	gbBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(subtitleText))
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/expired.srt" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(gbBytes)
	}))
	defer upstream.Close()

	client := &apiFakeSubtitleClient{subtitleFunc: func(call int, _ subtitles.Request) ([]subtitles.Subtitle, error) {
		path := "/expired.srt"
		if call > 1 {
			path = "/fresh.srt"
		}
		return []subtitles.Subtitle{{ID: "stable", Ext: "srt", URL: upstream.URL + path}}, nil
	}}
	srv := &Server{Catalog: cat, SubtitleClient: client}
	if _, err := srv.loadVideoSubtitles(context.Background(), &catalog.Video{ID: "v1", DriveID: "drive", FileID: "v1", FileName: "movie.mp4"}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Get("/p/subtitle/{id}/{index}", srv.handleSubtitleFile)

	rr := doReq(router, http.MethodGet, "/p/subtitle/v1/0", "")
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/plain") || rr.Body.String() != subtitleText {
		t.Fatalf("subtitle proxy = %d ct=%q body=%q", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String())
	}
	if client.subtitleCalls != 2 {
		t.Fatalf("subtitle calls = %d, want prime + refresh", client.subtitleCalls)
	}
}

func TestNormalizeSubtitleUTF8(t *testing.T) {
	t.Parallel()
	const subtitle = "1\n00:00:00,000 --> 00:00:01,000\n中文字幕𠀀\n"
	const assText = "[Script Info]\r\nTitle: 中文\r\n[Events]\r\nDialogue: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,你好\r\n"
	gbkText := "1\n00:00:00,000 --> 00:00:01,000\n中文字幕\n"

	encodeUTF16 := func(s string, order binary.ByteOrder, bom bool) []byte {
		units := utf16.Encode([]rune(s))
		out := make([]byte, 0, len(units)*2+2)
		if bom {
			if order == binary.LittleEndian {
				out = append(out, 0xff, 0xfe)
			} else {
				out = append(out, 0xfe, 0xff)
			}
		}
		for _, u := range units {
			var b [2]byte
			order.PutUint16(b[:], u)
			out = append(out, b[:]...)
		}
		return out
	}

	gbk, _ := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(gbkText))
	gb18030, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(subtitle))
	assGB, _ := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(assText))

	validCases := []struct {
		name, contentType, want string
		data                    []byte
	}{
		{"UTF-8", "", subtitle, []byte(subtitle)},
		{"UTF-8 BOM", "", subtitle, append([]byte{0xef, 0xbb, 0xbf}, []byte(subtitle)...)},
		{"GBK", "", gbkText, gbk},
		{"GB18030", "", subtitle, gb18030},
		{"ASS CRLF GB18030", "", assText, assGB},
		{"UTF-16LE BOM", "", subtitle, encodeUTF16(subtitle, binary.LittleEndian, true)},
		{"UTF-16BE BOM", "", subtitle, encodeUTF16(subtitle, binary.BigEndian, true)},
		{"UTF-16LE header", "text/plain; charset=utf-16le", subtitle, encodeUTF16(subtitle, binary.LittleEndian, false)},
		{"UTF-16BE header", "text/plain; charset=UTF-16BE", subtitle, encodeUTF16(subtitle, binary.BigEndian, false)},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeSubtitleUTF8(tc.data, tc.contentType, maxSubtitleBytes)
			if err != nil || string(got) != tc.want || !utf8.Valid(got) {
				t.Fatalf("got=%q err=%v, want %q", got, err, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, contentType string
		data              []byte
	}{
		{"invalid multibyte", "", []byte{0x81, 0x30, 0x20, 0x30}},
		{"UTF-32LE", "", []byte{0xff, 0xfe, 0x00, 0x00, 0x61, 0x00, 0x00, 0x00}},
		{"UTF-16 odd bytes", "", []byte{0xff, 0xfe, 0x61}},
		{"UTF-16 unpaired surrogate", "", []byte{0xff, 0xfe, 0x00, 0xd8}},
		{"UTF-16 ambiguous", "text/plain; charset=utf-16", []byte{0x61, 0x00}},
		{"embedded NUL", "", []byte{'a', 0, 'b'}},
	} {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := normalizeSubtitleUTF8(tc.data, tc.contentType, maxSubtitleBytes); !errors.Is(err, errSubtitleEncoding) {
				t.Fatalf("err = %v, want errSubtitleEncoding", err)
			}
		})
	}

	// Checks size limit after UTF-8 expansion (GBK 4 bytes -> UTF-8 6 bytes > 5).
	smallGBK, _ := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("中文"))
	if _, err := normalizeSubtitleUTF8(smallGBK, "", 5); !errors.Is(err, errSubtitleTooLarge) {
		t.Fatalf("converted size err = %v, want errSubtitleTooLarge", err)
	}
}
