package p115

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/SheltonZhu/115driver/pkg/driver"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/scanner"
)

type p115RT func(*http.Request) (*http.Response, error)

func (f p115RT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func newTestDriver(rt http.RoundTripper) *Driver {
	d := New(Config{ID: "115", Cookie: "UID=u;CID=c;SEID=s"})
	d.client = sdk.New(sdk.WithClient(&http.Client{Transport: rt}), sdk.UA("p115-test"))
	d.listInterval = 0
	return d
}

func TestListContextAndPickCodeBounds(t *testing.T) {
	d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("cid") != "0" || r.URL.Query().Get("limit") != "1150" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		return jsonResp(r, `{"state":true,"cid":"0","count":1,"offset":0,"data":[{"fid":"file-1","cid":"0","n":"video.mp4","s":"12","sha":"ABC","pc":"pick-1","t":"2026-08-04 10:00","tp":"0"}]}`), nil
	}))
	entries, err := d.List(context.Background(), "0")
	if err != nil || len(entries) != 1 || entries[0].ID != "file-1" || entries[0].Size != 12 || d.rememberedPickCode("file-1") != "pick-1" {
		t.Fatalf("List = %+v, pick=%q err=%v", entries, d.rememberedPickCode("file-1"), err)
	}
	for i := 0; i <= p115PickCodeCacheMaxEntries; i++ {
		d.rememberPickCode(fmt.Sprintf("f-%d", i), fmt.Sprintf("p-%d", i))
	}
	if len(d.pickCodes) > p115PickCodeCacheMaxEntries || d.rememberedPickCode(fmt.Sprintf("f-%d", p115PickCodeCacheMaxEntries)) == "" {
		t.Fatalf("pickCodes len=%d", len(d.pickCodes))
	}
}

func TestListCancellationTimeoutAndNonBlockingWait(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	startOnce, releaseOnce := sync.OnceFunc(func() { close(started) }), sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		startOnce()
		<-release
		return jsonResp(r, `{"state":true,"cid":"0","count":0,"offset":0,"data":[]}`), nil
	}))
	firstErr, secondErr := make(chan error, 1), make(chan error, 1)
	go func() { _, err := d.List(context.Background(), "0"); firstErr <- err }()
	<-started
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() { _, err := d.List(ctx2, "0"); secondErr <- err }()
	cancel2()
	if err := <-secondErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting cancel = %v", err)
	}
	releaseOnce()
	if err := <-firstErr; err != nil {
		t.Fatal(err)
	}
	dTO := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() }))
	dTO.listTimeout = 20 * time.Millisecond
	if _, err := dTO.List(context.Background(), "0"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout = %v", err)
	}
}

func TestTransientAndStreamErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		err       error
		transient bool
	}{
		{errors.New(`<!doctypehtml><title>405</title>blocked`), true},
		{errors.New("429 too many requests"), true},
		{errors.New("很抱歉，您的访问被阻断"), false},
	} {
		if got := isTransient115ListError(tc.err); got != tc.transient {
			t.Errorf("isTransient115ListError(%v) = %v", tc.err, got)
		}
	}
	for _, tc := range []struct {
		err     error
		limited bool
	}{
		{errors.New(`<html><title>405</title>`), true},
		{errors.New("429 too many requests"), true},
		{errors.New("403 forbidden"), false},
	} {
		got := wrap115StreamTransientError("115 get file", tc.err)
		var rl *drives.RateLimitError
		if isRL := errors.As(got, &rl); isRL != tc.limited || (isRL && (rl.Provider != "p115" || rl.RetryAfter != 10*time.Minute)) {
			t.Errorf("wrap(%v) = %v, limited=%v", tc.err, got, isRL)
		}
	}
}

func TestSDKOperationsKeepConcurrentRequestsIndependent(t *testing.T) {
	type opKey struct{}
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		select {
		case <-release:
		default:
			arrived <- struct{}{}
			<-release
		}
		if c, err := r.Cookie("UID"); err != nil || c.Value != "test-user" {
			t.Errorf("cookie lost: %v %v", c, err)
		}
		_ = r.ParseForm()
		switch ep := r.URL.Scheme + "://" + r.URL.Host + r.URL.Path; ep {
		case sdk.ApiFileInfo:
			id := r.URL.Query().Get("file_id")
			if r.Context().Value(opKey{}) != id || r.UserAgent() != "p115-test" {
				t.Errorf("file ctx/ua leak: id=%q ua=%q", id, r.UserAgent())
			}
			return jsonResp(r, fmt.Sprintf(`{"state":true,"data":[{"fid":%q,"n":%q,"pc":"pick-%s"}]}`, id, id+".mp4", id)), nil
		case sdk.ApiDownloadGetUrl:
			if r.Context().Value(opKey{}) != r.UserAgent() || r.PostForm.Get("data") == "" {
				t.Errorf("download ctx/ua mismatch: %q", r.UserAgent())
			}
			return jsonResp(r, fmt.Sprintf(`{"state":false,"error":%q}`, "rejected-"+r.UserAgent())), nil
		default:
			return nil, fmt.Errorf("unexpected %s", ep)
		}
	}))
	d.client.ImportCredential(&sdk.Credential{UID: "test-user", CID: "c", SEID: "s"})

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 6 {
			id := fmt.Sprintf("stat-%d", i)
			if _, err := d.Stat(context.WithValue(context.Background(), opKey{}, id), id); err != nil {
				t.Errorf("%s: %v", id, err)
			}
		}
	})
	wg.Go(func() {
		for i := range 6 {
			id := fmt.Sprintf("stream-%d", i)
			if _, err := d.StreamURLWithHeader(context.WithValue(context.Background(), opKey{}, id), id, http.Header{"User-Agent": {id}}); err == nil || !strings.Contains(err.Error(), "rejected-"+id) {
				t.Errorf("%s: %v", id, err)
			}
		}
	})
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			close(release)
			wg.Wait()
			t.Fatal("SDK operations serialized")
		}
	}
	close(release)
	wg.Wait()
}

func TestSDKWritesDoNotRetryTransportFailures(t *testing.T) {
	for _, op := range []string{"rename", "remove"} {
		calls := 0
		d := newTestDriver(p115RT(func(*http.Request) (*http.Response, error) { calls++; return nil, io.ErrUnexpectedEOF }))
		var err error
		if op == "rename" {
			err = d.Rename(context.Background(), "file", "new.mp4")
		} else {
			err = d.Remove(context.Background(), "file")
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) || calls != 1 {
			t.Errorf("%s calls=%d err=%v", op, calls, err)
		}
	}
}

func TestScannerRetriesDirectoryTimeoutsAndStartingDirName(t *testing.T) {
	for _, tc := range []struct {
		timeouts, wantCalls int
		wantFailed          bool
	}{{1, 2, false}, {6, 6, true}} {
		calls := 0
		d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Get("cid") == "0" {
				return jsonResp(r, `{"state":true,"cid":"0","count":2,"offset":0,"data":[{"cid":"slow","pid":"0","n":"Slow"},{"fid":"ok","cid":"0","n":"ok.mp4","s":"12"}]}`), nil
			}
			calls++
			if calls <= tc.timeouts {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return jsonResp(r, `{"state":true,"cid":"slow","count":1,"offset":0,"data":[{"fid":"rec","cid":"slow","n":"rec.mp4","s":"12"}]}`), nil
		}))
		d.listTimeout = 15 * time.Millisecond
		scan := scanner.New(nil, d, []string{".mp4"}, nil, nil)
		scan.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		snap, stats, err := scan.Discover(context.Background(), "")
		_, failed := snap.FailedDirIDs["slow"]
		if err != nil || calls != tc.wantCalls || failed != tc.wantFailed || (tc.wantFailed && stats.Errors != 1) || (!tc.wantFailed && !snap.Complete()) {
			t.Fatalf("timeouts=%d calls=%d failed=%v stats=%+v err=%v", tc.timeouts, calls, failed, stats, err)
		}
	}
	d := newTestDriver(p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/files/get_info" {
			return jsonResp(r, `{"state":true,"data":[{"cid":"lib","pid":"0","n":"旅行"}]}`), nil
		}
		return jsonResp(r, `{"state":true,"cid":"lib","count":1,"offset":0,"data":[{"fid":"clip","cid":"lib","n":"clip.mp4","s":"12"}]}`), nil
	}))
	if snap, _, err := scanner.New(nil, d, []string{".mp4"}, nil, nil).Discover(context.Background(), "lib"); err != nil || len(snap.Files) != 1 || snap.Files[0].DirName != "旅行" {
		t.Fatalf("starting dir = %+v, err=%v", snap, err)
	}
}

func TestQRClientGenerateAndExchangeCookie(t *testing.T) {
	ctx := context.Background()
	var statusCalls, loginCalls int
	client := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/1.0/web/1.0/token":
			if !strings.Contains(r.UserAgent(), "115Browser") {
				t.Errorf("UA = %q", r.UserAgent())
			}
			return jsonResp(r, `{"state":1,"code":0,"data":{"uid":"qr-uid","time":1784127027,"sign":"qr-sign","qrcode":"https://115.com/scan/dg-qr-uid"}}`), nil
		case "/get/status/":
			statusCalls++
			return jsonResp(r, `{"state":1,"code":0,"data":{"status":2,"msg":"ok"}}`), nil
		case "/app/1.0/web/1.0/login/qrcode":
			loginCalls++
			b, _ := io.ReadAll(r.Body)
			if form, _ := url.ParseQuery(string(b)); form.Get("account") != "qr-uid" || form.Get("app") != "web" {
				t.Errorf("login form = %v", form)
			}
			return jsonResp(r, `{"state":1,"code":0,"data":{"cookie":{"UID":"u","CID":"c","SEID":"s","KID":"k"}}}`), nil
		default:
			return nil, fmt.Errorf("unexpected %s", r.URL)
		}
	})}})

	s, err := client.Generate(ctx)
	png, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(s.QRImageDataURL, "data:image/png;base64,"))
	if err != nil || decErr != nil || s.UID != "qr-uid" || !strings.HasPrefix(string(png), "\x89PNG\r\n\x1a\n") {
		t.Fatalf("Generate = %+v, err=%v/%v", s, err, decErr)
	}
	if st, err := client.Poll(ctx, s.UID, s.Time, s.Sign); err != nil || st.State != "success" || st.Cookie != "UID=u;CID=c;SEID=s;KID=k" || statusCalls != 1 || loginCalls != 1 {
		t.Fatalf("Poll = %+v, calls=%d/%d err=%v", st, statusCalls, loginCalls, err)
	}
}

func TestQRClientStatesAndValidation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ body, want string }{
		{`{"state":1,"code":0,"data":{"status":0}}`, "waiting"},
		{`{"state":1,"code":0,"data":{"status":1}}`, "scanned"},
		{`{"state":1,"code":0,"data":{"status":-1}}`, "expired"},
		{`{"state":1,"code":0,"data":{"status":-2}}`, "canceled"},
		{`{"state":0,"code":40199002}`, "expired"},
	} {
		c := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) { return jsonResp(r, tc.body), nil })}})
		if got, err := c.Poll(ctx, "uid", 1, "sign"); err != nil || got.State != tc.want || got.Cookie != "" {
			t.Errorf("body=%s -> %+v, %v", tc.body, got, err)
		}
	}
	hits := 0
	cVal := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) { hits++; return jsonResp(r, `{}`), nil })}})
	_, err1 := cVal.Poll(ctx, "", 1, "s")
	_, err2 := cVal.Poll(ctx, "u", 0, "s")
	if err1 == nil || err2 == nil || hits != 0 {
		t.Fatalf("invalid Poll errs=%v/%v hits=%d", err1, err2, hits)
	}
}

func TestQRClientLongPollDeadlineAndCancel(t *testing.T) {
	cDef := NewQRClient(QRConfig{})
	cDef.httpClient.Transport = p115RT(func(r *http.Request) (*http.Response, error) {
		if dl, ok := r.Context().Deadline(); !ok || time.Until(dl) <= 35*time.Second {
			t.Error("long-poll deadline too short")
		}
		return jsonResp(r, `{"state":1,"code":0,"data":{"status":0}}`), nil
	})
	if _, err := cDef.Poll(context.Background(), "u", 1, "s"); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	c := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: p115RT(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/get/status/" {
			return jsonResp(r, `{"state":1,"code":0,"data":{"status":2}}`), nil
		}
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}})
	if _, err := c.Poll(cctx, "u", 1, "s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
}
