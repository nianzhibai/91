package yun139

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func testAuthorization(expires time.Time) string {
	return base64.StdEncoding.EncodeToString([]byte("user:13800000000:a|b|c|" + strconv.FormatInt(expires.UnixMilli(), 10)))
}

func reply(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
}

func testDriver(t *testing.T, handler http.HandlerFunc) *Driver {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/route" {
			reply(w, map[string]any{"routePolicyList": []map[string]string{{"modName": "personal", "httpsUrl": srv.URL + "/personal/"}}})
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	d := New(Config{ID: "mobile", Authorization: " Basic " + testAuthorization(time.Now().Add(30*24*time.Hour)) + " ", UploadTempDir: t.TempDir()})
	d.routeURL = srv.URL + "/route"
	if err := d.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

func assertNoUploadSpool(t *testing.T, d *Driver) {
	t.Helper()
	if entries, err := os.ReadDir(d.uploadTempDir); err != nil || len(entries) != 0 {
		t.Fatalf("upload spool leaked: %v, %v", entries, err)
	}
}

func TestSignatureAndListPagination(t *testing.T) {
	if got := signature([]byte(`{"parentFileId":"/","name":"移动网盘 !*'()~"}`), "2026-10-23 14:15:16", "a1B2c3D4e5F6g7H8"); got != "7602460040A974FB59F7505AAAF324FB" {
		t.Fatalf("signature = %s", got)
	}
	calls := 0
	d := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sign := strings.Split(r.Header.Get("Mcloud-Sign"), ",")
		if len(sign) != 3 || signature(body, sign[0], sign[1]) != sign[2] {
			t.Error("bad Mcloud-Sign")
		}
		calls++
		if calls == 1 {
			reply(w, map[string]any{"items": []map[string]any{{"fileId": "dir", "name": "电影", "type": "folder", "updatedAt": "2026-10-23T12:34:56.123+08:00"}}, "nextPageCursor": "page-2"})
		} else {
			reply(w, map[string]any{"items": []map[string]any{{"fileId": "video", "name": "电影.mp4", "type": "file", "size": 123, "thumbnailUrls": []map[string]string{{"url": "https://thumb.example/v"}}}}})
		}
	})
	entries, err := d.List(context.Background(), "")
	if err != nil || calls != 2 || len(entries) != 2 || !entries[0].IsDir || entries[1].Size != 123 || entries[1].ThumbnailURL == "" {
		t.Fatalf("List = %+v, calls=%d err=%v", entries, calls, err)
	}
	if got, err := d.Stat(context.Background(), "video"); err != nil || !reflect.DeepEqual(*got, entries[1]) {
		t.Fatalf("Stat = %+v, %v", got, err)
	}

	// Repeated cursor rejects incomplete listing without caching partial entries.
	dLoop := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"items": []map[string]string{{"fileId": "f", "name": "v.mp4"}}, "nextPageCursor": "same"})
	})
	if got, err := dLoop.List(context.Background(), "/"); err == nil || got != nil {
		t.Fatalf("loop List = %+v, %v", got, err)
	}
	if _, err := dLoop.Stat(context.Background(), "f"); !errors.Is(err, drives.ErrNotSupported) {
		t.Fatal("cached partial listing")
	}
}

func TestStreamURLAndMutations(t *testing.T) {
	ctx := context.Background()
	for _, cdn := range []bool{true, false} {
		d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]any{"url": "https://origin.example/f", "cdnUrl": "https://cdn.example/f", "cdnSwitch": cdn})
		})
		link, err := d.StreamURL(ctx, "file")
		want := "https://origin.example/"
		if cdn {
			want = "https://cdn.example/"
		}
		if err != nil || !strings.HasPrefix(link.URL, want) || len(link.Headers) != 0 || !link.ClientRedirectSafe {
			t.Fatalf("cdn=%v link=%+v err=%v", cdn, link, err)
		}
	}
	if _, err := testDriver(t, func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]string{"url": "javascript:bad"}) }).StreamURL(ctx, "file"); err == nil {
		t.Fatal("accepted javascript URL")
	}

	var ops []string
	d := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		ops = append(ops, r.URL.Path)
		switch r.URL.Path {
		case "/personal/file/list":
			if body["parentFileId"] == "/" {
				reply(w, map[string]any{"items": []map[string]string{{"fileId": "existing", "name": "视频", "type": "folder"}}})
			} else {
				reply(w, map[string]any{"items": []any{}})
			}
		case "/personal/file/create":
			reply(w, map[string]string{"fileId": "created"})
		default:
			reply(w, nil)
		}
	})
	if _, err := d.EnsureDir(ctx, "a/../escape"); err == nil || len(ops) != 0 {
		t.Fatalf("traversal err=%v ops=%v", err, ops)
	}
	if got, err := d.EnsureDir(ctx, "/视频/新建"); err != nil || got != "created" || d.Rename(ctx, got, "r") != nil || d.Remove(ctx, got) != nil || d.Remove(ctx, "/") == nil {
		t.Fatalf("mutations failed: got=%q err=%v", got, err)
	}
}

func TestAuthRefreshSerializationAndValidation(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{"", "not-base64", testAuthorization(time.Now().Add(-time.Hour))} {
		var pe *drives.ProviderError
		if err := New(Config{Authorization: raw}).Init(ctx); !errors.As(err, &pe) || pe.Kind != drives.ProviderErrorAuth {
			t.Fatalf("Init(%q) = %v", raw, err)
		}
	}
	var refreshes, updates atomic.Int32
	renewed := testAuthorization(time.Now().Add(60 * 24 * time.Hour))
	_, _, renewedToken, _, _ := parseAuthorization(renewed)
	failRefresh := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failRefresh {
			_, _ = io.WriteString(w, `<root><return>1</return></root>`)
			return
		}
		refreshes.Add(1)
		var body struct {
			Account string `xml:"account"`
			Client  string `xml:"clienttype"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&body); err != nil || body.Account != "13800000000" || body.Client != "656" {
			t.Errorf("refresh body = %+v, %v", body, err)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, "<root><return>0</return><token>%s</token></root>", renewedToken)
	}))
	defer srv.Close()
	d := New(Config{Authorization: testAuthorization(time.Now().Add(24 * time.Hour)), OnAuthorizationUpdate: func(string) { updates.Add(1) }})
	d.refreshURL = srv.URL
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, _, err := d.ensureAuthorization(ctx); err != nil || got != renewed {
				t.Errorf("ensureAuthorization = %v", err)
			}
		})
	}
	wg.Wait()
	if refreshes.Load() != 1 || updates.Load() != 1 {
		t.Fatalf("refreshes=%d updates=%d", refreshes.Load(), updates.Load())
	}
	failRefresh = true
	orig := testAuthorization(time.Now().Add(time.Hour))
	dBad := New(Config{Authorization: orig})
	dBad.refreshURL = srv.URL
	if _, _, err := dBad.ensureAuthorization(ctx); err == nil || dBad.authorization != orig {
		t.Fatalf("failed refresh err=%v", err)
	}
}

func TestProviderErrorsAndCancellation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		kind   drives.ProviderErrorKind
	}{
		{401, "", drives.ProviderErrorAuth},
		{503, "", drives.ProviderErrorUnavailable},
		{200, `{"success":false,"code":"401","message":"expired"}`, drives.ProviderErrorAuth},
		{200, `{"success":false,"code":"not-found","message":"missing"}`, drives.ProviderErrorOther},
	} {
		d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		var pe *drives.ProviderError
		if _, err := d.List(ctx, "/"); !errors.As(err, &pe) || pe.Kind != tc.kind {
			t.Errorf("status=%d err=%v, want %s", tc.status, err, tc.kind)
		}
	}
	d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Retry-After", "7"); w.WriteHeader(429) })
	if _, err := d.List(ctx, "/"); err == nil {
		t.Fatal("expected 429")
	} else if wait, ok := drives.RateLimitRetryAfter(err); !ok || wait != 7*time.Second {
		t.Fatalf("429 = %s, %v", wait, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.List(cctx, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
}

func TestPlaybackSourcesAndProxyCache(t *testing.T) {
	ctx := context.Background()
	previewCalls, downloadCalls := 0, 0
	d := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/personal/videoPreview/getPreviewInfo" {
			previewCalls++
			reply(w, map[string]any{"fileId": "file", "previewInfo": map[string]string{"status": "Finished", "url": "https://hls.example/p.m3u8?s=" + strings.Repeat("x", previewCalls)}})
			return
		}
		downloadCalls++
		reply(w, map[string]string{"url": "https://original.example/video.ts"})
	})
	reg := proxy.NewRegistry()
	reg.Set(d.ID(), d)
	resolver := proxy.New(reg)
	links, err1 := resolver.PlaybackSources(ctx, d.ID(), "file", "", false)
	_, err2 := resolver.PlaybackSources(ctx, d.ID(), "file", "", false)
	refreshed, err3 := resolver.PlaybackSources(ctx, d.ID(), "file", "", true)
	orig, err4 := d.StreamURL(ctx, "file")
	if err1 != nil || len(links) != 1 || !links[0].Link.ClientRedirectSafe || err2 != nil || err3 != nil ||
		refreshed[0].Link.URL == links[0].Link.URL || previewCalls != 2 || err4 != nil || orig.URL != "https://original.example/video.ts" || downloadCalls != 1 {
		t.Fatalf("playback links=%+v ref=%+v orig=%+v calls=%d/%d errs=%v/%v/%v/%v", links, refreshed, orig, previewCalls, downloadCalls, err1, err2, err3, err4)
	}
}

func TestPlaybackStatusesAndUnsafePreviewRejection(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ status, want string }{{"Running", "processing"}, {"Failed", "unavailable"}} {
		d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]any{"fileId": "file", "previewInfo": map[string]string{"status": tc.status}})
		})
		if got, err := d.PlaybackSources(ctx, "file"); err != nil || got[0].Link != nil || got[0].Status != tc.want {
			t.Errorf("status=%s got=%+v err=%v", tc.status, got, err)
		}
	}
	for _, tc := range []struct{ fileID, url string }{
		{"other", "https://hls.example/video.m3u8"},
		{"file", "https://account-secret@hls.example/video.m3u8"},
	} {
		d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]any{"fileId": tc.fileID, "previewInfo": map[string]string{"status": "Finished", "url": tc.url}})
		})
		if links, err := d.PlaybackSources(ctx, "file"); err == nil || links != nil || strings.Contains(err.Error(), "account-secret") {
			t.Errorf("unsafe preview %+v: %+v, %v", tc, links, err)
		}
	}
}

func TestGenerationSourceCachingAndPending(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	pending := false
	d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if pending {
			reply(w, map[string]any{"fileId": "pending", "previewInfo": map[string]string{"status": "Running"}})
		} else {
			reply(w, map[string]any{"fileId": "file", "previewInfo": map[string]string{"status": "Finished", "url": "https://hls.example/v.m3u8?s=" + strings.Repeat("x", int(n))}})
		}
	})
	first, err1 := d.GenerationSource(ctx, "file", false)
	_, err2 := d.GenerationSource(ctx, "file", false)
	fresh, err3 := d.GenerationSource(ctx, "file", true)
	if err1 != nil || first.Protocol != "hls" || first.Relay == nil || err2 != nil || err3 != nil || fresh.Link.URL == first.Link.URL || calls.Load() != 2 {
		t.Fatalf("gen first=%+v fresh=%+v calls=%d errs=%v/%v/%v", first, fresh, calls.Load(), err1, err2, err3)
	}
	pending = true
	calls.Store(0)
	for range 2 {
		if _, err := d.GenerationSource(ctx, "pending", false); !errors.Is(err, drives.ErrGenerationStreamUnavailable) {
			t.Fatalf("pending = %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("pending repolled: %d", calls.Load())
	}
}

func TestUploadBatchedPartsAndCompletion(t *testing.T) {
	data := strings.Repeat("abcde", 41)
	sum := sha256.Sum256([]byte(data))
	digest := hex.EncodeToString(sum[:])
	var batches []int
	var uploaded strings.Builder
	completed := false
	d := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/upload/") {
			if r.Header.Get("Authorization") != "" || r.Header.Get("Mcloud-Sign") != "" {
				t.Error("upload leaked credentials")
			}
			chunk, _ := io.ReadAll(r.Body)
			uploaded.Write(chunk)
			w.WriteHeader(http.StatusOK)
			return
		}
		var body struct {
			Hash  string       `json:"contentHash"`
			Parts []uploadPart `json:"partInfos"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/personal/file/create", "/personal/file/getUploadUrl":
			batches = append(batches, len(body.Parts))
			urls := make([]uploadURL, 0, len(body.Parts))
			for i := len(body.Parts) - 1; i >= 0; i-- {
				p := body.Parts[i]
				urls = append(urls, uploadURL{Number: p.Number, URL: "http://" + r.Host + fmt.Sprintf("/upload/%d", p.Number)})
			}
			reply(w, map[string]any{"fileId": "new-file", "fileName": "video.mp4", "uploadId": "u1", "partInfos": urls})
		case "/personal/file/complete":
			if uploaded.String() != data || body.Hash != digest {
				t.Error("complete mismatch")
			}
			completed = true
			reply(w, nil)
		}
	})
	d.partSize = 2
	if got, err := d.Upload(context.Background(), "target", "video.mp4", strings.NewReader(data), int64(len(data))); err != nil || got != "new-file" || !completed || !reflect.DeepEqual(batches, []int{100, 3}) {
		t.Fatalf("upload got=%q completed=%v batches=%v err=%v", got, completed, batches, err)
	}
	assertNoUploadSpool(t, d)
}

func TestUploadFastPathsAndInputValidation(t *testing.T) {
	ctx := context.Background()
	for _, field := range []string{"exist", "rapidUpload"} {
		calls := 0
		d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) {
			calls++
			reply(w, map[string]any{"fileId": "existing", "fileName": "video (1).mp4", field: true})
		})
		if id, err := d.Upload(ctx, "", "video.mp4", strings.NewReader("data"), 4); err != nil || id != "existing" || calls != 1 {
			t.Fatalf("%s id=%q calls=%d err=%v", field, id, calls, err)
		}
		assertNoUploadSpool(t, d)
	}
	remoteCalls := 0
	d := testDriver(t, func(w http.ResponseWriter, _ *http.Request) { remoteCalls++; w.WriteHeader(500) })
	if _, err := d.Upload(ctx, "", "v.mp4", strings.NewReader("data"), 5); err == nil {
		t.Fatal("accepted mismatched size")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.Upload(cctx, "", "v.mp4", strings.NewReader("data"), 4); !errors.Is(err, context.Canceled) || remoteCalls != 0 {
		t.Fatalf("cancel err=%v calls=%d", err, remoteCalls)
	}
	assertNoUploadSpool(t, d)
}

func TestUploadRetriesAndIncompleteFailureGuards(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	d := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/personal/file/create":
			reply(w, map[string]any{"fileId": "f1", "uploadId": "s1", "partInfos": []uploadURL{{Number: 1, URL: "http://" + r.Host + "/upload"}}})
		case "/upload":
			attempts++
			if b, _ := io.ReadAll(r.Body); string(b) != "complete part" {
				t.Errorf("retry body = %q", b)
			}
			if attempts == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusOK)
			}
		case "/personal/file/complete":
			reply(w, nil)
		}
	})
	if _, err := d.Upload(ctx, "", "v.mp4", strings.NewReader("complete part"), 13); err != nil || attempts != 2 {
		t.Fatalf("retry attempts=%d err=%v", attempts, err)
	}
	assertNoUploadSpool(t, d)

	for _, mode := range []string{"missing", "failed-put"} {
		completes := 0
		d2 := testDriver(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/personal/file/create":
				urls := []uploadURL{{Number: 1, URL: "http://" + r.Host + "/u/1"}, {Number: 2, URL: "http://" + r.Host + "/u/2"}}
				if mode == "missing" {
					urls = urls[:1]
				}
				reply(w, map[string]any{"fileId": "bad", "uploadId": "s", "partInfos": urls})
			case "/u/1", "/u/2":
				w.WriteHeader(http.StatusBadRequest)
			case "/personal/file/complete":
				completes++
			}
		})
		d2.partSize = 2
		if id, err := d2.Upload(ctx, "", "v.mp4", strings.NewReader("abcd"), 4); err == nil || id != "" || completes != 0 {
			t.Fatalf("%s id=%q completes=%d err=%v", mode, id, completes, err)
		}
		assertNoUploadSpool(t, d2)
	}
}
