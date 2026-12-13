package pikpak

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

type rewritingTransport struct {
	base   http.RoundTripper
	target string
}

func (rt *rewritingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Host, "mypikpak.net") {
		req.URL.Scheme, req.URL.Host = "http", rt.target
	}
	return rt.base.RoundTrip(req)
}

func newTestDriver(t *testing.T, srv *httptest.Server) *Driver {
	t.Helper()
	d := New(Config{
		ID: "pikpak-test", Username: "test@example.com", Password: "ignored",
		Platform: "web", RootID: "root-id", AccessToken: "test-access-token",
		RefreshToken: "test-refresh-token", CaptchaToken: "test-captcha", DeviceID: "test-device",
	})
	d.client = resty.New().SetHeader("Accept", "application/json")
	d.client.SetTransport(&rewritingTransport{base: http.DefaultTransport, target: srv.Listener.Addr().String()})
	return d
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func writeErrorJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(w, body)
}

func decodeCaptchaToken(r *http.Request) string {
	var b struct {
		CaptchaToken string `json:"captcha_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&b)
	return b.CaptchaToken
}

func TestEntryMappingAndRename(t *testing.T) {
	mod := time.Date(2026, 5, 10, 12, 30, 0, 0, time.UTC)
	fe := fileToEntry(file{ID: "f1", Name: "movie.mp4", Kind: "drive#file", Hash: "h1", Size: "12345", ThumbnailLink: "https://t/1.jpg", ModifiedTime: mod}, "p1")
	de := fileToEntry(file{ID: "d1", Name: "Videos", Kind: "drive#folder"}, "")
	if fe.IsDir || fe.Size != 12345 || fe.MimeType != "video/mp4" || fe.Hash != "h1" || !fe.ModTime.Equal(mod) || !de.IsDir || de.Size != 0 {
		t.Fatalf("entries = %+v / %+v", fe, de)
	}

	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		writeJSON(w, `{}`)
	}))
	defer srv.Close()
	td := newTestDriver(t, srv)
	ctx := context.Background()
	if err := td.Rename(ctx, "file-xyz", "new name.mp4"); err != nil || gotMethod != http.MethodPatch || gotPath != "/drive/v1/files/file-xyz" || gotBody["name"] != "new name.mp4" {
		t.Fatalf("Rename err=%v %s %s %v", err, gotMethod, gotPath, gotBody)
	}
	for _, tc := range [][2]string{{"", "name"}, {"id", "   "}} {
		if err := td.Rename(ctx, tc[0], tc[1]); err == nil {
			t.Errorf("accepted invalid Rename(%q, %q)", tc[0], tc[1])
		}
	}
}

func TestEnsureDirReuseAndVerifyFallback(t *testing.T) {
	ctx := context.Background()
	created, getCalls, postCalls := false, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCalls++
			if created {
				writeJSON(w, `{"files":[{"id":"folder-id","kind":"drive#folder","name":"Crawler Uploads"}]}`)
			} else {
				writeJSON(w, `{"files":[]}`)
			}
			return
		}
		postCalls++
		created = true
		writeJSON(w, `{"file":{}}`) // Omit file.id to exercise verification re-list.
	}))
	defer srv.Close()
	d := newTestDriver(t, srv)
	d.listInterval = 0
	if id, err := d.EnsureDir(ctx, "Crawler Uploads"); err != nil || id != "folder-id" || getCalls != 2 || postCalls != 1 {
		t.Fatalf("create+verify id=%q GET=%d POST=%d err=%v", id, getCalls, postCalls, err)
	}
	if id, err := d.EnsureDir(ctx, "Crawler Uploads"); err != nil || id != "folder-id" || postCalls != 1 {
		t.Fatalf("reuse id=%q POST=%d err=%v", id, postCalls, err)
	}
}

func TestEnsureDirSerializesConcurrentCreation(t *testing.T) {
	var created, postCalls atomic.Int32
	missingLists, releaseFirst := make(chan struct{}, 2), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if created.Load() == 0 {
				missingLists <- struct{}{}
				<-releaseFirst
				writeJSON(w, `{"files":[]}`)
			} else {
				writeJSON(w, `{"files":[{"id":"shared-id","kind":"drive#folder","name":"Crawler Uploads"}]}`)
			}
			return
		}
		created.Store(1)
		postCalls.Add(1)
		writeJSON(w, `{"file":{"id":"shared-id","kind":"drive#folder","name":"Crawler Uploads"}}`)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv)
	d.listInterval = 0
	out := make(chan error, 2)
	ensure := func() {
		id, err := d.EnsureDir(context.Background(), "Crawler Uploads")
		if err == nil && id != "shared-id" {
			err = fmt.Errorf("id=%q", id)
		}
		out <- err
	}
	go ensure()
	<-missingLists
	go ensure()
	select {
	case <-missingLists:
		close(releaseFirst)
		t.Fatal("concurrent EnsureDir both listed missing folder")
	case <-time.After(30 * time.Millisecond):
		close(releaseFirst)
	}
	if err1, err2 := <-out, <-out; err1 != nil || err2 != nil || postCalls.Load() != 1 {
		t.Fatalf("errs=%v/%v postCalls=%d", err1, err2, postCalls.Load())
	}
}

func TestRefreshCaptchaTokenRecovery(t *testing.T) {
	for _, tc := range []struct {
		code       int
		startToken string
		wantCalls  int32
		wantErr    bool
	}{
		{4002, "expired-captcha", 2, false},
		{9, "expired-captcha", 2, false},
		{4002, "", 1, true},
	} {
		var calls atomic.Int32
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, decodeCaptchaToken(r))
			if calls.Add(1) == 1 {
				writeErrorJSON(w, fmt.Sprintf(`{"error_code":%d,"error":"captcha_invalid"}`, tc.code))
				return
			}
			writeJSON(w, `{"captcha_token":"fresh-captcha","expires_in":300}`)
		}))
		d := newTestDriver(t, srv)
		d.captchaToken = tc.startToken
		var persisted string
		d.onTokenUpdate = func(_, _, c, _ string) { persisted = c }
		err := d.refreshCaptchaTokenAtLogin(context.Background(), "GET:/drive/v1/files", "user-1")
		srv.Close()
		if (err != nil) != tc.wantErr || calls.Load() != tc.wantCalls || (!tc.wantErr && (seen[0] != "expired-captcha" || seen[1] != "" || persisted != "fresh-captcha")) {
			t.Fatalf("tc=%+v err=%v calls=%d seen=%v persisted=%q", tc, err, calls.Load(), seen, persisted)
		}
	}
}

func TestLoginCaptchaRecovery(t *testing.T) {
	ctx := context.Background()
	for _, alwaysFail := range []bool{false, true} {
		var sCalls, cCalls atomic.Int32
		var sTokens, persisted []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/auth/signin" {
				sTokens = append(sTokens, decodeCaptchaToken(r))
				if sCalls.Add(1) == 1 || alwaysFail {
					writeErrorJSON(w, `{"error_code":4002,"error":"captcha_invalid"}`)
					return
				}
				writeJSON(w, `{"access_token":"fresh-a","refresh_token":"fresh-r","sub":"u1"}`)
				return
			}
			cCalls.Add(1)
			if tok := decodeCaptchaToken(r); tok != "" {
				t.Errorf("captcha init sent stale token %q", tok)
			}
			writeJSON(w, `{"captcha_token":"fresh-login","expires_in":300}`)
		}))
		d := newTestDriver(t, srv)
		d.captchaToken = "stale"
		d.onTokenUpdate = func(_, _, c, _ string) { persisted = append(persisted, c) }
		err := d.login(ctx)
		srv.Close()
		if alwaysFail {
			if !IsCaptchaError(err) || sCalls.Load() != 2 || cCalls.Load() != 1 {
				t.Fatalf("alwaysFail err=%v s=%d c=%d", err, sCalls.Load(), cCalls.Load())
			}
		} else if err != nil || sCalls.Load() != 2 || cCalls.Load() != 1 || sTokens[0] != "stale" || sTokens[1] != "fresh-login" || persisted[0] != "" {
			t.Fatalf("recover err=%v tokens=%v persisted=%v", err, sTokens, persisted)
		}
	}
}

func TestLoginAccessProhibitedSkipsCaptchaRefresh(t *testing.T) {
	var sCalls, cCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/signin" {
			sCalls.Add(1)
			writeErrorJSON(w, `{"error_code":4126,"error":"invalid_grant","error_description":"AccessProhibited"}`)
			return
		}
		cCalls.Add(1)
	}))
	defer srv.Close()
	if err := newTestDriver(t, srv).login(context.Background()); err == nil || !strings.Contains(err.Error(), "4126") || sCalls.Load() != 1 || cCalls.Load() != 0 {
		t.Fatalf("4126 err=%v s=%d c=%d", err, sCalls.Load(), cCalls.Load())
	}
}

func TestInitRefreshAndCaptchaFallback(t *testing.T) {
	ctx := context.Background()
	for _, fallback := range []bool{false, true} {
		var tokCalls, capCalls, signCalls atomic.Int32
		var firstCapSent string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/auth/token":
				tokCalls.Add(1)
				if fallback {
					writeErrorJSON(w, `{"error_code":4002,"error":"captcha_invalid"}`)
				} else {
					writeJSON(w, `{"access_token":"ref-a","refresh_token":"ref-r","sub":"u1"}`)
				}
			case "/v1/shield/captcha/init":
				if n := capCalls.Add(1); n == 1 {
					firstCapSent = decodeCaptchaToken(r)
					writeJSON(w, `{"captcha_token":"cap-1","expires_in":300}`)
				} else {
					writeJSON(w, `{"captcha_token":"cap-2","expires_in":300}`)
				}
			case "/v1/auth/signin":
				signCalls.Add(1)
				writeJSON(w, `{"access_token":"login-a","refresh_token":"login-r","sub":"u1"}`)
			}
		}))
		d := newTestDriver(t, srv)
		d.captchaToken = "stale-c"
		err := d.Init(ctx)
		srv.Close()
		if fallback {
			if err != nil || tokCalls.Load() != 1 || signCalls.Load() != 1 || capCalls.Load() != 2 || d.accessToken != "login-a" || d.captchaToken != "cap-2" {
				t.Fatalf("fallback err=%v tok=%d sign=%d cap=%d", err, tokCalls.Load(), signCalls.Load(), capCalls.Load())
			}
		} else if err != nil || firstCapSent != "" || capCalls.Load() != 1 || d.captchaToken != "cap-1" {
			t.Fatalf("refresh err=%v sent=%q cap=%d", err, firstCapSent, capCalls.Load())
		}
	}
}

func TestConcurrentExpiredAccessTokensShareOneRefresh(t *testing.T) {
	var oldReqs, refreshes, persisted atomic.Int32
	bothArrived := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(bothArrived) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/token" {
			refreshes.Add(1)
			writeJSON(w, `{"access_token":"new-access","refresh_token":"new-refresh","sub":"u1"}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer test-access-token" {
			if oldReqs.Add(1) == 2 {
				releaseOnce()
			}
			<-bothArrived
			writeErrorJSON(w, `{"error_code":4122,"error":"unauthenticated"}`)
			return
		}
		writeJSON(w, `{"id":"f","name":"clip.mp4","kind":"drive#file","size":"1"}`)
	}))
	defer srv.Close()

	d := newTestDriver(t, srv)
	d.onTokenUpdate = func(_, _, _, _ string) { persisted.Add(1) }
	errs := make(chan error, 2)
	for _, id := range []string{"file-a", "file-b"} {
		go func(id string) { _, err := d.Stat(context.Background(), id); errs <- err }(id)
	}
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || refreshes.Load() != 1 || persisted.Load() != 1 || d.authSnapshot().accessToken != "new-access" {
		t.Fatalf("errs=%v/%v ref=%d pers=%d auth=%+v", e1, e2, refreshes.Load(), persisted.Load(), d.authSnapshot())
	}
}

func TestRequestOnceCaptchaRecovery(t *testing.T) {
	for _, tc := range []struct {
		code       int
		alwaysFail bool
	}{
		{4002, false}, {9, false}, {4002, true},
	} {
		var fCalls, cCalls atomic.Int32
		var headers []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/drive/v1/files" {
				headers = append(headers, r.Header.Get("X-Captcha-Token"))
				if fCalls.Add(1) == 1 || tc.alwaysFail {
					writeErrorJSON(w, fmt.Sprintf(`{"error_code":%d,"error":"captcha_invalid"}`, tc.code))
					return
				}
				writeJSON(w, `{"files":[],"next_page_token":""}`)
				return
			}
			cCalls.Add(1)
			if tok := decodeCaptchaToken(r); tok != "" {
				t.Errorf("captcha init sent stale token %q", tok)
			}
			writeJSON(w, `{"captcha_token":"fresh-captcha","expires_in":300}`)
		}))
		d := newTestDriver(t, srv)
		d.captchaToken = "expired-captcha"
		_, err := d.List(context.Background(), "p")
		srv.Close()
		if (err != nil) != tc.alwaysFail || fCalls.Load() != 2 || cCalls.Load() != 1 || headers[0] != "expired-captcha" || headers[1] != "fresh-captcha" {
			t.Fatalf("tc=%+v err=%v files=%d cap=%d hdrs=%v", tc, err, fCalls.Load(), cCalls.Load(), headers)
		}
	}
}
