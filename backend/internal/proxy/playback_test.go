package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

type uaPlaybackDrive struct {
	drives.Drive
	mu      sync.Mutex
	calls   map[string]int
	started chan string
	unblock chan struct{}
}

func (d *uaPlaybackDrive) Kind() string { return "googledrive" }
func (d *uaPlaybackDrive) PlaybackSourcesWithUserAgent(ctx context.Context, file, ua string) ([]drives.PlaybackSource, error) {
	d.mu.Lock()
	d.calls[file+"/"+ua]++
	d.mu.Unlock()
	if d.started != nil {
		d.started <- ua
	}
	if d.unblock != nil {
		select {
		case <-d.unblock:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []drives.PlaybackSource{{ID: "cloud-22", Kind: "transcoded", Protocol: "file", Status: "ready", Link: &drives.StreamLink{
		URL: "https://media.example/movie?ua=" + url.QueryEscape(ua), Headers: http.Header{"User-Agent": {ua}}, Expires: time.Now().Add(time.Hour), ClientRedirectSafe: true,
	}, FileRelay: &drives.FileRelay{AllowedHosts: []string{"media.example"}}}}, nil
}

type playbackTestDrive struct {
	drives.Drive
	calls       atomic.Int32
	prepares    atomic.Int32
	result      []drives.PlaybackSource
	started     chan struct{}
	unblock     chan struct{}
	prepStarted chan struct{}
	prepUnblock chan struct{}
}

func (d *playbackTestDrive) Kind() string { return "wopan" }
func (d *playbackTestDrive) PlaybackSources(ctx context.Context, _ string) ([]drives.PlaybackSource, error) {
	if d.calls.Add(1) == 1 && d.started != nil {
		close(d.started)
	}
	if d.unblock != nil {
		select {
		case <-d.unblock:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return d.result, nil
}
func (d *playbackTestDrive) PreparePlayback(ctx context.Context, _ string) ([]drives.PlaybackSource, error) {
	if d.prepares.Add(1) == 1 && d.prepStarted != nil {
		close(d.prepStarted)
	}
	select {
	case <-d.prepUnblock:
		return []drives.PlaybackSource{{ID: "cloud", Kind: "transcoded", Protocol: "hls", Status: "ready", Link: &drives.StreamLink{URL: "https://ready.example/index.m3u8"}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type observedPlaybackWait struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedPlaybackWait) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func awaitPlayback[T any](t *testing.T, ch <-chan T, event string) (value T) {
	t.Helper()
	select {
	case value = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", event)
	}
	return value
}

func TestPlaybackCacheUAScopingInflightAndInvalidation(t *testing.T) {
	// UA-scoped caching, refresh, and credential invalidation.
	d := &uaPlaybackDrive{calls: map[string]int{}}
	reg := NewRegistry()
	reg.Set("google", d)
	p := New(reg)
	ctx := context.Background()
	for range 2 {
		if s, err := p.PlaybackSources(ctx, "google", "one", "ua-a", false); err != nil || s[0].Link.Headers.Get("User-Agent") != "ua-a" {
			t.Fatalf("ua-a = %+v %v", s, err)
		}
		_, _ = p.PlaybackSources(ctx, "google", "one", "ua-b", false)
	}
	_, _ = p.PlaybackSources(ctx, "google", "one", "ua-a", true)
	if d.calls["one/ua-a"] != 2 || d.calls["one/ua-b"] != 1 {
		t.Fatalf("UA refresh crossed boundaries: %v", d.calls)
	}
	p.InvalidateDriveLinks("google")
	_, _ = p.PlaybackSources(ctx, "google", "one", "ua-a", false)
	if d.calls["one/ua-a"] != 3 {
		t.Fatalf("invalidation kept UA cache: %v", d.calls)
	}

	t.Run("only matching user agents share an inflight request", func(t *testing.T) {
		d := &uaPlaybackDrive{calls: map[string]int{}, started: make(chan string, 3), unblock: make(chan struct{})}
		reg.Set("g2", d)
		release := sync.OnceFunc(func() { close(d.unblock) })
		defer release()
		errs := make(chan error, 3)
		resolve := func(ctx context.Context, ua string) {
			_, err := p.PlaybackSources(ctx, "g2", "f", ua, false)
			errs <- err
		}
		go resolve(t.Context(), "a")
		awaitPlayback(t, d.started, "first resolution")
		joined := &observedPlaybackWait{Context: t.Context(), waiting: make(chan struct{})}
		go resolve(joined, "a")
		awaitPlayback(t, joined.waiting, "second viewer to join")
		go resolve(t.Context(), "b")
		if ua := awaitPlayback(t, d.started, "independent resolution for UA b"); ua != "b" {
			t.Fatalf("unexpected concurrent UA: %q", ua)
		}
		release()
		for range 3 {
			if err := awaitPlayback(t, errs, "playback result"); err != nil {
				t.Fatal(err)
			}
		}
		if d.calls["f/a"] != 1 || d.calls["f/b"] != 1 {
			t.Fatalf("inflight calls = %v", d.calls)
		}
	})

	// Drive invalidation discards older inflight resolution; processing/negative sources use short TTL.
	old := &playbackTestDrive{result: []drives.PlaybackSource{{ID: "cloud", Status: "ready", Link: &drives.StreamLink{URL: "https://old.example/m3u8"}}}, started: make(chan struct{}), unblock: make(chan struct{})}
	reg.Set("wo", old)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = p.PlaybackSources(ctx, "wo", "f", "", false) }()
	awaitPlayback(t, old.started, "old drive resolution")
	p.InvalidateDrive("wo")
	fresh := &playbackTestDrive{result: []drives.PlaybackSource{{ID: "cloud", Status: "ready", Link: &drives.StreamLink{URL: "https://new.example/m3u8"}}, {ID: "low", Status: "processing"}}}
	reg.Set("wo", fresh)
	_, _ = p.PlaybackSources(ctx, "wo", "f", "", false)
	close(old.unblock)
	awaitPlayback(t, done, "invalidated drive result")
	if links, err := p.PlaybackSources(ctx, "wo", "f", "", false); err != nil || links[0].Link.URL != "https://new.example/m3u8" || time.Until(p.playbackCache["wo/f"].until) > 11*time.Second {
		t.Fatalf("stale result or long TTL: links=%+v err=%v", links, err)
	}
}

func TestPreparationCoalescesSurvivesCancellationAndReplacesQueryCache(t *testing.T) {
	d := &playbackTestDrive{
		result:      []drives.PlaybackSource{{ID: "cloud", Status: "processing"}},
		prepStarted: make(chan struct{}), prepUnblock: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(d.prepUnblock) })
	defer release()
	reg := NewRegistry()
	reg.Set("115", d)
	p := New(reg)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	sources, err := p.PlaybackSources(ctx, "115", "file", "", false)
	if err != nil || len(sources) != 1 || sources[0].Status != "processing" || d.prepares.Load() != 0 {
		t.Fatalf("initial sources=%+v err=%v prepares=%d", sources, err, d.prepares.Load())
	}
	cctx, cancel := context.WithCancel(ctx)
	first := make(chan error, 1)
	go func() { _, err := p.PreparePlaybackSources(cctx, "115", "file"); first <- err }()
	awaitPlayback(t, d.prepStarted, "playback preparation")
	cancel()
	if err := awaitPlayback(t, first, "first caller cancellation"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	second := make(chan error, 1)
	waitCtx := &observedPlaybackWait{Context: ctx, waiting: make(chan struct{})}
	go func() { _, err := p.PreparePlaybackSources(waitCtx, "115", "file"); second <- err }()
	awaitPlayback(t, waitCtx.waiting, "second caller to join preparation")
	release()
	if err := awaitPlayback(t, second, "preparation result"); err != nil {
		t.Fatal(err)
	}
	sources, err = p.PlaybackSources(ctx, "115", "file", "", false)
	if err != nil || len(sources) != 1 || sources[0].Link == nil || sources[0].Link.URL != "https://ready.example/index.m3u8" || d.calls.Load() != 1 || d.prepares.Load() != 1 {
		t.Fatalf("sources=%+v err=%v queries=%d prepares=%d", sources, err, d.calls.Load(), d.prepares.Load())
	}
}

func filePlaybackProxy(rawURL string) (*Proxy, *playbackTestDrive) {
	u, _ := url.Parse(rawURL)
	d := &playbackTestDrive{result: []drives.PlaybackSource{{
		ID: "cloud-22", Kind: "transcoded", Protocol: "file", Status: "ready", MediaType: "video/mp4",
		Link:      &drives.StreamLink{URL: rawURL, Expires: time.Now().Add(time.Hour)},
		FileRelay: &drives.FileRelay{AllowedHosts: []string{u.Host}},
	}}}
	r := NewRegistry()
	r.Set("google", d)
	return New(r), d
}

func TestPlaybackFileRelaysRangesHeadAndRedirectsOnlyWhenSafe(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Query().Get("sig") != "upstream" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("viewer credentials or query leaked upstream")
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Set-Cookie", "secret=value")
		if r.Header.Get("Range") == "bytes=99-" {
			w.Header().Set("Content-Range", "bytes */10")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", "bytes 2-4/10")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("234"))
		}
	}))
	defer upstream.Close()
	p, d := filePlaybackProxy(upstream.URL + "/movie?sig=upstream")
	d.result[0].Link.Headers = http.Header{"User-Agent": {"browser-a"}}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r := httptest.NewRequest(method, "/p/playback/video/cloud-22?sig=attacker", nil)
		r.Header.Set("Range", "bytes=2-4")
		r.Header.Set("Cookie", "vs_admin=secret")
		r.Header.Set("Authorization", "site-secret")
		w := httptest.NewRecorder()
		p.ServePlaybackFile(w, r, "google", "file", "cloud-22")
		if w.Code != 206 || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" || (method == "GET" && w.Body.String() != "234") || (method == "HEAD" && w.Body.Len() != 0) {
			t.Fatalf("%s: %d %q", method, w.Code, w.Body.String())
		}
	}
	r416 := httptest.NewRequest(http.MethodGet, "/p/playback/video/cloud-22", nil)
	r416.Header.Set("Range", "bytes=99-")
	w416 := httptest.NewRecorder()
	p.ServePlaybackFile(w416, r416, "google", "file", "cloud-22")
	if w416.Code != 416 {
		t.Fatalf("416 status = %d", w416.Code)
	}

	// ClientRedirectSafe redirects only on matching UA and without forced relay or extra server headers.
	d.result[0].Link.ClientRedirectSafe = true
	call := func(path, ua string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("User-Agent", ua)
		w := httptest.NewRecorder()
		p.ServePlaybackFile(w, r, "google", "file", "cloud-22")
		return w
	}
	if w := call("/p/playback/video/cloud-22", "browser-a"); w.Code != 302 || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("safe redirect = %d", w.Code)
	}
	if w := call("/p/playback/video/cloud-22?tripleScreenRelay=1", "browser-a"); w.Code != 206 {
		t.Fatalf("forced relay = %d", w.Code)
	}
	if w := call("/p/playback/video/cloud-22", "browser-b"); w.Code != 206 {
		t.Fatalf("mismatched UA redirected: %d", w.Code)
	}
	d.result[0].Link.Headers.Set("X-Required", "server-only")
	if w := call("/p/playback/video/cloud-22", "browser-a"); w.Code != 206 {
		t.Fatalf("server header dropped: %d", w.Code)
	}
}

func TestPlaybackFileSecurityExpiryCancellationAndTruncation(t *testing.T) {
	// Rejects unsafe redirects, disallowed hosts, and account headers.
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unsafe destination fetched") }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer origin.Close()
	for _, mode := range []string{"redirect", "host", "credential"} {
		p, d := filePlaybackProxy(origin.URL)
		if mode == "host" {
			d.result[0].FileRelay.AllowedHosts = []string{"safe.example"}
		}
		if mode == "credential" {
			d.result[0].Link.Headers = http.Header{"authorization": []string{"account-secret"}}
		}
		w := httptest.NewRecorder()
		p.ServePlaybackFile(w, httptest.NewRequest("GET", "/p/playback/video/cloud-22", nil), "google", "file", "cloud-22")
		if w.Code != 502 || strings.Contains(w.Body.String(), "account-secret") {
			t.Fatalf("%s: %d %s", mode, w.Code, w.Body.String())
		}
	}

	// Signed 403 maps to 410 playback_source_expired without leaking upstream body.
	expSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte("signed-secret"))
	}))
	defer expSrv.Close()
	pExp, _ := filePlaybackProxy(expSrv.URL)
	wExp := httptest.NewRecorder()
	pExp.ServePlaybackFile(wExp, httptest.NewRequest("GET", "/p/playback/video/cloud-22", nil), "google", "file", "cloud-22")
	var payload map[string]string
	_ = json.Unmarshal(wExp.Body.Bytes(), &payload)
	if wExp.Code != 410 || payload["code"] != "playback_source_expired" || strings.Contains(wExp.Body.String(), "signed-secret") {
		t.Fatalf("signed expiry = %d %s", wExp.Code, wExp.Body.String())
	}

	// Truncated media aborts instead of completing cleanly.
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("123"))
	}))
	defer truncSrv.Close()
	pTrunc, _ := filePlaybackProxy(truncSrv.URL)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pTrunc.ServePlaybackFile(w, r, "google", "file", "cloud-22")
	}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("truncated media completed")
	}

	// Caller cancellation stops upstream stream.
	started, stopped := make(chan struct{}), make(chan struct{})
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done(); close(stopped) }))
	defer hangSrv.Close()
	pHang, _ := filePlaybackProxy(hangSrv.URL)
	sHang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pHang.ServePlaybackFile(w, r, "google", "file", "cloud-22")
	}))
	defer sHang.Close()
	defer hangSrv.CloseClientConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", sHang.URL, nil)
	go func() {
		if r, e := sHang.Client().Do(req); e == nil && r != nil {
			_ = r.Body.Close()
		}
	}()
	awaitPlayback(t, started, "upstream file request")
	cancel()
	awaitPlayback(t, stopped, "upstream file cancellation")
}
