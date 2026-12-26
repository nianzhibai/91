package scriptcrawler

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFFmpegHLSInputOptionsAndDownload(t *testing.T) {
	for _, tt := range []struct {
		name       string
		help       string
		wantCaps   ffmpegHLSCapabilities
		want       []string
		unexpected []string
	}{
		{
			name:       "legacy",
			help:       "  -allowed_extensions <string> .D.........\n",
			want:       []string{"-protocol_whitelist", "-allowed_extensions"},
			unexpected: []string{"-allowed_segment_extensions", "-extension_picky"},
		},
		{
			name:       "extension_picky",
			help:       "  -allowed_extensions <string> .D.........\n  -extension_picky <boolean> .D.........\n",
			wantCaps:   ffmpegHLSCapabilities{extensionPicky: true},
			want:       []string{"-protocol_whitelist", "-allowed_extensions", "-extension_picky"},
			unexpected: []string{"-allowed_segment_extensions"},
		},
		{
			name:     "modern",
			help:     "  -allowed_extensions <string> .D.........\n  -allowed_segment_extensions <string> .D.........\n  -extension_picky <boolean> .D.........\n",
			wantCaps: ffmpegHLSCapabilities{allowedSegmentExtensions: true, extensionPicky: true},
			want:     []string{"-protocol_whitelist", "-allowed_extensions", "-allowed_segment_extensions", "-extension_picky"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			caps := parseFFmpegHLSCapabilities(tt.help)
			if caps != tt.wantCaps {
				t.Fatalf("capabilities = %+v, want %+v", caps, tt.wantCaps)
			}
			args := buildFFmpegHLSInputOptions(caps)
			for _, w := range tt.want {
				if !slices.Contains(args, w) {
					t.Fatalf("args = %#v, missing %q", args, w)
				}
			}
			for _, u := range tt.unexpected {
				if slices.Contains(args, u) {
					t.Fatalf("args = %#v, unexpectedly contains %q", args, u)
				}
			}
		})
	}

	// Caching + legacy downloadAtomic args.
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "ffmpeg-args.txt")
	t.Setenv("GO_SCRIPTCRAWLER_FFMPEG_HLS_HELP", "  -allowed_extensions <string> .D.........")
	t.Setenv("GO_SCRIPTCRAWLER_FFMPEG_ARGS_FILE", argsFile)
	c := NewCrawler(CrawlerConfig{FFmpegPath: writeScriptCrawlerFFmpegStub(t, tmp)})
	if first := c.ffmpegHLSInputOptions(context.Background()); slices.Contains(first, "-extension_picky") {
		t.Fatalf("legacy args = %#v", first)
	}
	t.Setenv("GO_SCRIPTCRAWLER_FFMPEG_HLS_HELP", "  -allowed_segment_extensions <string>\n  -extension_picky <boolean>")
	if second := c.ffmpegHLSInputOptions(context.Background()); slices.Contains(second, "-extension_picky") {
		t.Fatalf("expected cached legacy args, got %#v", second)
	}
	if size, err := c.downloadHLSAtomic(context.Background(), MediaRef{Type: "url", URL: "https://example.com/video.m3u8"}, filepath.Join(tmp, "video.mp4")); err != nil || size != int64(len("hls-video-bytes")) {
		t.Fatalf("download HLS: size=%d err=%v", size, err)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if !slices.Contains(args, "-allowed_extensions") || slices.Contains(args, "-extension_picky") {
		t.Fatalf("legacy ffmpeg args = %#v", args)
	}

	// Probe failure falls back to baseline flags only.
	t.Setenv("GO_SCRIPTCRAWLER_FFMPEG_HELP_FAIL", "1")
	fallback := NewCrawler(CrawlerConfig{FFmpegPath: writeScriptCrawlerFFmpegStub(t, t.TempDir())}).ffmpegHLSInputOptions(context.Background())
	if !slices.Contains(fallback, "-allowed_extensions") || slices.Contains(fallback, "-allowed_segment_extensions") || slices.Contains(fallback, "-extension_picky") {
		t.Fatalf("fallback args = %#v", fallback)
	}
}

func TestHLSDownloadUsesConfiguredProxyForPlaylistsSegmentsAndKeys(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	fixture := filepath.Join(t.TempDir(), "segment.ts")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=32x32:rate=5", "-f", "lavfi", "-i", "sine=sample_rate=8000", "-t", "1", "-c:v", "mpeg2video", "-c:a", "aac", "-f", "mpegts", fixture).CombinedOutput(); err != nil {
		t.Fatalf("generate video fixture: %v: %s", err, out)
	}
	segment, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("0123456789abcdef")
	block, _ := aes.NewCipher(key)
	padding := aes.BlockSize - len(segment)%aes.BlockSize
	segment = append(segment, bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(segment, segment)
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			var mu sync.Mutex
			seen := make(map[string]int)
			serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("Referer") != "https://source.example/detail" || r.UserAgent() != "HLSProxyTest/1" {
					t.Errorf("source request lost media headers: %v", r.Header)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				mu.Lock()
				seen[r.URL.Path]++
				mu.Unlock()
				switch r.URL.Path {
				case "/entry.m3u8":
					http.Redirect(w, r, "/dir/master.m3u8", http.StatusFound)
				case "/dir/master.m3u8":
					_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nvariant.m3u8\n")
				case "/dir/variant.m3u8":
					_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-KEY:METHOD=AES-128,URI=\"../key.bin?sig=key\",IV=0x00000000000000000000000000000000\n#EXTINF:1,\n../segment.ts?sig=segment\n#EXT-X-ENDLIST\n")
				case "/key.bin":
					if r.URL.Query().Get("sig") != "key" {
						t.Error("key query lost")
					}
					_, _ = w.Write(key)
				case "/segment.ts":
					if r.URL.Query().Get("sig") != "segment" {
						t.Error("segment query lost")
					}
					_, _ = w.Write(segment)
				default:
					http.NotFound(w, r)
				}
			})
			origin := httptest.NewServer(serve)
			defer origin.Close()

			var proxyURL string
			var tlsConfig *tls.Config
			host := "media.invalid:1"
			if scheme == "http" || scheme == "https" {
				proxyHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:password")) {
						t.Error("proxy authentication missing")
					}
					serve.ServeHTTP(w, r)
				})
				var proxyServer *httptest.Server
				if scheme == "https" {
					proxyServer = httptest.NewTLSServer(proxyHandler)
					tlsConfig = proxyServer.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				} else {
					proxyServer = httptest.NewServer(proxyHandler)
				}
				defer proxyServer.Close()
				parsed, _ := url.Parse(proxyServer.URL)
				parsed.User = url.UserPassword("user", "password")
				proxyURL = parsed.String()
			} else {
				proxyURL = startHLSTestSOCKSProxy(t, origin.Listener.Addr().String(), scheme)
				if scheme == "socks5" {
					host = "localhost:1"
				}
			}

			crawler := NewCrawler(CrawlerConfig{ProxyURL: proxyURL, FFmpegPath: ffmpeg})
			transport := crawler.cfg.HTTPClient.Transport.(*http.Transport)
			transport.TLSClientConfig = tlsConfig
			defer transport.CloseIdleConnections()
			dst := filepath.Join(t.TempDir(), "download.mp4")
			dlCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			size, err := crawler.downloadHLSAtomic(dlCtx, MediaRef{
				Type: "url", URL: "http://" + host + "/entry.m3u8",
				Headers: map[string]string{"Authorization": "Bearer fixture-token", "Referer": "https://source.example/detail", "User-Agent": "HLSProxyTest/1"},
			}, dst)
			if err != nil || size <= 0 {
				t.Fatalf("download via %s: size=%d err=%v", scheme, size, err)
			}
			if probe, err := exec.CommandContext(dlCtx, ffmpeg, "-v", "error", "-i", dst, "-f", "null", "-").CombinedOutput(); err != nil {
				t.Fatalf("decode downloaded video: %v: %s", err, probe)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, res := range []string{"/entry.m3u8", "/dir/master.m3u8", "/dir/variant.m3u8", "/key.bin", "/segment.ts"} {
				if seen[res] == 0 {
					t.Errorf("%s did not pass through proxy", res)
				}
			}
		})
	}
}

func startHLSTestSOCKSProxy(t *testing.T, origin, scheme string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
				readN := func(n int) ([]byte, error) {
					buf := make([]byte, n)
					_, err := io.ReadFull(conn, buf)
					return buf, err
				}
				hdr, err := readN(2)
				if err != nil || hdr[0] != 5 {
					return
				}
				if _, err := readN(int(hdr[1])); err != nil {
					return
				}
				_, _ = conn.Write([]byte{5, 2})
				auth, err := readN(2)
				if err != nil {
					return
				}
				user, err := readN(int(auth[1]))
				if err != nil {
					return
				}
				pLen, err := readN(1)
				if err != nil {
					return
				}
				pass, err := readN(int(pLen[0]))
				if err != nil || string(user) != "user" || string(pass) != "password" {
					t.Error("SOCKS auth failed")
					return
				}
				_, _ = conn.Write([]byte{1, 0})
				req, err := readN(4)
				if err != nil {
					return
				}
				switch req[3] {
				case 1:
					_, err = readN(4)
					if scheme != "socks5" {
						t.Error("socks5h must delegate DNS")
					}
				case 4:
					_, err = readN(16)
				case 3:
					dLen, dErr := readN(1)
					if dErr != nil {
						return
					}
					dom, domErr := readN(int(dLen[0]))
					err = domErr
					if scheme != "socks5h" || string(dom) != "media.invalid" {
						t.Errorf("unexpected proxy DNS target %q for %s", dom, scheme)
					}
				default:
					return
				}
				if err != nil {
					return
				}
				if _, err := readN(2); err != nil {
					return
				}
				upstream, err := net.DialTimeout("tcp", origin, time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
				done := make(chan struct{})
				go func() { _, _ = io.Copy(conn, upstream); close(done) }()
				_, _ = io.Copy(upstream, conn)
				_ = upstream.Close()
				<-done
			}()
		}
	}()
	return fmt.Sprintf("%s://user:password@%s", scheme, ln.Addr())
}

func TestHLSRelayPreservesHTTPSByteRangesAndInitMaps(t *testing.T) {
	t.Parallel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("HLS resources must request identity encoding")
		}
		if r.URL.Path == "/manifest.m3u8" {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1,\nsegment.m4s\n#EXT-X-ENDLIST\n")
			return
		}
		if r.Header.Get("Range") != "bytes=2-4" {
			t.Errorf("byte range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 2-4/6")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "cde")
	}))
	defer server.Close()
	input, closeRelay, _, err := startHLSRelay(context.Background(), server.Client(), MediaRef{URL: server.URL + "/manifest.m3u8", Headers: map[string]string{"Accept-Encoding": "gzip"}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Get(input)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	lines := strings.Split(string(body), "\n")
	_, attr, ok := strings.Cut(lines[1], `URI="`)
	initMap, _, quoted := strings.Cut(attr, `"`)
	if !ok || !quoted || strings.Contains(string(body), server.URL) {
		t.Fatalf("init map not relayed: %s", body)
	}
	for _, resource := range []string{initMap, lines[3]} {
		req, _ := http.NewRequest(http.MethodGet, resource, nil)
		req.Header.Set("Range", "bytes=2-4")
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusPartialContent || r.Header.Get("Content-Range") != "bytes 2-4/6" || string(data) != "cde" {
			t.Fatalf("range response: %d %v %q", r.StatusCode, r.Header, data)
		}
	}
}

func TestHLSDownloadProxyFailureDoesNotFallBackToDirect(t *testing.T) {
	t.Parallel()
	ffmpeg := requireFFmpeg(t)
	var directRequests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directRequests.Add(1)
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-ENDLIST\n")
	}))
	defer origin.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://" + ln.Addr().String()
	_ = ln.Close()
	crawler := NewCrawler(CrawlerConfig{ProxyURL: proxyURL, FFmpegPath: ffmpeg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dst := filepath.Join(t.TempDir(), "video.mp4")
	_, err = crawler.downloadHLSAtomic(ctx, MediaRef{URL: origin.URL + "/video.m3u8?token=hls-secret"}, dst)
	if err == nil || directRequests.Load() != 0 {
		t.Fatalf("proxy failure: err=%v direct=%d", err, directRequests.Load())
	}
	if strings.Contains(err.Error(), "hls-secret") {
		t.Fatal("download error leaked signed source URL")
	}
	for _, f := range []string{dst, dst + ".part"} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("failed download left %s: %v", f, err)
		}
	}
}

func TestHLSRelayCancellationStopsUpstreamAndClosesListener(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	stopped := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer origin.Close()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, closeRelay, _, err := startHLSRelay(ctx, client, MediaRef{URL: origin.URL + "/video.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if resp, err := client.Get(input); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("upstream request did not start")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not reach upstream")
	}
	closeRelay()
	<-finished
	if resp, err := client.Get(input); err == nil {
		_ = resp.Body.Close()
		t.Fatal("relay listener remained open after closing")
	}
}

func TestHLSRelayConcurrentPrefetchAndStalled503Retry(t *testing.T) {
	t.Parallel()
	var inFlight, maxInFlight, seg2Attempts atomic.Int32
	unblockStalled := make(chan struct{})
	defer close(unblockStalled)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:1\n")
			for i := 0; i < 6; i++ {
				fmt.Fprintf(&b, "#EXTINF:1,\nseg-%d.ts\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = io.WriteString(w, b.String())
			return
		}
		cur := inFlight.Add(1)
		for prev := maxInFlight.Load(); cur > prev && !maxInFlight.CompareAndSwap(prev, cur); prev = maxInFlight.Load() {
		}
		defer inFlight.Add(-1)

		if r.URL.Path == "/seg-2.ts" && seg2Attempts.Add(1) == 1 {
			// Stalled 503 response body: retry must not hang waiting for body EOF.
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.(http.Flusher).Flush()
			select {
			case <-unblockStalled:
			case <-r.Context().Done():
			}
			return
		}
		time.Sleep(40 * time.Millisecond)
		_, _ = io.WriteString(w, "data-"+r.URL.Path)
	}))
	defer origin.Close()

	input, closeRelay, _, err := startHLSRelayWithOptions(context.Background(), origin.Client(), MediaRef{Type: "url", URL: origin.URL + "/index.m3u8"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRelay()

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	resp, err := client.Get(input)
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	var segURLs []string
	for _, line := range strings.Split(string(manifestBytes), "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "http://") {
			segURLs = append(segURLs, line)
		}
	}
	if len(segURLs) != 6 {
		t.Fatalf("rewritten segments = %d, want 6", len(segURLs))
	}
	start := time.Now()
	for i, segURL := range segURLs {
		r, err := client.Get(segURL)
		if err != nil {
			t.Fatalf("fetch segment %d: %v", i, err)
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		want := fmt.Sprintf("data-/seg-%d.ts", i)
		if r.StatusCode != http.StatusOK || string(body) != want {
			t.Fatalf("segment %d: status=%d body=%q, want 200 %q", i, r.StatusCode, body, want)
		}
	}
	if seg2Attempts.Load() < 2 || maxInFlight.Load() < 2 || time.Since(start) > 3*time.Second {
		t.Fatalf("seg2Attempts=%d maxInFlight=%d elapsed=%v", seg2Attempts.Load(), maxInFlight.Load(), time.Since(start))
	}
}
