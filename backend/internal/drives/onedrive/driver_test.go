package onedrive

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/scopedproxy"
)

var _ drives.Drive = (*Driver)(nil)

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func writeAuthError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, `{"error":{"code":"InvalidAuthenticationToken","message":"expired"}}`)
}

func TestInitAuthModes(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/renewapi" {
			if r.URL.Query().Get("refresh_ui") != "old-r" || r.URL.Query().Get("driver_txt") != "onedrive_pr" {
				t.Errorf("renew query = %s", r.URL.RawQuery)
			}
			writeJSON(w, `{"access_token":"online-a","refresh_token":"online-r","expires_in":3600}`)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csec" || r.Form.Get("refresh_token") != "old-r" {
			t.Errorf("oauth form = %v", r.Form)
		}
		writeJSON(w, `{"access_token":"custom-a","refresh_token":"custom-r","expires_in":3600}`)
	}))
	defer srv.Close()

	var saved [2]string
	d1 := New(Config{ID: "od", RefreshToken: "old-r", RenewAPIURL: srv.URL + "/renewapi", APIBaseURL: srv.URL, OnTokenUpdate: func(a, r string) { saved = [2]string{a, r} }})
	if err := d1.Init(ctx); err != nil || saved != [2]string{"online-a", "online-r"} {
		t.Fatalf("openlist err=%v saved=%v", err, saved)
	}
	d2 := New(Config{RefreshToken: "old-r", AuthMode: authModeOpenListAPI, ClientID: "stale", ClientSecret: "stale", RenewAPIURL: srv.URL + "/renewapi"})
	if err := d2.Init(ctx); err != nil || d2.tokenSnapshot().access != "online-a" {
		t.Fatalf("explicit openlist err=%v tok=%+v", err, d2.tokenSnapshot())
	}
	d3 := New(Config{RefreshToken: "old-r", AuthMode: authModeCustomApp, ClientID: "cid", ClientSecret: "csec", OAuthURL: srv.URL + "/token", OnTokenUpdate: func(a, r string) { saved = [2]string{a, r} }})
	if err := d3.Init(ctx); err != nil || saved != [2]string{"custom-a", "custom-r"} {
		t.Fatalf("custom err=%v saved=%v", err, saved)
	}
	for _, cfg := range []Config{{RefreshToken: "r", AuthMode: authModeCustomApp, ClientID: "cid"}, {RefreshToken: "r", AuthMode: authModeCustomApp, ClientSecret: "csec"}} {
		if err := New(cfg).Init(ctx); err == nil {
			t.Errorf("accepted incomplete custom cfg %+v", cfg)
		}
	}
}

func TestConcurrentUnauthorizedRequestsShareOneTokenRefresh(t *testing.T) {
	var oldReqs, refreshes, persisted atomic.Int32
	bothArrived := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(bothArrived) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/renewapi" {
			refreshes.Add(1)
			writeJSON(w, `{"access_token":"new-a","refresh_token":"new-r"}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer old-a" {
			if oldReqs.Add(1) == 2 {
				releaseOnce()
			}
			<-bothArrived
			writeAuthError(w)
			return
		}
		writeJSON(w, `{"id":"ok"}`)
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "old-a", RefreshToken: "old-r", RenewAPIURL: srv.URL + "/renewapi", APIBaseURL: srv.URL, OnTokenUpdate: func(_, _ string) { persisted.Add(1) }})
	errs := make(chan error, 2)
	for _, id := range []string{"file-a", "file-b"} {
		go func(id string) { _, err := d.Stat(context.Background(), id); errs <- err }(id)
	}
	if e1, e2 := <-errs, <-errs; e1 != nil || e2 != nil || refreshes.Load() != 1 || persisted.Load() != 1 || d.tokenSnapshot().access != "new-a" {
		t.Fatalf("errs=%v/%v ref=%d pers=%d tok=%+v", e1, e2, refreshes.Load(), persisted.Load(), d.tokenSnapshot())
	}
}

func TestListPaginationMappingAndSharePoint(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/drive/items/root/children":
			writeJSON(w, `{"value":[{"id":"dir-1","name":"Movies","folder":{"childCount":2},"parentReference":{"id":"root"}},{"id":"f-1","name":"demo.mp4","size":123,"file":{"mimeType":"video/mp4"},"fileSystemInfo":{"lastModifiedDateTime":"2026-05-10T13:30:00Z"},"parentReference":{"id":"root"}}],"@odata.nextLink":"`+srv.URL+`/next"}`)
		case "/next":
			writeJSON(w, `{"value":[{"id":"f-2","name":"second.mkv","size":77}]}`)
		case "/v1.0/sites/site-123/drive/items/root/children":
			writeJSON(w, `{"value":[]}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "tok", APIBaseURL: srv.URL})
	got, err := d.List(context.Background(), "")
	if err != nil || len(got) != 3 || !got[0].IsDir || got[1].MimeType != "video/mp4" || got[1].ModTime.IsZero() || got[2].Name != "second.mkv" {
		t.Fatalf("List = %+v, err=%v", got, err)
	}
	if itemToEntry(graphItem{ID: "vault", Name: "Vault"}, "root").IsDir {
		t.Fatal("special item without folder facet marked as dir")
	}
	if _, err := New(Config{AccessToken: "tok", IsSharePoint: true, SiteID: "site-123", APIBaseURL: srv.URL}).List(context.Background(), "root"); err != nil {
		t.Fatalf("SharePoint List: %v", err)
	}
}

func TestRateLimitClassificationAndListRetry(t *testing.T) {
	listCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/drive/items/rate":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			writeJSON(w, `{"error":{"code":"TooManyRequests"}}`)
		case "/v1.0/me/drive/items/forbidden":
			w.WriteHeader(http.StatusForbidden)
			writeJSON(w, `{"error":{"code":"generalException","message":"throttled"}}`)
		case "/v1.0/me/drive/items/root/children":
			listCalls++
			if listCalls == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				writeJSON(w, `{"error":{"code":"TooManyRequests"}}`)
				return
			}
			writeJSON(w, `{"value":[{"id":"f1","name":"demo.mp4","size":100}]}`)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "tok", APIBaseURL: srv.URL})
	d.listInterval, d.listCooldown = 0, time.Millisecond
	ctx := context.Background()
	var rl *drives.RateLimitError
	if _, err := d.StreamURL(ctx, "rate"); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("429 = %v", err)
	}
	if _, err := d.StreamURL(ctx, "forbidden"); err == nil || errors.As(err, &rl) {
		t.Fatalf("403 = %v", err)
	}
	if entries, err := d.List(ctx, "root"); err != nil || listCalls != 2 || len(entries) != 1 {
		t.Fatalf("List retry = %+v calls=%d err=%v", entries, listCalls, err)
	}
}

func TestItemMetadataEnsureDirAndRename(t *testing.T) {
	var created, renamed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/items/file-id":
			writeJSON(w, `{"id":"file-id","name":"movie.mov","size":2048,"parentReference":{"id":"p1"},"@microsoft.graph.downloadUrl":"https://dl.example/movie.mov"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/items/root/children":
			writeJSON(w, `{"value":[{"id":"existing","name":"existing","folder":{}}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/items/existing/children":
			writeJSON(w, `{"value":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/me/drive/items/existing/children":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			created = b["name"].(string)
			writeJSON(w, `{"id":"created-id","name":"previews","folder":{}}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/v1.0/me/drive/items/file-id":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			renamed = b["name"]
			writeJSON(w, `{"id":"file-id","name":"new.mp4"}`)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "tok", APIBaseURL: srv.URL})
	ctx := context.Background()
	if e, err := d.Stat(ctx, "file-id"); err != nil || e.Name != "movie.mov" || e.ParentID != "p1" {
		t.Fatalf("Stat = %+v, %v", e, err)
	}
	if l, err := d.StreamURL(ctx, "file-id"); err != nil || l.URL != "https://dl.example/movie.mov" || len(l.Headers) != 0 {
		t.Fatalf("StreamURL = %+v, %v", l, err)
	}
	if id, err := d.EnsureDir(ctx, "/existing/previews"); err != nil || id != "created-id" || created != "previews" {
		t.Fatalf("EnsureDir = %q created=%q err=%v", id, created, err)
	}
	if err := d.Rename(ctx, "file-id", "new.mp4"); err != nil || renamed != "new.mp4" {
		t.Fatalf("Rename = %q err=%v", renamed, err)
	}
}

func TestUploadSmallAndSessionChunked(t *testing.T) {
	oldT, oldC := smallUploadThreshold, uploadSessionChunk
	smallUploadThreshold, uploadSessionChunk = 8, 4
	t.Cleanup(func() { smallUploadThreshold, uploadSessionChunk = oldT, oldC })

	var ranges, chunks []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.EscapedPath() == "/v1.0/me/drive/items/p1:/small%20file.mp4:/content":
			writeJSON(w, `{"id":"small-id"}`)
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v1.0/me/drive/items/p1:/big.mp4:/createUploadSession":
			writeJSON(w, `{"uploadUrl":"`+srv.URL+`/upload-session"}`)
		case r.Method == http.MethodPut && r.URL.Path == "/upload-session":
			ranges = append(ranges, r.Header.Get("Content-Range"))
			data, _ := io.ReadAll(r.Body)
			chunks = append(chunks, string(data))
			if len(ranges) < 4 {
				w.WriteHeader(http.StatusAccepted)
				writeJSON(w, `{"nextExpectedRanges":["0-"]}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, `{"id":"big-id"}`)
		}
	}))
	defer srv.Close()

	d := New(Config{AccessToken: "tok", APIBaseURL: srv.URL})
	ctx := context.Background()
	if id, err := d.Upload(ctx, "p1", "small file.mp4", strings.NewReader("123456"), 6); err != nil || id != "small-id" {
		t.Fatalf("small = %q, %v", id, err)
	}
	big := "0123456789abc"
	res, err := d.UploadAndReportHash(ctx, "p1", "big.mp4", strings.NewReader(big), int64(len(big)))
	sum := sha1.Sum([]byte(big))
	if err != nil || res.FileID != "big-id" || res.Hash != hex.EncodeToString(sum[:]) || strings.Join(ranges, "|") != "bytes 0-3/13|bytes 4-7/13|bytes 8-11/13|bytes 12-12/13" || strings.Join(chunks, "") != big {
		t.Fatalf("big = %+v ranges=%v err=%v", res, ranges, err)
	}
}

func TestUploadRefreshesExpiredTokenAndReplaysBody(t *testing.T) {
	attempts, refreshes := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/renewapi" {
			refreshes++
			writeJSON(w, `{"access_token":"new-a","refresh_token":"new-r"}`)
			return
		}
		attempts++
		if b, _ := io.ReadAll(r.Body); string(b) != "preview-bytes" {
			t.Errorf("attempt %d body=%q", attempts, b)
		}
		if attempts == 1 {
			writeAuthError(w)
		} else {
			writeJSON(w, `{"id":"uploaded-id"}`)
		}
	}))
	defer srv.Close()
	d := New(Config{AccessToken: "expired", RefreshToken: "old-r", RenewAPIURL: srv.URL + "/renewapi", APIBaseURL: srv.URL})
	if id, err := d.Upload(context.Background(), "p1", "preview.mp4", strings.NewReader("preview-bytes"), 13); err != nil || id != "uploaded-id" || attempts != 2 || refreshes != 1 {
		t.Fatalf("id=%q att=%d ref=%d err=%v", id, attempts, refreshes, err)
	}
}

func TestUploadTrafficUsesScopedProxyWithoutSessionAuth(t *testing.T) {
	var small, chunk atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Host == "graph.example.test" && r.Header.Get("Authorization") == "Bearer secret" {
			small.Add(1)
		} else if r.URL.Host != "graph.example.test" && r.Header.Get("Authorization") == "" {
			chunk.Add(1)
		} else {
			t.Errorf("unexpected proxy auth host=%s auth=%q", r.URL.Host, r.Header.Get("Authorization"))
		}
		writeJSON(w, `{"id":"remote"}`)
	}))
	defer proxy.Close()
	d := New(Config{AccessToken: "secret", APIBaseURL: "http://graph.example.test"})
	ctx, _ := scopedproxy.WithURL(context.Background(), proxy.URL)
	if _, err := d.Upload(ctx, "p", "small.mp4", strings.NewReader("test"), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := d.putUploadSessionChunkWithRetry(ctx, "http://upload.example.test/session", 0, 4, []byte("test")); err != nil || small.Load() != 1 || chunk.Load() != 1 {
		t.Fatalf("proxy small=%d chunk=%d err=%v", small.Load(), chunk.Load(), err)
	}
}

func TestUploadTimeoutsCancelReconcileAndRateLimit(t *testing.T) {
	started := make(chan struct{}, 1)
	var puts, gets, rlCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/slow", "/v1.0/me/drive/items/p:/s.mp4:/content":
			started <- struct{}{}
			<-r.Context().Done()
		case "/reconcile":
			if r.Method == http.MethodPut {
				puts.Add(1)
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			gets.Add(1)
			writeJSON(w, `{"nextExpectedRanges":["4-"]}`)
		case "/limit":
			rlCalls.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()

	d := New(Config{APIBaseURL: srv.URL})
	d.client.SetTimeout(time.Millisecond)
	d.uploadClient.SetTimeout(50 * time.Millisecond)
	if _, _, err := d.putUploadSessionChunk(context.Background(), srv.URL+"/slow", 0, 4, []byte("test")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout = %v", err)
	}
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan error, 1)
	go func() { _, err := d.Upload(ctx, "p", "s.mp4", strings.NewReader("test"), 4); resCh <- err }()
	<-started
	cancel()
	if err := <-resCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	if item, err := New(Config{}).putUploadSessionChunkWithRetry(context.Background(), srv.URL+"/reconcile", 0, 8, []byte("test")); err != nil || item != nil || puts.Load() != 1 || gets.Load() != 1 {
		t.Fatalf("reconcile item=%+v puts=%d gets=%d err=%v", item, puts.Load(), gets.Load(), err)
	}
	if _, err := New(Config{}).putUploadSessionChunkWithRetry(context.Background(), srv.URL+"/limit", 0, 4, []byte("test")); err == nil {
		t.Fatal("expected 429")
	} else if _, ok := drives.RateLimitRetryAfter(err); !ok || rlCalls.Load() != 1 {
		t.Fatalf("429 err=%v calls=%d", err, rlCalls.Load())
	}
}
