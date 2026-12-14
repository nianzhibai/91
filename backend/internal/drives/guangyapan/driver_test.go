package guangyapan

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

type accountRT func(*http.Request) (*http.Response, error)

func (f accountRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func listTestResponse(items []map[string]any) map[string]any {
	return map[string]any{"code": 0, "msg": "success", "data": map[string]any{"total": len(items), "list": items}}
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		panic(err)
	}
}

func TestDriverRefreshListRootPathAndStream(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/token":
			writeTestJSON(w, map[string]any{"access_token": "new-a", "refresh_token": "new-r"})
		case "/v1/user/me":
			writeTestJSON(w, map[string]any{"sub": "u1"})
		case "/userres/v1/file/get_file_list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["parentId"] {
			case "":
				writeTestJSON(w, listTestResponse([]map[string]any{
					{"fileId": "dir-1", "fileName": "影视", "resType": 2},
					{"fileId": "file-1", "fileName": "clip.mp4", "fileSize": 123, "gcid": "0123456789abcdef0123456789abcdef01234567", "resType": 1},
				}))
			case "dir-1":
				writeTestJSON(w, listTestResponse([]map[string]any{{"fileId": "dir-2", "fileName": "电影", "resType": 2}}))
			default:
				writeTestJSON(w, listTestResponse([]map[string]any{{"fileId": "file-2", "fileName": "movie.mp4", "resType": 1}}))
			}
		case "/nd.bizuserres.s/v1/get_res_download_url":
			writeTestJSON(w, map[string]any{"code": 0, "data": map[string]any{"signedURL": "https://cdn.example.test/clip.mp4"}})
		}
	}))
	defer srv.Close()

	var updates map[string]string
	d := New(Config{ID: "gy", RefreshToken: "old-r", AccountBaseURL: srv.URL, APIBaseURL: srv.URL, OnCredentialsUpdate: func(v map[string]string) { updates = v }})
	if err := d.Init(ctx); err != nil || updates["access_token"] != "new-a" || updates["refresh_token"] != "new-r" {
		t.Fatalf("Init err=%v updates=%v", err, updates)
	}
	if entries, err := d.List(ctx, ""); err != nil || len(entries) != 2 || !entries[0].IsDir || entries[1].Hash != "0123456789ABCDEF0123456789ABCDEF01234567" {
		t.Fatalf("List = %+v, err=%v", entries, err)
	}
	if link, err := d.StreamURL(ctx, "file-1"); err != nil || link.URL != "https://cdn.example.test/clip.mp4" {
		t.Fatalf("StreamURL = %+v, err=%v", link, err)
	}
	dPath := New(Config{ID: "gy", RootPath: "影视/电影", AccessToken: "new-a", AccountBaseURL: srv.URL, APIBaseURL: srv.URL})
	if err := dPath.Init(ctx); err != nil || dPath.RootID() != "dir-2" {
		t.Fatalf("RootPath = %q, err=%v", dPath.RootID(), err)
	}
}

func TestDriverSendSMSCodePersistsVerificationState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/shield/captcha/init" {
			writeTestJSON(w, map[string]any{"captcha_token": "cap-1"})
		} else {
			writeTestJSON(w, map[string]any{"verification_id": "ver-1"})
		}
	}))
	defer srv.Close()
	var updates map[string]string
	d := New(Config{ID: "gy", PhoneNumber: "13800000000", SendCode: true, AccountBaseURL: srv.URL, APIBaseURL: srv.URL, OnCredentialsUpdate: func(v map[string]string) { updates = v }})
	if err := d.Init(context.Background()); err == nil || updates["captcha_token"] != "cap-1" || updates["verification_id"] != "ver-1" || updates["send_code"] != "false" || updates["device_id"] == "" {
		t.Fatalf("SMS init err=%v updates=%v", err, updates)
	}
}

func TestConcurrentUnauthorizedRequestsRefreshOnce(t *testing.T) {
	var oldReqs, refreshes atomic.Int32
	releaseOld := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseOld) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/token" {
			refreshes.Add(1)
			// Identical access_token value exercises the generation guard.
			writeTestJSON(w, map[string]any{"access_token": "old-a", "refresh_token": "new-r"})
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-a" && refreshes.Load() == 0 {
			if oldReqs.Add(1) == 2 {
				releaseOnce()
			}
			<-releaseOld
			w.WriteHeader(http.StatusUnauthorized)
			writeTestJSON(w, map[string]any{"code": 401})
			return
		}
		if r.URL.Path == "/userres/v1/file/get_file_list" {
			writeTestJSON(w, listTestResponse(nil))
		} else {
			writeTestJSON(w, map[string]any{"code": 0, "data": map[string]any{"signedURL": "https://cdn.example.test/v.mp4"}})
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "old-a", RefreshToken: "old-r", AccountBaseURL: srv.URL, APIBaseURL: srv.URL})
	errs := make(chan error, 2)
	go func() { _, err := d.List(context.Background(), ""); errs <- err }()
	go func() { _, err := d.StreamURL(context.Background(), "f1"); errs <- err }()
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || refreshes.Load() != 1 || oldReqs.Load() != 2 {
		t.Fatalf("errs=%v/%v ref=%d old=%d", e1, e2, refreshes.Load(), oldReqs.Load())
	}
}

func TestListRateLimitAndAuthErrors(t *testing.T) {
	ctx := context.Background()
	mode := "http429"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		switch mode {
		case "http429":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			writeTestJSON(w, map[string]any{"code": 429})
		case "code429":
			writeTestJSON(w, map[string]any{"code": 429})
		case "auth403":
			w.WriteHeader(http.StatusForbidden)
			writeTestJSON(w, map[string]any{"code": 401, "msg": "invalid access token"})
		}
	}))
	defer srv.Close()

	var rl *drives.RateLimitError
	if _, err := New(Config{AccessToken: "a", AccountBaseURL: srv.URL, APIBaseURL: srv.URL}).List(ctx, ""); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("http 429 = %v", err)
	}
	mode = "code429"
	calls.Store(0)
	d2 := New(Config{AccessToken: "a", AccountBaseURL: srv.URL, APIBaseURL: srv.URL})
	if _, err := d2.List(ctx, ""); !errors.As(err, &rl) || rl.RetryAfter < 9*time.Minute {
		t.Fatalf("code 429 = %v", err)
	}
	if _, err := d2.List(ctx, ""); err == nil || calls.Load() != 1 {
		t.Fatalf("cooldown failed: calls=%d err=%v", calls.Load(), err)
	}
	mode = "auth403"
	if _, err := New(Config{AccessToken: "a", AccountBaseURL: srv.URL, APIBaseURL: srv.URL}).List(ctx, ""); err == nil || errors.As(err, &rl) {
		t.Fatalf("403 auth = %v", err)
	}
}

func TestAccountAuthFailureClassificationAndRedaction(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		body      string
		refresh   bool
		status    int
		wantKind  drives.ProviderErrorKind
		wantCalls int32
	}{
		{`{"error":"server_error","error_description":"maintenance"}`, false, 503, drives.ProviderErrorUnavailable, 3},
		{`<html>bad gateway</html>`, false, 200, drives.ProviderErrorOther, 1},
		{`{"error":"invalid_grant","error_code":1001,"error_description":"revoked secret-r"}`, true, 400, drives.ProviderErrorAuth, 1},
		{`{"error":"invalid_client","error_description":"rejected"}`, true, 401, drives.ProviderErrorOther, 1},
	} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if tc.refresh && r.URL.Path == "/v1/user/me" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"invalid_token"}`)
				return
			}
			calls.Add(1)
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		var saved map[string]string
		d := New(Config{AccessToken: "old-a", RefreshToken: "secret-r", AccountBaseURL: srv.URL, OnCredentialsUpdate: func(v map[string]string) { saved = v }})
		d.apiRateInterval, d.authRetryDelay = 0, 0
		err := d.Init(ctx)
		srv.Close()
		var pe *drives.ProviderError
		if !errors.As(err, &pe) || pe.Kind != tc.wantKind || calls.Load() != tc.wantCalls || saved["refresh_token"] != "secret-r" || strings.Contains(err.Error(), "secret-r") {
			t.Fatalf("err=%v calls=%d saved=%v", err, calls.Load(), saved)
		}
	}

	var rlCalls atomic.Int32
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rlCalls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()
	dRL := New(Config{RefreshToken: "r", AccountBaseURL: rlSrv.URL})
	dRL.authRetryDelay = 0
	if wait, ok := drives.RateLimitRetryAfter(dRL.Init(ctx)); !ok || wait != 2*time.Minute || rlCalls.Load() != 1 {
		t.Fatalf("account 429 wait=%s ok=%v calls=%d", wait, ok, rlCalls.Load())
	}
}

func TestAccountRefreshPersistenceAndTransportRetrySafety(t *testing.T) {
	ctx := context.Background()
	// Refresh retries 503 once and persists rotated credentials even if post-refresh validation fails.
	var refCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/token" {
			if refCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeTestJSON(w, map[string]string{"access_token": "new-a", "refresh_token": "new-r"})
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-a" {
			w.WriteHeader(http.StatusUnauthorized)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	var saved map[string]string
	d := New(Config{AccessToken: "old-a", RefreshToken: "old-r", AccountBaseURL: srv.URL, OnCredentialsUpdate: func(v map[string]string) { saved = v }})
	d.apiRateInterval, d.authRetryDelay = 0, 0
	if err := d.Init(ctx); err == nil || refCalls.Load() != 2 || saved["access_token"] != "new-a" || saved["refresh_token"] != "new-r" {
		t.Fatalf("post-refresh err=%v refCalls=%d saved=%v", err, refCalls.Load(), saved)
	}

	// GET retries timeout; POST retries dial refused only (never EOF); canceled never retries.
	for _, tc := range []struct {
		method    string
		failure   error
		wantCalls int
	}{
		{http.MethodGet, context.DeadlineExceeded, 2},
		{http.MethodPost, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, 2},
		{http.MethodPost, io.ErrUnexpectedEOF, 1},
		{http.MethodGet, context.Canceled, 1},
	} {
		d2 := New(Config{})
		d2.apiRateInterval, d2.authRetryDelay = 0, 0
		calls := 0
		d2.accountClient.SetTransport(accountRT(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, tc.failure
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"sub":"u1"}`)), Request: r}, nil
		}))
		var out userMeResp
		if err := d2.requestAccount(ctx, "test", tc.method, "/v1/test", "", nil, &out); calls != tc.wantCalls || (err == nil) != (tc.wantCalls == 2) {
			t.Errorf("%s %v -> calls=%d err=%v", tc.method, tc.failure, calls, err)
		}
	}
}

func TestQRClientGenerateAndPoll(t *testing.T) {
	pollCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/device/code" {
			writeTestJSON(w, map[string]any{"device_code": "dev-1", "verification_uri_complete": "https://account.guangyapan.com/device?code=abc", "interval": 7, "expires_in": 180})
			return
		}
		pollCalls++
		if pollCalls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			writeTestJSON(w, map[string]any{"error": "authorization_pending"})
			return
		}
		writeTestJSON(w, map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 7200})
	}))
	defer srv.Close()

	ctx := context.Background()
	c := NewQRClient(QRConfig{AccountBaseURL: srv.URL, Now: func() time.Time { return time.Unix(1700000000, 0) }})
	s, err1 := c.Generate(ctx)
	p1, err2 := c.Poll(ctx, "dev-1")
	p2, err3 := c.Poll(ctx, "dev-1")
	if err1 != nil || s.DeviceCode != "dev-1" || s.IntervalSeconds != 7 || !strings.HasPrefix(s.QRImageDataURL, "data:image/png;base64,") ||
		err2 != nil || p1.State != "pending" || err3 != nil || p2.State != "success" || p2.AccessToken != "a1" || p2.RefreshToken != "r1" {
		t.Fatalf("qr s=%+v p1=%+v p2=%+v errs=%v/%v/%v", s, p1, p2, err1, err2, err3)
	}
}
