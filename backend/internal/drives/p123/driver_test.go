package p123

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestInitListStreamURLAndRename(t *testing.T) {
	ctx := context.Background()
	var dlReferer string
	var dlSrv *httptest.Server
	dlSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/resolve" {
			dlReferer = r.Header.Get("Referer")
			http.Redirect(w, r, dlSrv.URL+"/cdn/video.mp4", http.StatusFound)
			return
		}
		t.Fatalf("unexpected download path %s", r.URL.Path)
	}))
	defer dlSrv.Close()

	signIns := 0
	var renameBody map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/sign_in":
			signIns++
			writeJSON(w, `{"code":200,"data":{"token":"token-1"}}`)
		case "/b/api/user/info":
			writeJSON(w, `{"code":0,"data":{}}`)
		case "/b/api/file/list/new":
			writeJSON(w, `{"code":0,"data":{"Next":"-1","Total":1,"InfoList":[{"FileName":"video.mp4","Size":1234,"UpdateAt":"2026-01-02 03:04:05","FileId":100,"Type":0,"Etag":"ABCDEF","S3KeyFlag":"flag-1"}]}}`)
		case "/b/api/file/download_info":
			entryURL := dlSrv.URL + "/entry?params=" + base64.StdEncoding.EncodeToString([]byte(dlSrv.URL+"/resolve"))
			writeJSON(w, fmt.Sprintf(`{"code":0,"data":{"DownloadUrl":%q}}`, entryURL))
		case "/b/api/file/rename":
			_ = json.NewDecoder(r.Body).Decode(&renameBody)
			writeJSON(w, `{"code":0,"data":{}}`)
		}
	}))
	defer api.Close()

	// Configured token skips password login.
	if err := New(Config{AccessToken: "Bearer token-1", MainAPIBaseURL: api.URL + "/b/api", LoginAPIBaseURL: api.URL + "/api"}).Init(ctx); err != nil || signIns != 0 {
		t.Fatalf("token init err=%v signIns=%d", err, signIns)
	}
	var saved string
	d := New(Config{ID: "123", Username: "u@example.com", Password: "s", MainAPIBaseURL: api.URL + "/b/api", LoginAPIBaseURL: api.URL + "/api", OnTokenUpdate: func(a string) { saved = a }})
	if err := d.Init(ctx); err != nil || saved != "token-1" {
		t.Fatalf("Init err=%v saved=%q", err, saved)
	}
	if _, err := d.List(ctx, d.RootID()); err != nil {
		t.Fatal(err)
	}
	if link, err := d.StreamURL(ctx, "100"); err != nil || link.URL != dlSrv.URL+"/cdn/video.mp4" || !strings.HasPrefix(link.Headers.Get("Referer"), dlSrv.URL) || dlReferer != defaultReferer {
		t.Fatalf("StreamURL = %+v ref=%q err=%v", link, dlReferer, err)
	}
	if err := d.Rename(ctx, "100", "new.mp4"); err != nil || renameBody["fileId"] != "100" || renameBody["fileName"] != "new.mp4" {
		t.Fatalf("Rename err=%v body=%v", err, renameBody)
	}
}

func TestConcurrentUnauthorizedRequestsShareOnePasswordLogin(t *testing.T) {
	var oldReqs, logins, persisted atomic.Int32
	bothArrived := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(bothArrived) })
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/user/sign_in" {
			logins.Add(1)
			writeJSON(w, `{"code":200,"data":{"token":"new-token"}}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-token" {
			if oldReqs.Add(1) == 2 {
				releaseOnce()
			}
			<-bothArrived
			writeJSON(w, `{"code":401,"message":"expired"}`)
			return
		}
		writeJSON(w, `{"code":0,"data":{}}`)
	}))
	defer api.Close()

	d := New(Config{Username: "u", Password: "p", AccessToken: "old-token", MainAPIBaseURL: api.URL + "/b/api", LoginAPIBaseURL: api.URL + "/api", OnTokenUpdate: func(string) { persisted.Add(1) }})
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := d.request(context.Background(), endpointUserInfo, http.MethodGet, nil, nil)
			errs <- err
		}()
	}
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || logins.Load() != 1 || persisted.Load() != 1 || d.currentToken() != "new-token" {
		t.Fatalf("errs=%v/%v logins=%d pers=%d tok=%q", e1, e2, logins.Load(), persisted.Load(), d.currentToken())
	}
}

func TestRateLimitHandlingAndListRetry(t *testing.T) {
	listCalls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/file/list/new":
			listCalls++
			if listCalls == 1 {
				w.Header().Set("Retry-After", "1")
				writeJSON(w, `{"code":429,"message":"rate limited"}`)
				return
			}
			writeJSON(w, `{"code":0,"data":{"Next":"-1","Total":1,"InfoList":[{"FileName":"v.mp4","FileId":100}]}}`)
		case "/resolve":
			w.Header().Set("Retry-After", "3")
			http.Error(w, "limited", 429)
		default:
			w.Header().Set("Retry-After", "2")
			writeJSON(w, `{"code":429,"message":"rate limited"}`)
		}
	}))
	defer api.Close()

	d := New(Config{AccessToken: "t", MainAPIBaseURL: api.URL})
	var rl *drives.RateLimitError
	if _, err := d.request(context.Background(), endpointUserInfo, http.MethodGet, nil, nil); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Second {
		t.Fatalf("req 429 = %v", err)
	}
	if _, err := d.resolveDownloadURL(context.Background(), api.URL+"/resolve"); !errors.As(err, &rl) || rl.RetryAfter != 3*time.Second {
		t.Fatalf("resolve 429 = %v", err)
	}
	if entries, err := d.List(context.Background(), d.RootID()); err != nil || listCalls != 2 || len(entries) != 1 {
		t.Fatalf("List retry = %+v calls=%d err=%v", entries, listCalls, err)
	}
}

func TestUploadPresignedPUTAndComplete(t *testing.T) {
	body := []byte("video bytes for 123 upload")
	wantMD5 := fmt.Sprintf("%x", md5.Sum(body))
	var putBody []byte
	var uploadReq, completeReq map[string]any
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p1":
			putBody, _ = io.ReadAll(r.Body)
		case "/file/upload_request":
			_ = json.NewDecoder(r.Body).Decode(&uploadReq)
			writeJSON(w, `{"code":0,"data":{"FileId":9001,"Bucket":"b1","Key":"k1","StorageNode":"n1","UploadId":"u1"}}`)
		case "/file/s3_upload_object/auth":
			writeJSON(w, fmt.Sprintf(`{"code":0,"data":{"presignedUrls":{"1":%q}}}`, srv.URL+"/p1"))
		case "/file/upload_complete/v2":
			_ = json.NewDecoder(r.Body).Decode(&completeReq)
			writeJSON(w, `{"code":0,"data":{}}`)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "t", MainAPIBaseURL: srv.URL, UploadTempDir: filepath.Join(t.TempDir(), "tmp")})
	res, err := d.UploadAndReportHash(context.Background(), "p1", "video.mp4", bytes.NewReader(body), int64(len(body)))
	if err != nil || res.FileID != "9001" || res.Hash != wantMD5 || !bytes.Equal(putBody, body) || uploadReq["etag"] != wantMD5 || completeReq["fileId"].(float64) != 9001 {
		t.Fatalf("upload res=%+v err=%v", res, err)
	}
}

func TestUploadReuseAndRateLimit(t *testing.T) {
	reuse, authCalled, completeCalled := true, false, false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload":
			w.Header().Set("Retry-After", "4")
			http.Error(w, "limited", 429)
		case "/file/upload_request":
			if reuse {
				writeJSON(w, `{"code":0,"data":{"FileId":7001,"Reuse":true}}`)
			} else {
				writeJSON(w, `{"code":0,"data":{"FileId":9001,"Bucket":"b","Key":"k","StorageNode":"n","UploadId":"u"}}`)
			}
		case "/file/s3_upload_object/auth":
			authCalled = true
			writeJSON(w, fmt.Sprintf(`{"code":0,"data":{"presignedUrls":{"1":%q}}}`, srv.URL+"/upload"))
		case "/file/upload_complete/v2":
			completeCalled = true
			writeJSON(w, `{"code":0}`)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "t", MainAPIBaseURL: srv.URL})
	if res, err := d.UploadAndReportHash(context.Background(), "p1", "r.mp4", strings.NewReader("reused"), 6); err != nil || res.FileID != "7001" || authCalled || completeCalled {
		t.Fatalf("reuse = %+v auth=%v complete=%v err=%v", res, authCalled, completeCalled, err)
	}
	reuse = false
	var rl *drives.RateLimitError
	if _, err := d.UploadAndReportHash(context.Background(), "p1", "l.mp4", strings.NewReader("limited"), 7); !errors.As(err, &rl) || rl.RetryAfter != 4*time.Second {
		t.Fatalf("upload 429 = %v", err)
	}
}

func TestQRClientGenerateAndWechatLogin(t *testing.T) {
	var seenUUID string
	var wxCalled, signInCalled bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/qr-code/generate":
			seenUUID = r.Header.Get("LoginUuid")
			writeJSON(w, `{"code":0,"data":{"uniID":"uni-1","url":"https://www.123pan.com/wx-app-login.html"}}`)
		case "/api/user/qr-code/result":
			writeJSON(w, `{"code":0,"data":{"loginStatus":3,"scanPlatform":4}}`)
		case "/api/user/qr-code/wx_code":
			wxCalled = true
			writeJSON(w, `{"code":0,"data":{"wxCode":"wx-1"}}`)
		case "/api/user/sign_in":
			signInCalled = true
			writeJSON(w, `{"code":200,"data":{"token":"Bearer token-1"}}`)
		}
	}))
	defer api.Close()

	c, ctx := NewQRClient(QRConfig{UserAPIBaseURL: api.URL + "/api"}), context.Background()
	gen, err := c.Generate(ctx)
	if err != nil || gen.LoginUUID != seenUUID || gen.UniID != "uni-1" || !strings.HasPrefix(gen.QRImageDataURL, "data:image/png;base64,") {
		t.Fatalf("Generate = %+v, %v", gen, err)
	}
	if got, err := c.Poll(ctx, "login-1", "uni-1"); err != nil || !wxCalled || !signInCalled || got.AccessToken != "token-1" {
		t.Fatalf("wechat poll = %+v wx=%v signIn=%v err=%v", got, wxCalled, signInCalled, err)
	}
}

func TestQRClientAppTokenVariants(t *testing.T) {
	bodies := []string{
		`{"code":0,"data":{"loginStatus":3,"scanPlatform":7,"token":"app-1"}}`,
		`{"code":200,"data":{"login_type":7,"token":"app-2"}}`,
	}
	idx := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/user/qr-code/result" {
			t.Errorf("unexpected %s", r.URL.Path)
			return
		}
		writeJSON(w, bodies[idx])
		idx++
	}))
	defer api.Close()

	c := NewQRClient(QRConfig{UserAPIBaseURL: api.URL + "/api"})
	for _, want := range []string{"app-1", "app-2"} {
		if got, err := c.Poll(context.Background(), "login-1", "uni-1"); err != nil || got.LoginStatus != 3 || got.ScanPlatform != 7 || got.AccessToken != want {
			t.Fatalf("app poll = %+v, want %q err=%v", got, want, err)
		}
	}
}
