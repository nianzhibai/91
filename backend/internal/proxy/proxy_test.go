package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/googledrive"
)

type proxyStatusUpdate struct{ driveID, status, lastError string }

type fakeStreamDrive struct {
	drives.Drive
	kind                 string
	url                  string
	headers              http.Header
	passThroughRedirects bool
	redirectSafe         bool
	results              []struct {
		url string
		err error
	}
	calls int
}

func (d *fakeStreamDrive) Kind() string { return d.kind }
func (d *fakeStreamDrive) ID() string   { return d.kind }
func (d *fakeStreamDrive) StreamURL(context.Context, string) (*drives.StreamLink, error) {
	idx := d.calls
	d.calls++
	if len(d.results) > 0 {
		if idx >= len(d.results) {
			idx = len(d.results) - 1
		}
		if r := d.results[idx]; r.err != nil {
			return nil, r.err
		} else {
			return &drives.StreamLink{URL: r.url, Headers: d.headers.Clone(), Expires: time.Now().Add(time.Minute), ClientRedirectSafe: d.redirectSafe}, nil
		}
	}
	return &drives.StreamLink{
		URL: d.url, Headers: d.headers.Clone(), Expires: time.Now().Add(10 * time.Minute),
		PassThroughRedirects: d.passThroughRedirects, ClientRedirectSafe: d.redirectSafe,
	}, nil
}

type fakeUAStreamDrive struct {
	drives.Drive
	kind  string
	calls []string
}

func (d *fakeUAStreamDrive) Kind() string { return d.kind }
func (d *fakeUAStreamDrive) ID() string   { return "ua-fake" }
func (d *fakeUAStreamDrive) StreamURL(ctx context.Context, fileID string) (*drives.StreamLink, error) {
	return d.StreamURLWithHeader(ctx, fileID, nil)
}
func (d *fakeUAStreamDrive) StreamURLWithHeader(_ context.Context, fileID string, header http.Header) (*drives.StreamLink, error) {
	ua := header.Get("User-Agent")
	d.calls = append(d.calls, fileID+"/"+ua)
	return &drives.StreamLink{URL: "https://cdn.example/" + fileID + "?ua=" + ua, Headers: http.Header{"User-Agent": {ua}}, Expires: time.Now().Add(time.Minute), ClientRedirectSafe: true}, nil
}

func TestServeStreamRedirectRelayUAScopingAndLocalFile(t *testing.T) {
	// UA-scoped drive (p115) redirects with no-referrer, shares cache with WarmStreamLink, and isolates per UA.
	reg := NewRegistry()
	uaDrv := &fakeUAStreamDrive{kind: "p115"}
	reg.Set("115", uaDrv)
	p := New(reg)
	warm := func(file, ua string) {
		t.Helper()
		if err := p.WarmStreamLink(t.Context(), "115", file, http.Header{"User-Agent": {ua}}); err != nil {
			t.Fatal(err)
		}
	}
	warm("file-1", "Browser-A")
	for _, ua := range []string{"Browser-A", "Browser-B", "Browser-A"} {
		req := httptest.NewRequest(http.MethodGet, "/p/stream/115/file-1", nil)
		req.Header.Set("User-Agent", ua)
		rr := httptest.NewRecorder()
		p.ServeStream(rr, req, "115", "file-1")
		if rr.Code != http.StatusFound || rr.Header().Get("Location") != "https://cdn.example/file-1?ua="+ua || rr.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("ua=%s: %d %v", ua, rr.Code, rr.Header())
		}
	}
	if len(uaDrv.calls) != 2 {
		t.Fatalf("UA-scoped calls = %v, want 2", uaDrv.calls)
	}

	// Refreshing one original link must leave other viewers and files cached.
	warm("file-2", "Browser-A")
	uaDrv.calls = nil
	p.InvalidateStreamLink("115", "file-1", http.Header{"User-Agent": {"Browser-A"}})
	warm("file-1", "Browser-A")
	warm("file-1", "Browser-B")
	warm("file-2", "Browser-A")
	if !slices.Equal(uaDrv.calls, []string{"file-1/Browser-A"}) {
		t.Fatalf("resolved after refresh = %v, want only file-1/Browser-A", uaDrv.calls)
	}

	// Non-UA-scoped redirectable drive (pikpak) reuses link across UAs.
	simpleDrv := &fakeStreamDrive{kind: "pikpak", url: "https://cdn.pikpak.example/file-1", redirectSafe: true}
	reg.Set("pikpak", simpleDrv)
	for _, ua := range []string{"Browser-A", "Browser-B"} {
		req := httptest.NewRequest(http.MethodGet, "/p/stream/pikpak/file-1", nil)
		req.Header.Set("User-Agent", ua)
		rr := httptest.NewRecorder()
		p.ServeStream(rr, req, "pikpak", "file-1")
		if rr.Code != http.StatusFound {
			t.Fatalf("pikpak status = %d", rr.Code)
		}
	}
	if simpleDrv.calls != 1 {
		t.Fatalf("pikpak calls = %d, want 1", simpleDrv.calls)
	}

	// tripleScreenRelay=1 forces relay unless SetAllowForcedRelay(false).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer upstream.Close()
	reg.Set("relay", &fakeStreamDrive{kind: "p115", url: upstream.URL + "/video.mp4", redirectSafe: true})
	rr := httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/relay/f?tripleScreenRelay=1", nil), "relay", "f")
	if rr.Code != http.StatusOK || rr.Body.String() != "video-bytes" {
		t.Fatalf("forced relay = %d %q", rr.Code, rr.Body.String())
	}
	p.SetAllowForcedRelay(false)
	rr = httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/relay/f?tripleScreenRelay=1", nil), "relay", "f")
	if rr.Code != http.StatusFound {
		t.Fatalf("disabled forced relay = %d", rr.Code)
	}

	// Local file Range serving & path/redirect safety helpers.
	localFile := filepath.Join(t.TempDir(), "video.mp4")
	_ = os.WriteFile(localFile, []byte("0123456789"), 0o644)
	reg.Set("local", &fakeStreamDrive{kind: "localstorage", url: localFile})
	req := httptest.NewRequest(http.MethodGet, "/p/stream/local/f", nil)
	req.Header.Set("Range", "bytes=2-5")
	rr = httptest.NewRecorder()
	p.ServeStream(rr, req, "local", "f")
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" {
		t.Fatalf("local range = %d %q", rr.Code, rr.Body.String())
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{{`E:\videos\file.mp4`, true}, {`d:/file.mp4`, true}, {`/mnt/v.mp4`, runtime.GOOS != "windows"}, {`http://a/b`, false}, {`E:file.mp4`, false}} {
		u, _ := url.Parse(tc.raw)
		if _, got := localFilePath(u, tc.raw); got != tc.want {
			t.Fatalf("localFilePath(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	if clientRedirectSafe(nil) || clientRedirectSafe(&drives.StreamLink{URL: "javascript:alert(1)", ClientRedirectSafe: true}) ||
		clientRedirectSafe(&drives.StreamLink{URL: "/rel", ClientRedirectSafe: true}) ||
		!clientRedirectSafe(&drives.StreamLink{URL: "https://cdn.example/f", ClientRedirectSafe: true}) {
		t.Fatal("clientRedirectSafe mismatch")
	}
}

func TestServeStreamWebDAVProxyAndRedirectSafety(t *testing.T) {
	// Direct proxy keeps WebDAV auth headers server-side and forwards Range.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic dmlkZW86c2VjcmV0" || r.Header.Get("Range") != "bytes=2-5" {
			t.Errorf("bad webdav upstream headers: %v", r.Header)
		}
		w.Header().Set("Content-Range", "bytes 2-5/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "2345")
	}))
	defer upstream.Close()
	reg := NewRegistry()
	reg.Set("dav", &fakeStreamDrive{kind: "webdav", url: upstream.URL + "/v.mp4", headers: http.Header{"Authorization": {"Basic dmlkZW86c2VjcmV0"}}})
	p := New(reg)
	req := httptest.NewRequest(http.MethodGet, "/p/stream/dav/v.mp4", nil)
	req.Header.Set("Range", "bytes=2-5")
	rr := httptest.NewRecorder()
	p.ServeStream(rr, req, "dav", "/v.mp4")
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "2345" || rr.Header().Get("Location") != "" {
		t.Fatalf("webdav proxy = %d %q loc=%q", rr.Code, rr.Body.String(), rr.Header().Get("Location"))
	}

	// Pass-through 302 relays safe HTTPS redirect without leaking auth/cookies, and rejects file:// redirects.
	targetURL := "https://cdn.example/signed/video.mp4"
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", targetURL)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirectSrv.Close()
	reg.Set("dav302", &fakeStreamDrive{kind: "webdav", url: redirectSrv.URL + "/v.mp4", passThroughRedirects: true, headers: http.Header{"Authorization": {"Basic secret"}, "Cookie": {"s=1"}}})
	rr = httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/dav302/v.mp4", nil), "dav302", "/v.mp4")
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != targetURL || rr.Header().Get("Referrer-Policy") != "no-referrer" || rr.Header().Get("Authorization") != "" || rr.Header().Get("Set-Cookie") != "" {
		t.Fatalf("webdav 302 = %d %v", rr.Code, rr.Header())
	}
	targetURL = "file:///etc/passwd"
	rr = httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/dav302/v.mp4", nil), "dav302", "/v.mp4")
	if rr.Code != http.StatusFailedDependency {
		t.Fatalf("unsafe webdav redirect = %d, want 424", rr.Code)
	}
}

func TestServeStreamErrorsStatusRecoveryAndProviderClassification(t *testing.T) {
	// Failure -> recovery status reporting coalesces repeated successes.
	reg := NewRegistry()
	reg.Set("gyp", &fakeStreamDrive{kind: "guangyapan", redirectSafe: true, results: []struct {
		url string
		err error
	}{
		{err: errors.New("invalid_grant: invalidate refresh token")},
		{url: "https://cdn.example/v.mp4"},
	}})
	p := New(reg)
	var updates []proxyStatusUpdate
	p.SetStreamStatusReporter(func(id, st, err string) { updates = append(updates, proxyStatusUpdate{id, st, err}) })
	for i := range 3 {
		rr := httptest.NewRecorder()
		p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/gyp/f", nil), "gyp", "f")
		if (i == 0 && rr.Code != http.StatusFailedDependency) || (i > 0 && rr.Code != http.StatusFound) {
			t.Fatalf("req %d = %d", i, rr.Code)
		}
	}
	if len(updates) != 2 || updates[0].status != "error" || updates[1].status != "ok" {
		t.Fatalf("updates = %+v", updates)
	}

	// Missing file does not mark whole drive unhealthy; upstream 401 and init errors report auth failure.
	reg.Set("115", &fakeStreamDrive{kind: "p115", results: []struct {
		url string
		err error
	}{{err: os.ErrNotExist}}})
	updates = nil
	rr := httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/115/missing", nil), "115", "missing")
	var payload streamErrorResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &payload)
	if rr.Code != http.StatusFailedDependency || payload.Code != "drive_source_not_found" || len(updates) != 1 || updates[0].status != "ok" {
		t.Fatalf("missing file = %d %+v updates=%+v", rr.Code, payload, updates)
	}

	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "expired", http.StatusUnauthorized) }))
	defer unauthSrv.Close()
	reg.Set("quark", &fakeStreamDrive{kind: "quark", url: unauthSrv.URL + "/v.mp4"})
	rr = httptest.NewRecorder()
	p.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/quark/f", nil), "quark", "f")
	_ = json.Unmarshal(rr.Body.Bytes(), &payload)
	if rr.Code != http.StatusFailedDependency || payload.Code != "drive_auth_failed" {
		t.Fatalf("upstream 401 = %d %+v", rr.Code, payload)
	}

	// ProviderError classification works for both runtime and init errors.
	for _, tc := range []struct {
		kind drives.ProviderErrorKind
		code string
	}{
		{drives.ProviderErrorAuth, "drive_auth_failed"},
		{drives.ProviderErrorUnavailable, "drive_upstream_unavailable"},
		{drives.ProviderErrorOther, "drive_stream_failed"},
	} {
		p2 := New(NewRegistry())
		p2.SetDriveInitError("g", "guangyapan", fmt.Errorf("init: %w", &drives.ProviderError{Kind: tc.kind, Err: errors.New("refresh_token failed")}))
		rr := httptest.NewRecorder()
		p2.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/g/f", nil), "g", "f")
		_ = json.Unmarshal(rr.Body.Bytes(), &payload)
		if rr.Code != http.StatusFailedDependency || payload.Code != tc.code {
			t.Fatalf("%s: %d %+v", tc.kind, rr.Code, payload)
		}
	}
}

type blockingInflightDrive struct {
	drives.Drive
	mu          sync.Mutex
	calls       int
	ignoreCtx   bool
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	firstDone   chan struct{}
}

func (d *blockingInflightDrive) Kind() string { return "onedrive" }
func (d *blockingInflightDrive) ID() string   { return "blk" }
func (d *blockingInflightDrive) StreamURL(ctx context.Context, _ string) (*drives.StreamLink, error) {
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.mu.Unlock()
	if call == 1 {
		close(d.started)
		if d.ignoreCtx {
			<-d.release
			close(d.firstDone)
			return &drives.StreamLink{URL: "https://cdn.example/stale.mp4", Expires: time.Now().Add(10 * time.Minute)}, nil
		}
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &drives.StreamLink{URL: "https://cdn.example/fresh.mp4", Expires: time.Now().Add(10 * time.Minute)}, nil
}

func TestLinkCacheExpiryCoalescingAndTimeoutEviction(t *testing.T) {
	// Cache reuses valid links and refreshes past maxAge or expiry safety margin.
	reg := NewRegistry()
	drv := &fakeStreamDrive{kind: "onedrive", url: "https://cdn.example/fresh.mp4"}
	reg.Set("od", drv)
	p := New(reg)
	now := time.Now()
	p.cache["od/f"] = cachedLink{link: &drives.StreamLink{URL: "https://cdn.example/cached.mp4", Expires: now.Add(10 * time.Minute)}, fetched: now.Add(-time.Minute), used: now.Add(-time.Minute)}
	if link, err := p.getLink(context.Background(), drv, "od", "f", nil); err != nil || link.URL != "https://cdn.example/cached.mp4" || drv.calls != 0 {
		t.Fatalf("cache hit failed: %+v err=%v calls=%d", link, err, drv.calls)
	}
	p.cache["od/f"] = cachedLink{link: &drives.StreamLink{URL: "https://cdn.example/stale.mp4", Expires: now.Add(linkCacheExpiryMargin / 2)}, fetched: now, used: now}
	if link, err := p.getLink(context.Background(), drv, "od", "f", nil); err != nil || link.URL != "https://cdn.example/fresh.mp4" || drv.calls != 1 {
		t.Fatalf("expiry refresh failed: %+v err=%v calls=%d", link, err, drv.calls)
	}

	// Concurrent callers coalesce into one provider call.
	blk := &blockingInflightDrive{started: make(chan struct{}), release: make(chan struct{})}
	reg.Set("blk", blk)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() { defer wg.Done(); _ = p.WarmStreamLink(context.Background(), "blk", "f", nil) }()
	}
	awaitPlayback(t, blk.started, "first stream link resolution")
	close(blk.release)
	wg.Wait()
	if blk.calls != 1 {
		t.Fatalf("coalesced calls = %d, want 1", blk.calls)
	}

	// Timeout evicts hung inflight driver so subsequent callers succeed.
	hung := &blockingInflightDrive{ignoreCtx: true, started: make(chan struct{}), release: make(chan struct{}), firstDone: make(chan struct{})}
	t.Cleanup(func() { hung.releaseOnce.Do(func() { close(hung.release) }) })
	reg.Set("hung", hung)
	p.resolveTimeout = 40 * time.Millisecond
	if err := p.WarmStreamLink(context.Background(), "hung", "f", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v", err)
	}
	if link, err := p.getLink(context.Background(), hung, "hung", "f", nil); err != nil || link.URL != "https://cdn.example/fresh.mp4" || hung.calls != 2 {
		t.Fatalf("post-timeout getLink = %+v err=%v calls=%d", link, err, hung.calls)
	}
	hung.releaseOnce.Do(func() { close(hung.release) })
	awaitPlayback(t, hung.firstDone, "timed-out driver to finish")
}

func TestGoogleDriveMediaTokenRefreshAndErrorClassification(t *testing.T) {
	// Token refresh on cached 401 without exposing Authorization to browser.
	var expired atomic.Bool
	var metadata, media, refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"new-access"}`))
			return
		}
		if r.URL.Query().Get("alt") != "media" {
			metadata.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"file","name":"movie.mp4","size":"10"}`))
			return
		}
		media.Add(1)
		if expired.Load() && r.Header.Get("Authorization") != "Bearer new-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 2-4/10")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("234"))
	}))
	defer upstream.Close()
	reg := NewRegistry()
	reg.Set("google", googledrive.New(googledrive.Config{
		ID: "google", AccessToken: "old-access", RefreshToken: "refresh", ClientID: "c", ClientSecret: "s",
		APIBaseURL: upstream.URL + "/drive/v3", OAuthURL: upstream.URL + "/token",
	}))
	p := New(reg)
	_ = p.WarmStreamLink(context.Background(), "google", "file", nil)
	for i := range 2 {
		expired.Store(i > 0)
		req := httptest.NewRequest(http.MethodGet, "/p/stream/google/file", nil)
		req.Header.Set("Range", "bytes=2-4")
		rr := httptest.NewRecorder()
		p.ServeStream(rr, req, "google", "file")
		if rr.Code != http.StatusPartialContent || rr.Body.String() != "234" || rr.Header().Get("Authorization") != "" {
			t.Fatalf("req %d: %d %q", i, rr.Code, rr.Body.String())
		}
	}
	if metadata.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("metadata=%d refreshes=%d", metadata.Load(), refreshes.Load())
	}

	// Rate-limit cooldown, auth, and missing file classifications.
	for _, tc := range []struct {
		status     int
		body       string
		retryAfter string
		code       string
		cooldown   bool
	}{
		{http.StatusForbidden, `{"error":{"code":403,"errors":[{"reason":"downloadQuotaExceeded"}]}}`, "", "drive_rate_limited", true},
		{http.StatusTooManyRequests, "busy", "120", "drive_rate_limited", true},
		{http.StatusForbidden, `{"error":{"code":403,"message":"Insufficient permissions"}}`, "", "drive_auth_failed", false},
		{http.StatusNotFound, `{"error":{"code":404,"message":"File not found"}}`, "", "drive_source_not_found", false},
	} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("alt") != "media" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"file"}`))
				return
			}
			hits.Add(1)
			if tc.retryAfter != "" {
				w.Header().Set("Retry-After", tc.retryAfter)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		r2 := NewRegistry()
		r2.Set("g", googledrive.New(googledrive.Config{ID: "g", AccessToken: "a", APIBaseURL: srv.URL + "/drive/v3"}))
		p2 := New(r2)
		for i := range 2 {
			rr := httptest.NewRecorder()
			p2.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/p/stream/g/file", nil), "g", "file")
			var out streamErrorResponse
			_ = json.Unmarshal(rr.Body.Bytes(), &out)
			if rr.Code != http.StatusFailedDependency || out.Code != tc.code {
				t.Fatalf("%s: %d %+v", tc.code, rr.Code, out)
			}
			if i > 0 && tc.cooldown {
				if sec, err := strconv.Atoi(rr.Header().Get("Retry-After")); err != nil || sec <= 0 {
					t.Fatalf("missing cooldown Retry-After: %q", rr.Header().Get("Retry-After"))
				}
			}
		}
		srv.Close()
		wantHits := int32(2)
		if tc.cooldown {
			wantHits = 1
		}
		if hits.Load() != wantHits {
			t.Fatalf("%s hits=%d want=%d", tc.code, hits.Load(), wantHits)
		}
	}
}

func TestStreamSourceObservationsLifecycle(t *testing.T) {
	p := New(NewRegistry())
	id := uuid.NewString()
	p.observeStreamURLSource("drive", "file", id, "quark-raw")
	if p.ObservedStreamURLSource("other", "file", id) != "" || p.ObservedStreamURLSource("drive", "file", id) != "quark-raw" {
		t.Fatal("observation scoping mismatch")
	}
	p.InvalidateDriveLinks("drive")
	if p.ObservedStreamURLSource("drive", "file", id) != "quark-raw" {
		t.Fatal("cookie rotation dropped observation")
	}
	p.observedURLSources[streamObservationKey{"drive", "file", id}] = observedURLSource{source: "quark-raw", used: time.Now().Add(-streamObservationTTL)}
	if p.ObservedStreamURLSource("drive", "file", id) != "" {
		t.Fatal("expired observation retained")
	}
	for range linkCacheMaxEntries + 1 {
		p.observeStreamURLSource("drive", "file", uuid.NewString(), "quark-raw")
	}
	if len(p.observedURLSources) != linkCacheMaxEntries {
		t.Fatalf("unbounded observations: %d", len(p.observedURLSources))
	}
	p.InvalidateDrive("drive")
	if len(p.observedURLSources) != 0 {
		t.Fatal("remount retained observations")
	}
}
