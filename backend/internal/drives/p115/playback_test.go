package p115

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/SheltonZhu/115driver/pkg/driver"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/scopedproxy"
)

const playbackTestSHA1 = "0123456789ABCDEF0123456789ABCDEF01234567"

func newPreparingDrive(t *testing.T, info func() string, submit func(*http.Request) (*http.Response, error)) *Driver {
	t.Helper()
	d := New(Config{ID: "115", Cookie: "UID=u; CID=c; SEID=s"})
	d.rememberPickCode("file", "pick")
	d.hlsClient = &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "webapi.115.com" && r.URL.Path == "/files/video":
			return jsonResp(r, info()), nil
		case r.URL.Query().Get("ac") == "push":
			_ = r.ParseForm()
			if r.PostForm.Get("op") != "vip_push" || r.PostForm.Get("pickcode") != "pick" || r.PostForm.Get("sha1") != playbackTestSHA1 {
				t.Errorf("bad push form: %v", r.PostForm)
			}
			return submit(r)
		default:
			resp := jsonResp(r, "")
			resp.StatusCode = http.StatusForbidden
			return resp, nil
		}
	})}
	return d
}

func TestSelectHLSVariantAndSecurity(t *testing.T) {
	master := "#EXTM3U\r\n#EXT-X-STREAM-INF:BANDWIDTH=800000\r\nlow/index.m3u8\r\n#EXT-X-STREAM-INF:BANDWIDTH=3000000\r\nhigh/index.m3u8\r\n"
	if got, err := selectHLSVariant("https://115.com/api/video/master.m3u8", master); err != nil || got != "https://115.com/api/video/high/index.m3u8" {
		t.Fatalf("variant = %q, %v", got, err)
	}
	for _, bad := range []string{
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttps://evil.example/v.m3u8\n",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://115.com/v.m3u8\n",
	} {
		if _, err := selectHLSVariant("https://115.com/master.m3u8", bad); err == nil {
			t.Errorf("accepted unsafe variant %q", bad)
		}
	}
}

func TestGenerationStreamCachingAndCookieStrip(t *testing.T) {
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		if r.Header.Get("Cookie") != "UID=u;CID=c;SEID=s" || r.Header.Get("Referer") != p115HLSReferer {
			t.Errorf("bad headers: %v", r.Header)
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=200\nhigh.m3u8\n")
	}))
	defer srv.Close()

	d := New(Config{ID: "115", Cookie: "UID=u;CID=c;SEID=s"})
	d.hlsClient, d.hlsMasterBaseURL = srv.Client(), srv.URL+"/api/video/m3u8"
	d.rememberPickCode("f", "p")
	ctx := context.Background()

	first, err := d.GenerationStreamURL(ctx, "f", false)
	if err != nil || first.URL != srv.URL+"/api/video/m3u8/high.m3u8" || first.Headers.Get("Cookie") != "" || !d.PreferOriginalForGeneration() {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if _, err := d.GenerationStreamURL(ctx, "f", false); err != nil || reqs.Load() != 1 {
		t.Fatalf("cache reqs=%d err=%v", reqs.Load(), err)
	}
	if _, err := d.GenerationStreamURL(ctx, "f", true); err != nil || reqs.Load() != 2 {
		t.Fatalf("refresh reqs=%d err=%v", reqs.Load(), err)
	}
	if src, err := d.GenerationSource(ctx, "f", false); err != nil || src.Protocol != "hls" || src.Relay == nil {
		t.Fatalf("GenerationSource = %+v, %v", src, err)
	}
}

func TestGenerationStreamCoalescingAndForceRefresh(t *testing.T) {
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseFirst) })
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if reqs.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nstale.m3u8\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nfresh.m3u8\n")
	}))
	t.Cleanup(func() { releaseOnce(); srv.Close() })

	d := New(Config{ID: "115", Cookie: "UID=u"})
	d.hlsClient, d.hlsMasterBaseURL = srv.Client(), srv.URL
	d.rememberPickCode("f", "pick")
	ctx := context.Background()

	ordDone, forcedURL := make(chan struct{}, 2), make(chan string, 1)
	go func() { _, _ = d.GenerationStreamURL(ctx, "f", false); ordDone <- struct{}{} }()
	<-firstStarted
	go func() { _, _ = d.GenerationStreamURL(ctx, "f", false); ordDone <- struct{}{} }()
	go func() { l, _ := d.GenerationStreamURL(ctx, "f", true); forcedURL <- l.URL }()
	if u := <-forcedURL; !strings.HasSuffix(u, "/fresh.m3u8") {
		t.Fatalf("forced = %q", u)
	}
	releaseOnce()
	<-ordDone
	<-ordDone
	if cached, err := d.GenerationStreamURL(ctx, "f", false); err != nil || !strings.HasSuffix(cached.URL, "/fresh.m3u8") || reqs.Load() != 2 {
		t.Fatalf("cached = %+v reqs=%d err=%v", cached, reqs.Load(), err)
	}
}

func TestGenerationStreamErrorsAndRetry(t *testing.T) {
	ctx := context.Background()
	status, body, reqs := http.StatusNotFound, "", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqs++
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	d := New(Config{ID: "115", Cookie: "UID=u"})
	d.hlsClient, d.hlsMasterBaseURL = srv.Client(), srv.URL
	d.rememberPickCode("f", "p")

	if _, err := d.GenerationStreamURL(ctx, "f", false); !errors.Is(err, drives.ErrGenerationStreamUnavailable) {
		t.Fatalf("404 = %v", err)
	}
	status, body = http.StatusMethodNotAllowed, "<title>405</title>"
	if _, err := d.GenerationStreamURL(ctx, "f", false); err == nil {
		t.Fatal("expected 405")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok {
		t.Fatalf("405 not rate limited: %v", err)
	}
	status, body, reqs = http.StatusServiceUnavailable, "", 0
	if _, err := d.GenerationStreamURL(ctx, "f", false); !errors.Is(err, drives.ErrGenerationStreamUnavailable) {
		t.Fatalf("503 = %v", err)
	}
	status, body = http.StatusOK, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nstream.m3u8\n"
	if l1, err1 := d.GenerationStreamURL(ctx, "f", false); err1 != nil || l1.URL != srv.URL+"/stream.m3u8" {
		t.Fatalf("retry after 503 = %+v, %v", l1, err1)
	}
	if _, err := d.GenerationStreamURL(ctx, "f", false); err != nil || reqs != 2 {
		t.Fatalf("cached after retry reqs=%d err=%v", reqs, err)
	}
}

func TestGenerationSessionDisableAndInflightIsolation(t *testing.T) {
	ctx := context.Background()
	var reqs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		switch {
		case strings.Contains(r.URL.Path, "rejected"):
			_, _ = io.WriteString(w, `{"state":false,"error":"请验证账号"}`)
		case strings.Contains(r.URL.Path, "slow"):
			close(started)
			<-release
			_, _ = io.WriteString(w, `{"state":false,"message":"请验证账号"}`)
		default:
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nstream.m3u8\n")
		}
	}))
	t.Cleanup(func() { releaseOnce(); srv.Close() })

	d := New(Config{ID: "115"})
	d.hlsClient, d.hlsMasterBaseURL = srv.Client(), srv.URL
	for _, id := range []string{"cached", "rejected", "slow"} {
		d.rememberPickCode(id, id)
	}
	_, _ = d.GenerationStreamURL(ctx, "cached", false)
	for _, id := range []string{"rejected", "cached"} {
		if l, err := d.GenerationStreamURL(ctx, id, true); l != nil || !errors.Is(err, drives.ErrGenerationStreamUnavailable) {
			t.Fatalf("disabled %s: %+v, %v", id, l, err)
		}
	}
	if reqs.Load() != 2 {
		t.Fatalf("reqs=%d", reqs.Load())
	}
	d.ResetGenerationStreamForScan()
	slowErr := make(chan error, 1)
	go func() { _, err := d.GenerationStreamURL(ctx, "slow", false); slowErr <- err }()
	<-started
	d.ResetGenerationStreamForScan()
	releaseOnce()
	<-slowErr
	if l, err := d.GenerationStreamURL(ctx, "cached", false); err != nil || l == nil {
		t.Fatalf("next scan disabled by stale in-flight: %+v, %v", l, err)
	}
}

func TestCloudPlaybackMasterIsolationAndErrors(t *testing.T) {
	ctx := context.Background()
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2\nhttps://cpats01.115.com/h.m3u8\n"
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "rejected"):
			_, _ = io.WriteString(w, `{"state":false,"error":"not ready"}`)
		case mode == "429":
			w.WriteHeader(http.StatusTooManyRequests)
		case mode == "403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"state":false}`)
		default:
			_, _ = io.WriteString(w, master)
		}
	}))
	defer srv.Close()

	d := New(Config{ID: "115", Cookie: "UID=u"})
	d.hlsClient, d.hlsMasterBaseURL = srv.Client(), srv.URL
	d.rememberPickCode("rejected", "rejected")
	d.rememberPickCode("video", "video")
	_, _ = d.GenerationStreamURL(ctx, "rejected", false)
	if s, err := d.PlaybackSources(ctx, "video"); err != nil || s[0].Status != "ready" || s[0].Relay.Playlist != master || s[0].Link.Headers.Get("Cookie") != "" || s[0].Link.ClientRedirectSafe {
		t.Fatalf("playback = %+v, err=%v", s, err)
	}
	d.cookie, mode = "", "403"
	if s, err := d.PlaybackSources(ctx, "video"); err != nil || s[0].Status != "unavailable" {
		t.Fatalf("403 = %+v, %v", s, err)
	}
	mode = "429"
	if _, err := d.PlaybackSources(ctx, "video"); err == nil {
		t.Fatal("expected 429")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok {
		t.Fatalf("lost 429: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.PlaybackSources(cctx, "video"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
}

func TestStreamPickCodeReuseRefreshAndTLSRetry(t *testing.T) {
	ctx := context.Background()
	lookups, downloads, rejectFirst := 0, 0, false
	d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/files/get_info" {
			lookups++
			return jsonResp(r, fmt.Sprintf(`{"state":true,"data":[{"fid":"f","pc":"pick-%d"}]}`, lookups)), nil
		}
		downloads++
		if rejectFirst {
			rejectFirst = false
			return jsonResp(r, `{"state":false,"errno":50003}`), nil
		}
		return jsonResp(r, `{"state":false,"errno":99}`), nil
	}))
	for range 2 {
		_, _ = d.StreamURLWithHeader(ctx, "f", http.Header{"User-Agent": {"browser"}})
	}
	rejectFirst = true
	_, err := d.StreamURLWithHeader(ctx, "f", http.Header{"User-Agent": {"browser"}})
	if !errors.Is(err, sdk.ErrNotLogin) || lookups != 2 || downloads != 4 || d.rememberedPickCode("f") != "pick-2" {
		t.Fatalf("pickCode reuse/refresh lookups=%d dl=%d pick=%q err=%v", lookups, downloads, d.rememberedPickCode("f"), err)
	}

	// Stat retries transient network timeout.
	statCalls := 0
	dTLS := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		statCalls++
		if statCalls == 1 {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		}
		return jsonResp(r, `{"state":true,"data":[{"fid":"f","n":"v.mp4","pc":"p"}]}`), nil
	}))
	if e, err := dTLS.Stat(ctx, "f"); err != nil || e.ID != "f" || statCalls != 2 {
		t.Fatalf("Stat retry = %+v calls=%d err=%v", e, statCalls, err)
	}
}

func TestPlaybackReadRetriesAndDeadline(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		mode      string
		wantCalls int
		wantRL    bool
	}{{"network", 3, false}, {"auth", 1, false}, {"throttle", 1, true}} {
		calls := 0
		d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
			calls++
			switch tc.mode {
			case "network":
				return nil, io.ErrUnexpectedEOF
			case "auth":
				return jsonResp(r, `{"state":false,"errno":99}`), nil
			default:
				resp := jsonResp(r, `<html><title>405</title></html>`)
				resp.StatusCode = http.StatusMethodNotAllowed
				return resp, nil
			}
		}))
		_, err := d.StreamURL(ctx, "f")
		_, isRL := drives.RateLimitRetryAfter(err)
		if err == nil || calls != tc.wantCalls || isRL != tc.wantRL {
			t.Errorf("%s calls=%d isRL=%v err=%v", tc.mode, calls, isRL, err)
		}
	}
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer dcancel()
	calls := 0
	dDL := newTestDriver(p115RT(func(*http.Request) (*http.Response, error) { calls++; return nil, io.ErrUnexpectedEOF }))
	dDL.rememberPickCode("f", "p")
	if _, err := dDL.StreamURL(dctx, "f"); !errors.Is(err, context.DeadlineExceeded) || calls != 2 {
		t.Fatalf("deadline calls=%d err=%v", calls, err)
	}
}

func TestSDKOperationsHonorProxyAndCancel(t *testing.T) {
	for _, op := range []string{"stream", "rename"} {
		ctx, cancel := context.WithCancel(context.Background())
		pctx, _ := scopedproxy.WithURL(ctx, "http://proxy.example:8080")
		calls := 0
		d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
			calls++
			if !scopedproxy.Configured(r.Context()) {
				t.Errorf("%s lost proxy scope", op)
			}
			cancel()
			<-r.Context().Done()
			return nil, r.Context().Err()
		}))
		var err error
		if op == "stream" {
			d.rememberPickCode("f", "p")
			_, err = d.StreamURL(pctx, "f")
		} else {
			err = d.Rename(pctx, "f", "n.mp4")
		}
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Errorf("%s calls=%d err=%v", op, calls, err)
		}
	}
}

func TestMissingFileErrorsMapToNotExist(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{`{"state":false,"code":20018}`, `{"state":true,"data":[]}`, `{"state":false,"errno":70005}`} {
		d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) { return jsonResp(r, body), nil }))
		if _, err := d.Stat(ctx, "gone"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat(%s) = %v", body, err)
		}
	}
	lookups := 0
	d1 := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/files/get_info" {
			lookups++
		}
		return jsonResp(r, `{"state":false,"errno":50015}`), nil
	}))
	d1.rememberPickCode("gone", "stale")
	if _, err := d1.StreamURL(ctx, "gone"); !errors.Is(err, os.ErrNotExist) || lookups != 0 || d1.rememberedPickCode("gone") != "" {
		t.Fatalf("downurl deleted err=%v lookups=%d pick=%q", err, lookups, d1.rememberedPickCode("gone"))
	}
	dAuth := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) { return jsonResp(r, `{"state":false,"errno":99}`), nil }))
	if _, err := dAuth.StreamURL(ctx, "f"); errors.Is(err, os.ErrNotExist) || !errors.Is(err, sdk.ErrNotLogin) {
		t.Fatalf("auth = %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "gone") {
			_, _ = io.WriteString(w, `{"state":false,"code":20018}`)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttps://cpats01.115.com/ok.m3u8\n")
	}))
	defer srv.Close()
	d2 := New(Config{ID: "115", Cookie: "UID=u"})
	d2.hlsClient, d2.hlsMasterBaseURL = srv.Client(), srv.URL
	d2.rememberPickCode("gone", "gone")
	d2.rememberPickCode("alive", "alive")
	_, goneErr := d2.GenerationStreamURL(ctx, "gone", false)
	aliveLink, aliveErr := d2.GenerationStreamURL(ctx, "alive", false)
	if !errors.Is(goneErr, os.ErrNotExist) || d2.rememberedPickCode("gone") != "" || aliveErr != nil || aliveLink == nil {
		t.Fatalf("HLS gone=%v pick=%q alive=%+v/%v", goneErr, d2.rememberedPickCode("gone"), aliveLink, aliveErr)
	}
}

func TestPlaybackPrepareDeduplicationAndProviderState(t *testing.T) {
	ctx := context.Background()
	var subs atomic.Int32
	d := newPreparingDrive(t, func() string {
		return fmt.Sprintf(`{"state":true,"file_id":"file","file_status":0,"sha1":%q,"video_push_state":false}`, playbackTestSHA1)
	}, func(r *http.Request) (*http.Response, error) { subs.Add(1); return jsonResp(r, `{"state":true}`), nil })
	if s, err := d.PlaybackSources(ctx, "file"); err != nil || s[0].Status != "processing" || subs.Load() != 0 {
		t.Fatalf("read-only = %+v sub=%d err=%v", s, subs.Load(), err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { _, _ = d.PreparePlayback(ctx, "file") })
	}
	wg.Wait()
	if s, err := d.PreparePlayback(ctx, "file"); err != nil || s[0].Status != "processing" || subs.Load() != 1 {
		t.Fatalf("dedup = %+v subs=%d err=%v", s, subs.Load(), err)
	}

	dPushed := newPreparingDrive(t, func() string {
		return fmt.Sprintf(`{"state":true,"file_id":"file","file_status":0,"sha1":%q,"video_push_state":true}`, playbackTestSHA1)
	}, func(r *http.Request) (*http.Response, error) { t.Error("resubmitted"); return jsonResp(r, `{}`), nil })
	if s, err := dPushed.PreparePlayback(ctx, "file"); err != nil || s[0].Status != "processing" {
		t.Fatalf("pushed = %+v, %v", s, err)
	}
	var masters atomic.Int32
	dDone := newPreparingDrive(t, func() string { return `{"state":true,"file_id":"file","file_status":1}` }, func(r *http.Request) (*http.Response, error) {
		t.Error("submitted done")
		return jsonResp(r, `{}`), nil
	})
	base := dDone.hlsClient.Transport
	dDone.hlsClient.Transport = p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/video/m3u8/pick.m3u8" && masters.Add(1) > 1 {
			return jsonResp(r, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nhttps://cpats01.115.com/ready.m3u8\n"), nil
		}
		return base.RoundTrip(r)
	})
	if s, err := dDone.PlaybackSources(ctx, "file"); err != nil || s[0].Status != "ready" || masters.Load() != 2 {
		t.Fatalf("done = %+v masters=%d err=%v", s, masters.Load(), err)
	}
}

func TestPlaybackPrepareRejectsUnconfirmedAmbiguousAndThrottled(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		info            string
		wantErr, wantNF bool
	}{
		{`{"state":false,"errno":99}`, true, false},
		{`{"state":false,"code":20018}`, true, true},
		{`{"state":true,"file_id":"other","file_status":0,"sha1":"` + playbackTestSHA1 + `"}`, false, false},
	} {
		d := newPreparingDrive(t, func() string { return tc.info }, func(r *http.Request) (*http.Response, error) {
			t.Errorf("submitted %s", tc.info)
			return jsonResp(r, `{}`), nil
		})
		s, err := d.PreparePlayback(ctx, "file")
		if (err != nil) != tc.wantErr || errors.Is(err, os.ErrNotExist) != tc.wantNF || (!tc.wantErr && s[0].Status != "unavailable") {
			t.Errorf("info=%s s=%+v err=%v", tc.info, s, err)
		}
	}
	var subs atomic.Int32
	dAmb := newPreparingDrive(t, func() string {
		return fmt.Sprintf(`{"state":true,"file_id":"file","file_status":0,"sha1":%q,"video_push_state":false}`, playbackTestSHA1)
	}, func(*http.Request) (*http.Response, error) { subs.Add(1); return nil, errors.New("lost") })
	_, _ = dAmb.PreparePlayback(ctx, "file")
	if _, err := dAmb.PreparePlayback(ctx, "file"); err == nil || subs.Load() != 1 {
		t.Fatalf("ambiguous retried: subs=%d err=%v", subs.Load(), err)
	}
	dRL := New(Config{ID: "115", Cookie: "UID=u"})
	dRL.rememberPickCode("file", "pick")
	dRL.hlsClient = &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) {
		resp := jsonResp(r, "")
		resp.StatusCode = http.StatusTooManyRequests
		return resp, nil
	})}
	if _, err := dRL.PreparePlayback(ctx, "file"); err == nil {
		t.Fatal("expected 429")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok {
		t.Fatalf("lost 429: %v", err)
	}
}
