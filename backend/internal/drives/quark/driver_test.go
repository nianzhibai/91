package quark

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func testDriverForServer(baseURL string, client *http.Client, tempDir string) *Driver {
	d := New(Config{ID: "quark-test", Cookie: "__pus=initial; __puus=initial", UploadTempDir: tempDir})
	d.apiBase = strings.TrimRight(baseURL, "/") + "/1/clouddrive"
	d.playbackAPI = d.apiBase
	if client != nil {
		d.client.SetTransport(client.Transport)
		d.uploadClient = newQuarkUploadHTTPClient(client)
	}
	return d
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestRequestErrorsAndRateLimit(t *testing.T) {
	for _, tc := range []struct {
		body, retryAfter, want string
		status                 int
		wantRate               time.Duration
	}{
		{"upstream exploded", "", "http=500", 500, 0},
		{`{"status":200,"code":32001,"message":"login expired"}`, "", "login expired", 200, 0},
		{`{"status":429,"code":429,"message":"slow down"}`, "7", "slow down", 429, 7 * time.Second},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.retryAfter != "" {
				w.Header().Set("Retry-After", tc.retryAfter)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		err := testDriverForServer(srv.URL, srv.Client(), t.TempDir()).Init(context.Background())
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("status=%d err=%v, want %q", tc.status, err, tc.want)
		}
		if tc.wantRate > 0 {
			if wait, ok := drives.RateLimitRetryAfter(err); !ok || wait != tc.wantRate {
				t.Fatalf("rate = %s, %v", wait, ok)
			}
		}
	}
}

func TestRequestSerializesCookieRotation(t *testing.T) {
	var active, maxActive, seq, cbCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if cur := active.Add(1); cur > maxActive.Load() {
			maxActive.Store(cur)
		}
		defer active.Add(-1)
		n := strconv.Itoa(int(seq.Add(1)))
		time.Sleep(3 * time.Millisecond)
		http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "pus-" + n})
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus-" + n})
		writeJSON(w, `{"status":200,"code":0}`)
	}))
	defer srv.Close()

	d := testDriverForServer(srv.URL, srv.Client(), t.TempDir())
	d.cookie = "other=keep; __pus=old; __puus=old"
	d.onCookieUpdate = func(string) { cbCount.Add(1) }
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { _ = d.Init(context.Background()) })
	}
	wg.Wait()
	got := d.cookieSnapshot()
	if maxActive.Load() != 1 || cbCount.Load() != 6 || !strings.Contains(got, "other=keep") || !strings.Contains(got, "__pus=pus-6") || !strings.Contains(got, "__puus=puus-6") {
		t.Fatalf("maxActive=%d cb=%d cookie=%q", maxActive.Load(), cbCount.Load(), got)
	}
}

func TestPlaybackAndOriginalStream(t *testing.T) {
	failPlay := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v2/play") {
			if failPlay {
				http.Error(w, "unavailable", 503)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "rotated"})
			writeJSON(w, `{"code":0,"data":{"video_list":[{"resolution":"low","trans_status":"transcoding"},{"resolution":"super","trans_status":"raw","video_info":{"url":"https://video-play-c-zb-cf.pds.quark.cn/raw?Expires=4102444800"}},{"resolution":"high","trans_status":"success","video_info":{"file_format":"m3u8","url":"https://video-play-h-zb.drive.quark.cn/high?t=s","width":540,"height":960,"bitrate":1199.75}}]}}`)
			return
		}
		writeJSON(w, `{"status":200,"code":0,"data":[{"download_url":"https://download.example/original.mp4"}]}`)
	}))
	defer srv.Close()

	ctx := context.Background()
	d := testDriverForServer(srv.URL, srv.Client(), t.TempDir())
	sources, err := d.PlaybackSources(ctx, "file")
	if err != nil || len(sources) != 2 || sources[0].ID != "cloud-high" || sources[0].Relay == nil || sources[0].Link.Headers.Get("Cookie") != "" || sources[0].Link.ClientRedirectSafe || sources[1].Status != "processing" {
		t.Fatalf("PlaybackSources = %+v, err=%v", sources, err)
	}
	req, _ := http.NewRequest("GET", sources[0].Link.URL, nil)
	sources[0].Relay.Authorize(req)
	got1 := req.Header.Get("Cookie")
	d.applyResponseCookies([]*http.Cookie{{Name: "__puus", Value: "newest"}})
	sources[0].Relay.Authorize(req)
	if !strings.Contains(got1, "__puus=rotated") || !strings.Contains(req.Header.Get("Cookie"), "__puus=newest") {
		t.Fatalf("cookies = %q -> %q", got1, req.Header.Get("Cookie"))
	}
	if orig, err := d.OriginalPlaybackURL(ctx, "file"); err != nil || orig.URLSource != "quark-raw" || orig.Headers.Get("Cookie") == "" {
		t.Fatalf("OriginalPlaybackURL = %+v, %v", orig, err)
	}
	dl, err := d.StreamURL(ctx, "file")
	if err != nil || dl.ClientRedirectSafe || dl.URLSource != "quark-download" || dl.Headers.Get("Cookie") == "" {
		t.Fatalf("StreamURL = %+v, %v", dl, err)
	}
	failPlay = true
	if fb, err := d.OriginalPlaybackURL(ctx, "file"); err != nil || fb.URL != dl.URL {
		t.Fatalf("fallback = %+v, %v", fb, err)
	}
}

func TestPlaybackValidationAndStat(t *testing.T) {
	d := New(Config{})
	for _, raw := range []string{"http://video-play-h-zb.drive.quark.cn/a", "https://video-play-h-zb.drive.quark.cn.evil.test/a", "https://secret@video-play-h-zb.drive.quark.cn/a", "https://127.0.0.1/a"} {
		if _, err := d.playbackLink(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fid") == "gone" {
			writeJSON(w, `{"code":0,"data":{"fid":"gone","status":0}}`)
			return
		}
		writeJSON(w, `{"code":0,"data":{"fid":"file","pdir_fid":"parent","file_name":"A&amp;B.mp4","file":true,"status":1,"size":123}}`)
	}))
	defer srv.Close()
	d = testDriverForServer(srv.URL, srv.Client(), t.TempDir())
	if f, err := d.Stat(context.Background(), "file"); err != nil || f.Name != "A&B.mp4" || f.ParentID != "parent" {
		t.Fatalf("Stat = %+v, %v", f, err)
	}
	if _, err := d.Stat(context.Background(), "gone"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted Stat = %v", err)
	}
}

func TestGenerationSourceCachingRefreshAndErrors(t *testing.T) {
	var calls atomic.Int32
	mode := "ready"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "limited":
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(429)
		case "pending":
			writeJSON(w, `{"code":0,"data":{"video_list":[{"resolution":"high","trans_status":"waiting"}]}}`)
		default:
			n := calls.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: fmt.Sprint(n)})
			fmt.Fprintf(w, `{"code":0,"data":{"video_list":[{"resolution":"high","trans_status":"success","video_info":{"file_format":"m3u8","url":"https://video-play-h-zb.drive.quark.cn/v?sign=%d"}}]}}`, n)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	d := testDriverForServer(srv.URL, srv.Client(), t.TempDir())
	first, err := d.GenerationSource(ctx, "file", false)
	if err != nil || !strings.Contains(first.Link.URL, "sign=1") || first.Relay == nil {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if _, err := d.GenerationSource(ctx, "file", false); err != nil || calls.Load() != 1 {
		t.Fatalf("cache calls=%d err=%v", calls.Load(), err)
	}
	if fresh, err := d.GenerationSource(ctx, "file", true); err != nil || fresh.Link.URL == first.Link.URL || calls.Load() != 2 || len(fresh.RefreshStatuses) != 2 || fresh.RefreshStatuses[1] != 412 {
		t.Fatalf("fresh = %+v calls=%d err=%v", fresh, calls.Load(), err)
	}
	req, _ := http.NewRequest("GET", first.Link.URL, nil)
	first.Relay.Authorize(req)
	if !strings.Contains(req.Header.Get("Cookie"), "__puus=2") {
		t.Fatal("cached source retained old cookie")
	}
	mode = "pending"
	if _, err := d.GenerationSource(ctx, "p", false); !errors.Is(err, drives.ErrGenerationStreamUnavailable) {
		t.Fatalf("pending = %v", err)
	}
	mode = "limited"
	if _, err := d.GenerationSource(ctx, "l", false); err == nil {
		t.Fatal("expected 429")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok {
		t.Fatalf("lost 429: %v", err)
	}
}

func TestUploadRapidUpload(t *testing.T) {
	payload := []byte("rapid-upload-body")
	tempDir := t.TempDir()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/1/clouddrive/file/upload/pre" {
			writeJSON(w, `{"status":200,"code":0,"data":{"task_id":"t1","fid":"pre"},"metadata":{"part_size":4}}`)
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		m, s := md5.Sum(payload), sha1.Sum(payload)
		if b["md5"] != hex.EncodeToString(m[:]) || b["sha1"] != hex.EncodeToString(s[:]) {
			t.Errorf("hash body = %v", b)
		}
		writeJSON(w, `{"status":200,"code":0,"data":{"finish":true,"fid":"rapid-fid"}}`)
	}))
	defer srv.Close()

	d := testDriverForServer(srv.URL, srv.Client(), tempDir)
	res, err := d.UploadAndReportHash(context.Background(), "p", "movie.mp4", bytes.NewBuffer(payload), int64(len(payload)))
	wantSHA1 := sha1.Sum(payload)
	if err != nil || res.FileID != "rapid-fid" || res.Hash != hex.EncodeToString(wantSHA1[:]) || len(paths) != 2 {
		t.Fatalf("rapid = %+v paths=%v err=%v", res, paths, err)
	}
	if entries, err := os.ReadDir(tempDir); err != nil || len(entries) != 0 {
		t.Fatalf("leaked temp files: %v %v", entries, err)
	}
}

func TestUploadValidationAndTransportSecurity(t *testing.T) {
	var calls, targetHit atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		if r.URL.Path == "/target" {
			targetHit.Add(1)
			return
		}
		calls.Add(1)
	}))
	defer srv.Close()
	if _, err := testDriverForServer(srv.URL, srv.Client(), t.TempDir()).Upload(context.Background(), "p", "m.mp4", strings.NewReader("short"), 20); err == nil || calls.Load() != 0 {
		t.Fatalf("mismatch err=%v calls=%d", err, calls.Load())
	}
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/redirect", strings.NewReader("x"))
	req.Header.Set("Authorization", "secret")
	if resp, err := newQuarkUploadHTTPClient(srv.Client()).Do(req); err != nil || resp.StatusCode != http.StatusFound || targetHit.Load() != 0 {
		t.Fatalf("redirect = %+v hit=%d err=%v", resp, targetHit.Load(), err)
	} else {
		_ = resp.Body.Close()
	}
	pre := uploadPreResp{}
	pre.Data.UploadURL, pre.Data.Bucket, pre.Data.ObjKey, pre.Data.UploadID = "http://oss-cn.example.com", "b", "path/m.mp4", "u1"
	if u, err := quarkOSSObjectURL(pre); err != nil || u.String() != "https://b.oss-cn.example.com/path/m.mp4" {
		t.Fatalf("OSS URL = %v, %v", u, err)
	}
}

func TestUploadMultipartRetriesAndCommits(t *testing.T) {
	payload := []byte("ABCDEFG")
	var mu sync.Mutex
	attempts, parts := map[string]int{}, map[string][]byte{}
	commitSeen := false
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/clouddrive/file/upload/pre":
			writeJSON(w, fmt.Sprintf(`{"status":200,"code":0,"data":{"task_id":"t1","upload_id":"u1","obj_key":"object","upload_url":%q,"bucket":"127","auth_info":"ai","callback":{"callbackUrl":"https://cb.example","callbackBody":"x=1"}},"metadata":{"part_size":4}}`, srv.URL))
		case "/1/clouddrive/file/update/hash":
			writeJSON(w, `{"status":200,"code":0,"data":{"finish":false}}`)
		case "/1/clouddrive/file/upload/auth":
			writeJSON(w, `{"status":200,"code":0,"data":{"auth_key":"signed-auth"}}`)
		case "/1/clouddrive/file/upload/finish":
			writeJSON(w, `{"status":200,"code":0,"data":{"finish":true,"fid":"final-fid"}}`)
		case "/object":
			body, _ := io.ReadAll(r.Body)
			if r.Method == http.MethodPut {
				part := r.URL.Query().Get("partNumber")
				mu.Lock()
				attempts[part]++
				retry := part == "1" && attempts[part] == 1
				if !retry {
					parts[part] = body
				}
				mu.Unlock()
				if retry {
					http.Error(w, "retry", 503)
					return
				}
				w.Header().Set("ETag", `"etag-`+part+`"`)
				return
			}
			digest := md5.Sum(body)
			commitSeen = r.Header.Get("Content-MD5") == base64.StdEncoding.EncodeToString(digest[:]) && bytes.Contains(body, []byte("<PartNumber>2</PartNumber>"))
		}
	}))
	defer srv.Close()

	res, err := testDriverForServer(srv.URL, srv.Client(), t.TempDir()).UploadAndReportHash(context.Background(), "p", "m.mp4", bytes.NewReader(payload), int64(len(payload)))
	if err != nil || res.FileID != "final-fid" || !commitSeen || attempts["1"] != 2 || string(parts["1"])+string(parts["2"]) != string(payload) {
		t.Fatalf("res=%+v commit=%v att=%v err=%v", res, commitSeen, attempts, err)
	}
}

func TestQRClientLifecycle(t *testing.T) {
	now := time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)
	pollCalls, acctCalls, missingCred := 0, 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cas/ajax/getTokenForQrcodeLogin":
			http.SetCookie(w, &http.Cookie{Name: "_UP_LOGIN", Value: "tmp", Path: "/"})
			writeJSON(w, fmt.Sprintf(`{"status":%d,"data":{"members":{"token":"qr-token"}}}`, qrSuccessStatus))
		case "/cas/ajax/getServiceTicketByQrcodeToken":
			pollCalls++
			if pollCalls == 1 {
				writeJSON(w, fmt.Sprintf(`{"status":%d}`, qrWaitingStatus))
				return
			}
			writeJSON(w, fmt.Sprintf(`{"status":%d,"data":{"members":{"service_ticket":"st-1"}}}`, qrSuccessStatus))
		case "/account/info":
			acctCalls++
			if !missingCred {
				http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "pus-v", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus-v", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "_UP_LOGIN", Value: "stale", Path: "/"})
			}
			writeJSON(w, `{"success":true,"code":0}`)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	newClient := func() *QRClient {
		return NewQRClient(QRConfig{UOPBaseURL: srv.URL, PanBaseURL: srv.URL, Now: func() time.Time { return now }})
	}
	c := newClient()
	s, err := c.Generate(ctx)
	u, _ := url.Parse(s.QRCodeURL)
	if err != nil || s.Token != "qr-token" || !strings.HasPrefix(s.QRImageDataURL, "data:image/png;base64,") || u.Query().Get("token") != "qr-token" {
		t.Fatalf("Generate = %+v, %v", s, err)
	}
	w, err := c.Poll(ctx, s.Token)
	ok, err2 := c.Poll(ctx, s.Token)
	rep, err3 := c.Poll(ctx, s.Token)
	const wantCookie = "__pus=pus-v; __puus=puus-v"
	if err != nil || w.State != "waiting" || err2 != nil || ok.State != "success" || ok.Cookie != wantCookie || err3 != nil || rep.Cookie != wantCookie || pollCalls != 2 || acctCalls != 1 {
		t.Fatalf("poll w=%+v ok=%+v rep=%+v calls=%d/%d errs=%v/%v/%v", w, ok, rep, pollCalls, acctCalls, err, err2, err3)
	}
	c2 := newClient()
	s2, _ := c2.Generate(ctx)
	now = now.Add(qrSessionTTL)
	if exp, err := c2.Poll(ctx, s2.Token); err != nil || exp.State != "expired" || pollCalls != 2 {
		t.Fatalf("expired = %+v poll=%d err=%v", exp, pollCalls, err)
	}
	missingCred = true
	c3 := newClient()
	s3, _ := c3.Generate(ctx)
	if _, err := c3.Poll(ctx, s3.Token); err == nil || !strings.Contains(err.Error(), "credential cookie is missing") {
		t.Fatalf("missing cred = %v", err)
	}
}
