package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func testHLSSource(rawURL, playlist string) drives.PlaybackSource {
	u, _ := url.Parse(rawURL)
	return drives.PlaybackSource{
		ID: "cloud", Protocol: "hls", Status: "ready",
		Link:  &drives.StreamLink{URL: rawURL, Headers: http.Header{"User-Agent": {"provider-ua"}, "Referer": {"https://115.com/"}}, Expires: time.Now().Add(time.Minute)},
		Relay: &drives.HLSRelay{Playlist: playlist, AllowedHosts: []string{u.Host}},
	}
}

func serveTestHLS(p *Proxy, id, resource string, headers http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/p/hls/video/"+id+"/"+resource, nil)
	r.Header = headers
	w := httptest.NewRecorder()
	p.ServeHLS(w, r, "drive", "file", id, resource)
	return w
}

func TestHLSRelaysNestedPlaylistsKeysMapsAndRangesWithFixedHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "provider-ua" || r.Referer() != "https://115.com/" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("wrong upstream headers: %v", r.Header)
		}
		switch r.URL.Path {
		case "/nested/video.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"../key?signature=secret\"\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:6,\n../segment?signature=secret\n#EXT-X-ENDLIST\n")
		case "/segment":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Range", "bytes 1-3/5")
			w.Header().Set("Content-Length", "3")
			w.Header().Set("Set-Cookie", "provider=secret")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "123")
		case "/key", "/nested/init":
			_, _ = io.WriteString(w, "key-or-map")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	p := New(NewRegistry())
	source := testHLSSource(upstream.URL+"/master.m3u8", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nnested/video.m3u8?signed=child\n")
	id, _, err := p.StartHLSPlayback("drive", "file", source)
	if err != nil {
		t.Fatal(err)
	}
	root := serveTestHLS(p, id, "index.m3u8", nil)
	if root.Code != 200 || strings.Contains(root.Body.String(), upstream.URL) {
		t.Fatalf("master = %d %s", root.Code, root.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(root.Body.String()), "\n")
	childID := lines[len(lines)-1][strings.LastIndex(lines[len(lines)-1], "/")+1:]
	child := serveTestHLS(p, id, childID, http.Header{"Cookie": {"vs_admin=secret"}, "Authorization": {"Bearer viewer"}, "User-Agent": {"viewer-ua"}})
	if child.Code != 200 || strings.Contains(child.Body.String(), "signature=secret") || child.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("child = %d %s", child.Code, child.Body.String())
	}
	resources := map[string]string{}
	for key, target := range p.hlsSessions[id].resources {
		resources[target.Path] = key
	}
	for _, path := range []string{"/key", "/nested/init", "/segment"} {
		rr := serveTestHLS(p, id, resources[path], http.Header{"Range": {"bytes=1-3"}, "If-Range": {"v1"}})
		if path == "/segment" {
			if rr.Code != 206 || rr.Body.String() != "123" || rr.Header().Get("Set-Cookie") != "" {
				t.Fatalf("segment = %d %s", rr.Code, rr.Body.String())
			}
		} else if rr.Code != 200 || rr.Body.String() != "key-or-map" {
			t.Fatalf("%s = %d", path, rr.Code)
		}
	}
}

func TestHLSRejectsUnsafeResourcesRedirectsAndAccountHeaders(t *testing.T) {
	var externalHits atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { externalHits.Add(1) }))
	defer external.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, external.URL+"/private", http.StatusFound)
	}))
	defer upstream.Close()
	p := New(NewRegistry())
	for _, raw := range []string{external.URL + "/secret", "file:///etc/passwd", "https://user:secret@115.com/test", "//115.com.evil.example/key", "http://127.0.0.1:1/private"} {
		if _, _, err := p.StartHLSPlayback("drive", "file", testHLSSource(upstream.URL+"/master", "#EXTM3U\n"+raw+"\n")); err == nil {
			t.Fatalf("accepted unsafe resource %q", raw)
		}
	}
	source := testHLSSource(upstream.URL+"/master", "#EXTM3U\nredirect\n")
	source.Link.Headers["cookie"] = []string{"account-secret"}
	if _, _, err := p.StartHLSPlayback("drive", "file", source); err == nil {
		t.Fatal("accepted noncanonical account header")
	}
	delete(source.Link.Headers, "cookie")
	id, _, err := p.StartHLSPlayback("drive", "file", source)
	if err != nil {
		t.Fatal(err)
	}
	serveTestHLS(p, id, "index.m3u8", nil)
	for key := range p.hlsSessions[id].resources {
		if key != "index.m3u8" {
			rr := serveTestHLS(p, id, key, nil)
			if rr.Code != 502 || externalHits.Load() != 0 || strings.Contains(rr.Body.String(), external.URL) {
				t.Fatalf("unsafe redirect: %d hits=%d", rr.Code, externalHits.Load())
			}
		}
	}
	rootURL, _ := url.Parse("https://115.com/master")
	for _, host := range []string{"115.com.evil.example", "evil115.com", "115.com:22"} {
		u, _ := url.Parse("https://" + host + "/test")
		if allowedPlaybackURL(rootURL, u, []string{".115.com"}) {
			t.Errorf("allowed %s", host)
		}
	}
}

func TestHLSSessionLifecycleCredentialsCancellationAndLimits(t *testing.T) {
	var cred atomic.Value
	cred.Store("first")
	started := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "application/x-mpegURL")
			_, _ = io.WriteString(w, "#EXTM3U\n"+strings.Repeat("x", hlsMaxPlaylistBytes))
		case "/wait":
			started <- struct{}{}
			<-r.Context().Done()
		default:
			if r.Header.Get("Cookie") != "account="+cred.Load().(string) {
				t.Errorf("wrong cookie: %s", r.Header.Get("Cookie"))
			}
			_, _ = io.WriteString(w, "segment")
		}
	}))
	defer upstream.Close()
	p := New(NewRegistry())
	source := testHLSSource(upstream.URL+"/master", "#EXTM3U\nsegment\nwait\nlarge\n")
	source.Relay.Authorize = func(r *http.Request) { r.Header.Set("Cookie", "account="+cred.Load().(string)) }
	id, _, err := p.StartHLSPlayback("drive", "file", source)
	if err != nil {
		t.Fatal(err)
	}
	serveTestHLS(p, id, "index.m3u8", nil)
	res := map[string]string{}
	for k, target := range p.hlsSessions[id].resources {
		res[target.Path] = k
	}

	// Rotated server credentials survive link invalidation without retiring active sessions.
	cred.Store("rotated")
	p.InvalidateDriveLinks("drive")
	if rr := serveTestHLS(p, id, res["/segment"], http.Header{"Cookie": {"viewer"}}); rr.Code != 200 || rr.Body.String() != "segment" {
		t.Fatalf("rotation failed: %d", rr.Code)
	}
	if rr := serveTestHLS(p, id, res["/large"], nil); rr.Code != 502 {
		t.Fatalf("oversized playlist = %d", rr.Code)
	}

	// Cancellation aborts upstream read.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer upstream.CloseClientConnections()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ServeHLS(httptest.NewRecorder(), httptest.NewRequest("GET", "/hls", nil).WithContext(ctx), "drive", "file", id, res["/wait"])
	}()
	awaitPlayback(t, started, "upstream HLS request")
	cancel()
	awaitPlayback(t, done, "HLS cancellation")

	// Wrong scope returns 404; expiry and drive remount return 410; session pool stays bounded.
	wrongScope := httptest.NewRecorder()
	p.ServeHLS(wrongScope, httptest.NewRequest("GET", "/hls", nil), "other", "file", id, "index.m3u8")
	if wrongScope.Code != 404 {
		t.Fatalf("wrong scope = %d", wrongScope.Code)
	}
	p.hlsSessions[id].expires = time.Now().Add(-time.Second)
	if serveTestHLS(p, id, "index.m3u8", nil).Code != 410 {
		t.Fatal("expired session did not return 410")
	}
	for i := range hlsMaxSessions + 1 {
		if _, _, err := p.StartHLSPlayback("drive", fmt.Sprint(i), source); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.hlsSessions) != hlsMaxSessions {
		t.Fatalf("unbounded sessions: %d", len(p.hlsSessions))
	}
	p.InvalidateDrive("drive")
	if p.hlsResources != 0 {
		t.Fatalf("drive invalidation leaked resources: %d", p.hlsResources)
	}
}

func TestHLSFailuresDistinguishSignedSourcesFromViewerAccess(t *testing.T) {
	for _, status := range []int{403, 429, 502} {
		var requests atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "upstream-secret")
		}))
		p := New(NewRegistry())
		id, _, err := p.StartHLSPlayback("drive", "file", testHLSSource(upstream.URL+"/master", "#EXTM3U\n#EXTINF:5,\nsegment\n#EXT-X-ENDLIST\n"))
		if err != nil {
			t.Fatal(err)
		}
		serveTestHLS(p, id, "index.m3u8", nil)
		var segKey string
		for k := range p.hlsSessions[id].resources {
			if k != "index.m3u8" {
				segKey = k
			}
		}
		failed := serveTestHLS(p, id, segKey, nil)
		want := status
		if status == 403 {
			want = http.StatusGone
		}
		if failed.Code != want || strings.Contains(failed.Body.String(), "upstream-secret") || (status == 403 && !strings.Contains(failed.Body.String(), `"playback_source_expired"`)) {
			t.Fatalf("status=%d got=%d %s", status, failed.Code, failed.Body.String())
		}
		master := serveTestHLS(p, id, "index.m3u8", http.Header{"Accept": {"application/json"}, "Range": {"bytes=0-0"}})
		if status == 502 && master.Code != http.StatusOK {
			t.Fatalf("502 poisoned session: %d", master.Code)
		}
		if status != 502 && (master.Code != failed.Code || requests.Load() != 1) {
			t.Fatalf("status=%d master=%d requests=%d", status, master.Code, requests.Load())
		}
		upstream.Close()
	}
}
