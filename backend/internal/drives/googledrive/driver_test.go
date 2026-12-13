package googledrive

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func writeTestJSON(w http.ResponseWriter, v any) { writeTestJSONStatus(w, http.StatusOK, v) }

func writeTestJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func rateLimitErrBody(reason string) apiErrorBody {
	b := apiErrorBody{Code: http.StatusForbidden, Message: reason}
	b.Errors = append(b.Errors, struct {
		Domain       string `json:"domain"`
		Reason       string `json:"reason"`
		Message      string `json:"message"`
		LocationType string `json:"location_type"`
		Location     string `json:"location"`
	}{Domain: "usageLimits", Reason: reason})
	return b
}

func TestInitAuthAndConcurrentTokenRefresh(t *testing.T) {
	var oldReqs, refreshes, persisted atomic.Int32
	bothArrived := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(bothArrived) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			if r.Form.Get("refresh_token") != "old-r" || r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csec" {
				t.Errorf("oauth form = %v", r.Form)
			}
			writeTestJSON(w, tokenResp{AccessToken: fmt.Sprintf("access-%d", refreshes.Add(1))})
			return
		}
		if r.Header.Get("Authorization") == "Bearer access-1" {
			if oldReqs.Add(1) == 2 {
				releaseOnce()
			}
			<-bothArrived
			writeTestJSONStatus(w, http.StatusUnauthorized, apiErrorResp{Error: apiErrorBody{Code: 401, Message: "expired"}})
			return
		}
		writeTestJSON(w, driveFile{ID: strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")})
	}))
	defer srv.Close()

	var lastSaved [2]string
	d := New(Config{
		ID: "g", RefreshToken: "old-r", ClientID: "cid", ClientSecret: "csec",
		OAuthURL: srv.URL + "/token", APIBaseURL: srv.URL + "/drive/v3",
		OnTokenUpdate: func(a, r string) { persisted.Add(1); lastSaved = [2]string{a, r} },
	})
	if err := d.Init(context.Background()); err != nil || lastSaved != [2]string{"access-1", "old-r"} {
		t.Fatalf("Init err=%v saved=%v", err, lastSaved)
	}
	errs := make(chan error, 2)
	for _, id := range []string{"file-a", "file-b"} {
		go func(id string) { _, err := d.Stat(context.Background(), id); errs <- err }(id)
	}
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || refreshes.Load() != 2 || persisted.Load() != 2 || d.tokenSnapshot().access != "access-2" {
		t.Fatalf("errs=%v/%v ref=%d pers=%d tok=%+v", e1, e2, refreshes.Load(), persisted.Load(), d.tokenSnapshot())
	}
}

func TestListStreamURLAndMutations(t *testing.T) {
	var madeDir, renamed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			writeTestJSON(w, filesResp{Files: []driveFile{
				{ID: "folder-1", Name: "Movies", MimeType: "application/vnd.google-apps.folder"},
				{ID: "file-1", Name: "clip.mp4", MimeType: "video/mp4", Size: "1234", MD5Checksum: "abc", ThumbnailLink: "https://t/1"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files/file-1":
			writeTestJSON(w, driveFile{ID: "file-1", Name: "clip.mp4", MimeType: "video/mp4", Size: "1234"})
		case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
			madeDir = true
			writeTestJSON(w, driveFile{ID: "folder-crawler", Name: "Crawler Uploads", MimeType: "application/vnd.google-apps.folder"})
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v3/files/file-1":
			renamed = true
			writeTestJSON(w, driveFile{ID: "file-1", Name: "new-name.mp4"})
		}
	}))
	defer srv.Close()

	d := New(Config{ID: "g", RootID: "root", APIBaseURL: srv.URL + "/drive/v3"})
	d.accessToken, d.listInterval = "access", -1
	ctx := context.Background()
	if entries, err := d.List(ctx, ""); err != nil || len(entries) != 2 || !entries[0].IsDir || entries[1].Size != 1234 || entries[1].Hash != "abc" {
		t.Fatalf("List = %+v, %v", entries, err)
	}
	if link, err := d.StreamURL(ctx, "file-1"); err != nil || !strings.Contains(link.URL, "alt=media") || link.Headers.Get("Authorization") != "Bearer access" {
		t.Fatalf("StreamURL = %+v, %v", link, err)
	}
	if dirID, err := d.EnsureDir(ctx, "Crawler Uploads"); err != nil || dirID != "folder-crawler" || !madeDir {
		t.Fatalf("EnsureDir = %q made=%v err=%v", dirID, madeDir, err)
	}
	if err := d.Rename(ctx, "file-1", "new-name.mp4"); err != nil || !renamed {
		t.Fatalf("Rename = %v", err)
	}
}

func TestUploadResumableSession(t *testing.T) {
	body := "hello google drive"
	wantHash := md5.Sum([]byte(body))
	var sawSession, sawUpload bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/drive/v3/files" {
			sawSession = true
			if r.URL.Query().Get("uploadType") != "resumable" || r.Header.Get("X-Upload-Content-Length") != "18" {
				t.Errorf("bad session req")
			}
			w.Header().Set("Location", srv.URL+"/upload/session/1")
			w.WriteHeader(http.StatusOK)
			return
		}
		sawUpload = true
		got, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Range") != "bytes 0-17/18" || string(got) != body {
			t.Errorf("upload range=%q body=%q", r.Header.Get("Content-Range"), got)
		}
		writeTestJSONStatus(w, http.StatusCreated, driveFile{ID: "file-uploaded", Name: "clip.mp4", Size: "18", MD5Checksum: hex.EncodeToString(wantHash[:])})
	}))
	defer srv.Close()

	d := New(Config{ID: "g", APIBaseURL: srv.URL + "/drive/v3"})
	d.accessToken = "access"
	if res, err := d.UploadAndReportHash(context.Background(), "p1", "clip.mp4", strings.NewReader(body), int64(len(body))); err != nil || !sawSession || !sawUpload || res.FileID != "file-uploaded" || res.Hash != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("res=%+v session=%v upload=%v err=%v", res, sawSession, sawUpload, err)
	}
}

func TestRateLimitReasonsAndLinkCooldown(t *testing.T) {
	for _, reason := range []string{"rateLimitExceeded", "userRateLimitExceeded", "downloadQuotaExceeded", "quotaExceeded"} {
		if !isGoogleRateLimit(nil, rateLimitErrBody(reason)) {
			t.Errorf("reason %q not rate limit", reason)
		}
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Retry-After", "120")
		writeTestJSONStatus(w, http.StatusForbidden, apiErrorResp{Error: rateLimitErrBody("userRateLimitExceeded")})
	}))
	defer srv.Close()

	d := New(Config{ID: "g", APIBaseURL: srv.URL})
	d.accessToken, d.linkCooldownDuration = "access", time.Hour
	var rl *drives.RateLimitError
	if _, err := d.StreamURL(context.Background(), "f"); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("first err = %v", err)
	}
	if _, err := d.StreamURL(context.Background(), "f"); !errors.As(err, &rl) || calls != 1 || rl.RetryAfter <= 0 {
		t.Fatalf("cooldown err = %v calls=%d", err, calls)
	}
}

func TestMediaStreamUnauthorizedRefreshAndLimits(t *testing.T) {
	var rejected, refreshes atomic.Int32
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			writeTestJSON(w, tokenResp{AccessToken: "new-access"})
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-access" {
			if rejected.Add(1) == 2 {
				close(ready)
			}
			<-ready
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer new-access" || r.Header.Get("Range") != "bytes=2-4" {
			t.Errorf("headers = %v", r.Header)
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("234"))
	}))
	defer srv.Close()

	d := New(Config{ID: "g", AccessToken: "old-access", RefreshToken: "r", ClientID: "c", ClientSecret: "s", OAuthURL: srv.URL + "/token"})
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/file?alt=media", nil)
			req.Header.Set("Range", "bytes=2-4")
			resp, err := d.RequestStream(req)
			if err != nil {
				errs <- err
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent || string(body) != "234" {
				err = fmt.Errorf("status=%d body=%q", resp.StatusCode, body)
			}
			errs <- err
		}()
	}
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || refreshes.Load() != 1 || rejected.Load() != 2 {
		t.Fatalf("errs=%v/%v ref=%d rej=%d", e1, e2, refreshes.Load(), rejected.Load())
	}

	for _, limited := range []bool{false, true} {
		var media, ref atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				ref.Add(1)
				if limited {
					w.Header().Set("Retry-After", "120")
					writeTestJSONStatus(w, http.StatusTooManyRequests, tokenResp{Error: "rate_limit_exceeded"})
				} else {
					writeTestJSON(w, tokenResp{AccessToken: "new"})
				}
				return
			}
			media.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		drv := New(Config{ID: "g", AccessToken: "old", RefreshToken: "r", ClientID: "c", ClientSecret: "s", OAuthURL: up.URL + "/token"})
		req, _ := http.NewRequest(http.MethodGet, up.URL+"/file?alt=media", nil)
		_, err := drv.RequestStream(req)
		if limited {
			if wait, ok := drives.RateLimitRetryAfter(err); !ok || wait != 2*time.Minute || media.Load() != 1 {
				t.Fatalf("limited err=%v media=%d", err, media.Load())
			}
			if _, err := drv.RequestStream(req); err == nil {
				t.Fatal("succeeded during refresh cooldown")
			}
		} else {
			var pe *drives.ProviderError
			if !errors.As(err, &pe) || pe.Kind != drives.ProviderErrorAuth || ref.Load() != 1 || media.Load() != 2 {
				t.Fatalf("401 err=%v ref=%d media=%d", err, ref.Load(), media.Load())
			}
		}
		up.Close()
	}
}

func TestMediaStreamCancelRedirectAndErrorCap(t *testing.T) {
	started := make(chan struct{})
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Range") != "bytes=2-4" {
			t.Errorf("cdn headers = %v", r.Header)
		}
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer cdn.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hang" {
			close(started)
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Authorization") != "Bearer current" {
			t.Errorf("origin auth = %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, cdn.URL+"/video", http.StatusFound)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/hang", nil)
	resCh := make(chan error, 1)
	go func() { _, err := New(Config{AccessToken: "a"}).RequestStream(req); resCh <- err }()
	<-started
	cancel()
	if err := <-resCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}

	r2, _ := http.NewRequest(http.MethodGet, srv.URL+"/origin", nil)
	r2.Header.Set("Authorization", "Bearer cached")
	r2.Header.Set("Cookie", "k=v")
	r2.Header.Set("Range", "bytes=2-4")
	resp, err := New(Config{AccessToken: "current"}).RequestStream(r2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || r2.Header.Get("Authorization") != "Bearer cached" {
		t.Fatalf("redirect status=%d origAuth=%q", resp.StatusCode, r2.Header.Get("Authorization"))
	}

	tb := &trackedBody{Reader: strings.NewReader(strings.Repeat("x", 128*1024))}
	if err := mediaResponseError(&http.Response{StatusCode: 403, Header: make(http.Header), Body: tb}); err == nil || !tb.closed || tb.read != 64*1024 {
		t.Fatalf("error cap = %v closed=%v read=%d", err, tb.closed, tb.read)
	}
}

type trackedBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}
func (b *trackedBody) Close() error { b.closed = true; return nil }
