package webdav

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
)

func TestDriverReadAndStream(t *testing.T) {
	dav, drv := newTestDriver(t, "/library")
	dav.nodes["/library/影视"] = davNode{dir: true}
	dav.nodes["/library/示例 影片.mp4"] = davNode{data: []byte("0123456789")}

	ctx := context.Background()
	if err := drv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := drv.List(ctx, drv.RootID())
	if err != nil || len(entries) != 2 || !entries[0].IsDir || entries[0].ID != "/library/影视" || entries[1].ID != "/library/示例 影片.mp4" || entries[1].Size != 10 {
		t.Fatalf("List = %#v, %v", entries, err)
	}
	if e, err := drv.Stat(ctx, entries[1].ID); err != nil || e.MimeType != "video/mp4" || e.Size != 10 {
		t.Fatalf("Stat = %#v, %v", e, err)
	}
	link, err := drv.StreamURL(ctx, entries[1].ID)
	wantURL := drv.baseURL.String() + "/library/" + url.PathEscape("示例 影片.mp4")
	if err != nil || link.URL != wantURL || !link.PassThroughRedirects {
		t.Fatalf("StreamURL = %+v, %v", link, err)
	}
	req, _ := http.NewRequest(http.MethodGet, link.URL, nil)
	req.Header = link.Headers.Clone()
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("range = %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
	headReq, _ := http.NewRequest(http.MethodHead, link.URL, nil)
	headReq.Header = link.Headers.Clone()
	if hr, err := http.DefaultClient.Do(headReq); err != nil || hr.StatusCode != http.StatusOK || hr.ContentLength != 10 {
		t.Fatalf("HEAD = %+v, %v", hr, err)
	} else {
		_ = hr.Body.Close()
	}
}

func TestDriverWriteLifecycle(t *testing.T) {
	dav, drv := newTestDriver(t, "/library")
	ctx := context.Background()
	if err := drv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	dirID, err := drv.EnsureDir(ctx, "Script Crawlers/测试")
	if err != nil || dirID != "/library/Script Crawlers/测试" {
		t.Fatalf("EnsureDir = %q, %v", dirID, err)
	}
	payload := []byte("uploaded-video")
	fileID, err := drv.Upload(ctx, dirID, "影片.mp4", bytes.NewReader(payload), int64(len(payload)))
	if err != nil || fileID != dirID+"/影片.mp4" || !bytes.Equal(dav.nodes[fileID].data, payload) {
		t.Fatalf("Upload = %q, %v", fileID, err)
	}
	renamedID := dirID + "/重命名.mp4"
	if err := drv.Rename(ctx, fileID, "重命名.mp4"); err != nil {
		t.Fatal(err)
	}
	_, oldOK := dav.nodes[fileID]
	_, newOK := dav.nodes[renamedID]
	if oldOK || !newOK {
		t.Fatalf("rename old=%v new=%v", oldOK, newOK)
	}
	if err := drv.Remove(ctx, renamedID); err != nil || drv.Remove(ctx, renamedID) != nil {
		t.Fatalf("Remove / idempotent Remove failed: %v", err)
	}
}

func TestDriverRejectsUnsafePathsAndDirectoryRemoval(t *testing.T) {
	ctx := context.Background()
	dav, drv := newTestDriver(t, "/library")
	dav.nodes["/library/folder"] = davNode{dir: true}
	for name, err := range map[string]error{
		"outside Stat": func() error { _, err := drv.Stat(ctx, "/outside/file.mp4"); return err }(),
		"unsafe upload": func() error {
			_, err := drv.Upload(ctx, drv.RootID(), "../escape.mp4", strings.NewReader("x"), 1)
			return err
		}(),
		"remove dir":  drv.Remove(ctx, "/library/folder"),
		"remove root": drv.Remove(ctx, drv.RootID()),
		"ftp scheme":  New(Config{ID: "bad", BaseURL: "ftp://example.com/dav", RootID: "/"}).Init(ctx),
	} {
		if err == nil {
			t.Errorf("%s succeeded unexpectedly", name)
		}
	}
}

func TestDriverAuthAndRateLimitErrors(t *testing.T) {
	_, drv := newTestDriver(t, "/")
	if err := New(Config{BaseURL: drv.baseURL.String(), Username: "91", Password: "wrong", RootID: "/"}).Init(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("auth err = %v", err)
	}
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "slow", http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()
	if wait, ok := drives.RateLimitRetryAfter(New(Config{BaseURL: rlSrv.URL, RootID: "/"}).Init(context.Background())); !ok || wait != 2*time.Second {
		t.Fatalf("rate limit = %s, %v", wait, ok)
	}
}

type davNode struct {
	dir  bool
	data []byte
}

type testDAV struct {
	mu    sync.Mutex
	nodes map[string]davNode
}

func newTestDriver(t *testing.T, rootID string) (*testDAV, *Driver) {
	t.Helper()
	dav := &testDAV{nodes: map[string]davNode{"/": {dir: true}, path.Clean(rootID): {dir: true}}}
	srv := httptest.NewServer(dav)
	t.Cleanup(srv.Close)
	return dav, New(Config{ID: "dav", BaseURL: srv.URL + "/dav", Username: "91", Password: "secret", RootID: rootID})
}

func (d *testDAV) remotePath(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	if p := path.Clean("/" + u.Path); p == "/dav" {
		return "/", true
	} else if strings.HasPrefix(p, "/dav/") {
		return path.Clean(strings.TrimPrefix(p, "/dav")), true
	}
	return "", false
}

func (d *testDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != "91" || p != "secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rp, ok := d.remotePath(r.URL)
	if !ok {
		http.NotFound(w, r)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now().UTC()
	switch r.Method {
	case "PROPFIND":
		n, exists := d.nodes[rp]
		if !exists {
			http.NotFound(w, r)
			return
		}
		paths := []string{rp}
		if r.Header.Get("Depth") == "1" && n.dir {
			for p := range d.nodes {
				if p != rp && path.Dir(p) == rp {
					paths = append(paths, p)
				}
			}
			sort.Strings(paths[1:])
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
		for _, p := range paths {
			item, href := d.nodes[p], "/dav"+strings.TrimPrefix(p, "/")
			if p != "/" {
				href = "/dav" + p
			}
			rt, ct := "", mime.TypeByExtension(path.Ext(p))
			if item.dir {
				rt, ct = `<d:collection/>`, ""
				if !strings.HasSuffix(href, "/") {
					href += "/"
				}
			}
			var eh, en strings.Builder
			_ = xml.EscapeText(&eh, []byte((&url.URL{Path: href}).EscapedPath()))
			_ = xml.EscapeText(&en, []byte(path.Base(p)))
			_, _ = fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop><d:displayname>%s</d:displayname><d:resourcetype>%s</d:resourcetype><d:getcontentlength>%d</d:getcontentlength><d:getlastmodified>%s</d:getlastmodified><d:getcontenttype>%s</d:getcontenttype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`,
				eh.String(), en.String(), rt, len(item.data), now.Format(http.TimeFormat), ct)
		}
		_, _ = io.WriteString(w, `</d:multistatus>`)
	case http.MethodGet, http.MethodHead:
		if n, ok := d.nodes[rp]; !ok {
			http.NotFound(w, r)
		} else {
			http.ServeContent(w, r, path.Base(rp), now, bytes.NewReader(n.data))
		}
	case http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		d.nodes[rp] = davNode{data: data}
		w.WriteHeader(http.StatusCreated)
	case "MKCOL":
		d.nodes[rp] = davNode{dir: true}
		w.WriteHeader(http.StatusCreated)
	case "MOVE":
		if dst, _ := url.Parse(r.Header.Get("Destination")); dst != nil {
			if dp, ok := d.remotePath(dst); ok {
				d.nodes[dp] = d.nodes[rp]
				delete(d.nodes, rp)
				w.WriteHeader(http.StatusCreated)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
	case http.MethodDelete:
		if _, ok := d.nodes[rp]; !ok {
			w.WriteHeader(http.StatusNotFound)
		} else {
			delete(d.nodes, rp)
			w.WriteHeader(http.StatusNoContent)
		}
	}
}
