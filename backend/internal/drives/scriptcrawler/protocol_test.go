package scriptcrawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func documentedPython(t *testing.T, marker string) string {
	t.Helper()
	data, err := os.ReadFile("../../../../docs/CRAWLER_PROTOCOL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(data), "<!-- "+marker+" -->")
	if !ok {
		t.Fatalf("missing code marker %q", marker)
	}
	_, after, ok = strings.Cut(after, "```python\n")
	if !ok {
		t.Fatal("missing Python code")
	}
	code, _, ok := strings.Cut(after, "\n```")
	if !ok {
		t.Fatal("missing code fence")
	}
	return code + "\n"
}

func documentedSiteTemplate(t *testing.T) string {
	t.Helper()
	source := documentedPython(t, "crawler-v3-template")
	functions := documentedPython(t, "crawler-v3-site-functions")
	start := strings.Index(source, "def discover(")
	end := strings.Index(source, "def main():")
	if start < 0 || end < start {
		t.Fatal("missing template functions")
	}
	return source[:start] + functions + "\n" + source[end:]
}

func startDocumentSession(t *testing.T, source string, config any) *scriptSession {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "crawler.py")
	if _, err := ExtractMetadata(source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	job := map[string]any{"protocol": ProtocolV3, "task_id": "doc-test", "crawler_id": "doc", "feed_id": "hot", "work_dir": dir}
	if config != nil {
		job["config"] = config
	}
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	jobPath := filepath.Join(dir, "job.json")
	if err := os.WriteFile(jobPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := startSession(context.Background(), sessionConfig{ScriptPath: script, JobPath: jobPath, WorkDir: dir, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

func TestDocumentedTemplateContract(t *testing.T) {
	ctx := context.Background()
	source := documentedPython(t, "crawler-v3-template")

	t.Run("default_config_and_utf8", func(t *testing.T) {
		t.Setenv("PYTHONIOENCODING", "ascii")
		session := startDocumentSession(t, source, nil)
		page, err := session.Discover(ctx, nil, 1)
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("default config discovery: %+v %v", page, err)
		}
		item, err := session.Resolve(ctx, page.Items[0])
		if err != nil || item.Title == "" || !utf8.ValidString(item.Title) {
			t.Fatalf("UTF-8 response: %+v %v", item, err)
		}
		if err := session.Stop(ctx, "source_exhausted"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("discover_resolve_identity_and_error", func(t *testing.T) {
		rows := []map[string]string{
			{"id": "ignored", "feed": "latest"},
			{"id": "first", "feed": "hot", "title": "First", "media_url": "https://example.com/one.mp4"},
			{"id": "second", "feed": "hot", "title": "Second", "media_url": "https://example.com/two.mp4"},
		}
		session := startDocumentSession(t, source, map[string]any{"items": rows})
		page, err := session.Discover(ctx, nil, 1)
		if err != nil || len(page.Items) != 1 || page.NextCursor == nil {
			t.Fatalf("%+v %v", page, err)
		}
		if again, err := session.Discover(ctx, nil, 1); err != nil || again.Items[0].SourceID != "first" {
			t.Fatalf("retry changed cursor: %+v %v", again, err)
		}
		if item, err := session.Resolve(ctx, page.Items[0]); err != nil || item.SourceID != "first" {
			t.Fatalf("%+v %v", item, err)
		}
		if item, err := session.Resolve(ctx, Candidate{DiscoveryKey: "detail:first", SourceID: "stable-1", Locator: json.RawMessage(`{"id":"first"}`)}); err != nil || item.SourceID != "stable-1" {
			t.Fatalf("candidate identity lost: %+v %v", item, err)
		}
		if last, err := session.Discover(ctx, page.NextCursor, 1); err != nil || last.NextCursor != nil || last.Items[0].SourceID != "second" {
			t.Fatalf("%+v %v", last, err)
		}
		_, err = session.Resolve(ctx, Candidate{DiscoveryKey: "missing", Locator: json.RawMessage(`{"id":"missing"}`)})
		if failure, ok := err.(*ScriptError); !ok || failure.Code != "not_found" || failure.Scope != "item" {
			t.Fatalf("error=%v", err)
		}
		if err := session.Stop(ctx, "source_exhausted"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rejects_non_object_config", func(t *testing.T) {
		for _, cfg := range []any{"invalid", []string{}, json.RawMessage(`null`)} {
			session := startDocumentSession(t, source, cfg)
			if _, err := session.Discover(ctx, nil, 1); err == nil {
				t.Fatalf("accepted non-object config %T", cfg)
			}
			session.Close()
		}
	})

	t.Run("error_message_byte_limit", func(t *testing.T) {
		longMsg, _ := json.Marshal("err:" + strings.Repeat("错", 4000))
		for _, expr := range []string{
			`SourceError("source", "parse_failed", ` + string(longMsg) + `)`,
			`ValueError(` + string(longMsg) + `)`,
			`SourceError("source", "parse_failed", "")`,
		} {
			override := "\ndef discover(job, cursor, limit, deadline_at):\n    raise " + expr + "\n"
			mod := strings.Replace(source, "\nif __name__ == \"__main__\":", override+"\nif __name__ == \"__main__\":", 1)
			session := startDocumentSession(t, mod, map[string]any{})
			_, err := session.Discover(ctx, nil, 1)
			var failure *ScriptError
			if !errors.As(err, &failure) || failure.Code != "parse_failed" || failure.Message == "" || len(failure.Message) > 8192 || !utf8.ValidString(failure.Message) {
				t.Fatalf("expr=%s invalid error: %v", expr, err)
			}
			if err := session.Stop(ctx, "source_exhausted"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestDocumentedSiteFunctionsContract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	siteSource := documentedSiteTemplate(t)

	t.Run("pagination_headers_and_identity", func(t *testing.T) {
		var base string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/videos":
				if r.URL.Query().Get("sort") != "hot" {
					t.Error("site example did not request selected feed")
				}
				fmt.Fprintf(w, `{"items":[{"id":"1","detail_url":%q},{"id":"2","detail_url":%q}],"has_more":false}`, base+"/detail/1", base+"/detail/2")
			case "/api/videos/1":
				fmt.Fprintf(w, `{"id":"1","title":"Example","video_url":%q}`, base+"/media.mp4")
			case "/api/videos/locator-1":
				fmt.Fprintf(w, `{"id":"locator-1","title":"Video","video_url":%q}`, base+"/media.mp4")
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		base = server.URL
		session := startDocumentSession(t, siteSource, map[string]any{"base_url": base})

		first, err := session.Discover(ctx, nil, 1)
		if err != nil || len(first.Items) != 1 || first.NextCursor == nil || *first.NextCursor != "1:1" {
			t.Fatalf("%+v %v", first, err)
		}
		if item, err := session.Resolve(ctx, first.Items[0]); err != nil || item.Media.Headers["Referer"] != base+"/detail/1" {
			t.Fatalf("%+v %v", item, err)
		}
		cand := Candidate{DiscoveryKey: "detail:1", SourceID: "stable-video-1", Locator: json.RawMessage(`{"id":"locator-1","detail_url":"https://example.com/detail/1"}`)}
		if item, err := session.Resolve(ctx, cand); err != nil || item.SourceID != cand.SourceID {
			t.Fatalf("site candidate identity: %+v %v", item, err)
		}
		if second, err := session.Discover(ctx, first.NextCursor, 1); err != nil || second.NextCursor != nil || second.Items[0].SourceID != "2" {
			t.Fatalf("%+v %v", second, err)
		}
		if err := session.Stop(ctx, "target_reached"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("error_classification", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, code, scope string
			status                  int
			headers                 map[string]string
			discover, network       bool
		}{
			{name: "list_json", body: "invalid-json", code: "parse_failed", scope: "source", discover: true},
			{name: "wrong_video", body: `{"id":"other","title":"Other","video_url":"https://example.com/v.mp4"}`, code: "parse_failed", scope: "item"},
			{name: "network", code: "source_unavailable", scope: "item", network: true},
			{name: "cloudflare_challenge", status: http.StatusForbidden, headers: map[string]string{"Server": "cloudflare", "Cf-Mitigated": "challenge"}, body: "<html><title>Just a moment...</title></html>", code: "auth_required", scope: "source", discover: true},
			{name: "plain_403", status: http.StatusForbidden, body: "Forbidden", code: "auth_required", scope: "source", discover: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					for k, v := range tc.headers {
						w.Header().Set(k, v)
					}
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				if tc.network {
					server.Close()
				}
				session := startDocumentSession(t, siteSource, map[string]any{"base_url": server.URL})
				var err error
				if tc.discover {
					_, err = session.Discover(ctx, nil, 1)
				} else {
					_, err = session.Resolve(ctx, Candidate{DiscoveryKey: "detail:1", SourceID: "1", Locator: json.RawMessage(`{"id":"1","detail_url":"https://example.com/detail/1"}`)})
				}
				var failure *ScriptError
				if !errors.As(err, &failure) || failure.Code != tc.code || failure.Scope != tc.scope || failure.Retryable != tc.network {
					t.Fatalf("error classification: %v", err)
				}
				if err := session.Stop(ctx, "source_exhausted"); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func writeDryRunScript(t *testing.T, body string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "crawler.py")
	if err := os.WriteFile(script, []byte("CRAWLER_NAME = 'Dry run'\nCRAWLER_PROTOCOL = 'crawler.v3'\n"+pythonSessionPrelude+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return script
}

func dryRunURLScript(url string) string {
	return fmt.Sprintf(`c=read(); send(c,"page",items=[dict(discovery_key="one",source_id="123",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="123",title="Test Video",media=dict(type="url",url=%q,headers={"X-Test":"media"}))
print("diagnostic",file=sys.stderr,flush=True)
stop()
`, url)
}

func TestDryRunMediaProbeFeedsAndOrdering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Probe sends Range+media headers before stopping the session and handles 200 vs 403.
	for _, status := range []int{200, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "stopped")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Errorf("script stopped before media probe: %v", err)
				}
				if r.Header.Get("Range") != "bytes=0-0" || r.Header.Get("X-Test") != "media" {
					t.Error("missing media headers")
				}
				w.Header().Set("Content-Type", "video/mp4")
				w.WriteHeader(status)
			}))
			defer server.Close()
			body := strings.Replace(dryRunURLScript(server.URL), "stop()", fmt.Sprintf(`stop();open(%q,"w").write("stopped")`, marker), 1)
			result := DryRun(ctx, DryRunConfig{ScriptPath: writeDryRunScript(t, body), HTTPClient: server.Client()})
			if result.OK != (status == 200) || len(result.Items) != 1 || result.MediaCheck == nil || result.MediaCheck.Status != status || len(result.Log) == 0 {
				t.Fatalf("%+v", result)
			}
			if status == 200 && strings.Join(result.Validated, ",") != "protocol,media_probe" {
				t.Fatalf("scope: %v", result.Validated)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("script did not stop: %v", err)
			}
		})
	}

	// Media and thumbnail headers stay independent and never inherit DetailURL as Referer.
	received := make(chan http.Header, 2)
	hdrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		_, _ = w.Write([]byte("media"))
	}))
	defer hdrServer.Close()
	if check := probeMediaURL(ctx, DryRunConfig{HTTPClient: hdrServer.Client()}, DryRunItem{MediaURL: hdrServer.URL, DetailURL: "https://example.com/detail"}, map[string]string{"X-Video": "video"}); !check.OK {
		t.Fatal(check)
	}
	if _, err := NewCrawler(CrawlerConfig{HTTPClient: hdrServer.Client()}).downloadAtomic(ctx, MediaRef{Type: "url", URL: hdrServer.URL, Headers: map[string]string{"X-Thumbnail": "thumbnail"}}, filepath.Join(t.TempDir(), "thumb.jpg")); err != nil {
		t.Fatal(err)
	}
	video, thumb := <-received, <-received
	if video.Get("Referer") != "" || thumb.Get("Referer") != "" || video.Get("X-Thumbnail") != "" || thumb.Get("X-Video") != "" {
		t.Fatalf("headers leaked: video=%v thumbnail=%v", video, thumb)
	}

	// Selected and default feeds reach the script; post-stop garbage fails even after receiving an item.
	feedBody := testFeedsDeclaration + `c=read();send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read();send(c,"item",discovery_key="one",source_id="one",title=job["feed_id"],media=dict(type="url",url="https://example.com/video.mp4"))
stop()
`
	for selected, expected := range map[string]string{"hot": "hot", "": "latest"} {
		r := DryRun(ctx, DryRunConfig{ScriptPath: writeDryRunScript(t, feedBody), FeedID: selected, SkipMediaProbe: true})
		if !r.OK || r.FeedID != expected || len(r.Items) != 1 || r.Items[0].Title != expected {
			t.Fatalf("selection=%q result=%+v", selected, r)
		}
	}
	badStop := writeDryRunScript(t, strings.Replace(dryRunURLScript("https://example.com/video"), "stop()", "stop(); print('bad output',flush=True)", 1))
	if r := DryRun(ctx, DryRunConfig{ScriptPath: badStop, SkipMediaProbe: true}); r.OK || len(r.Items) != 1 || !strings.Contains(r.Error, "after stopped") {
		t.Fatalf("expected post-stop failure: %+v", r)
	}
}

func TestDryRunParityAndLimits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// DryRun and production reject the same invalid item and removed file media.
	for _, body := range []string{
		`c=read(); send(c,"page",items=[dict(discovery_key="one",source_id="123",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="other",title="Changed",media=dict(type="url",url="https://example.com/video"))`,
		`c=read(); send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="one",title="Removed mode",media=dict(type="file",path="/tmp/video.mp4"))`,
		`c=read(); send(c,"page",items=[dict(discovery_key="one",locator={})],next_cursor=None)
c=read(); send(c,"item",discovery_key="one",source_id="one",title="Removed thumb",media=dict(type="url",url="https://example.com/video.mp4"),thumbnail=dict(type="file",path="/tmp/thumb.jpg"))`,
	} {
		dry := DryRun(ctx, DryRunConfig{ScriptPath: writeDryRunScript(t, body), SkipMediaProbe: true})
		crawler := newRuntimeTestCrawler(t, body, ProtocolV3, nil)
		res, err := crawler.RunOnce(ctx, 1)
		if err == nil || dry.OK || dry.Error != err.Error() || res.StopReason != "protocol_error" {
			t.Fatalf("dry=%+v production=%+v err=%v", dry, res, err)
		}
	}

	// Timeout and output bounds fail dry run cleanly.
	for _, cfg := range []DryRunConfig{
		{ScriptPath: writeDryRunScript(t, `time.sleep(30)`), Timeout: 60 * time.Millisecond, StopGrace: time.Millisecond},
		{ScriptPath: writeDryRunScript(t, `read(); print("x"*1000,flush=True)`), MaxStdoutBytes: 128},
	} {
		if r := DryRun(ctx, cfg); r.OK || r.Error == "" {
			t.Fatalf("expected failure for %+v, got %+v", cfg, r)
		}
	}

	// Removed feed is rejected before executing script in both Prepare and DryRun.
	c := newRuntimeTestCrawler(t, testFeedsDeclaration+"raise RuntimeError('must not run')", ProtocolV3, func(cfg *CrawlerConfig) { cfg.FeedID = "removed" })
	if _, err := c.Prepare(ctx, 1, ""); err == nil {
		t.Fatal("prepare accepted removed feed")
	}
	if r := DryRun(ctx, DryRunConfig{ScriptPath: c.cfg.ScriptPath, FeedID: "removed"}); r.OK || r.Error == "" {
		t.Fatalf("dry run accepted removed feed: %+v", r)
	}
}

func TestSessionRejectsInvalidMessagesAndExits(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, body, want string }{
		{"no_response", `read()`, "without page"},
		{"plain_stdout", `read(); print("diagnostic", flush=True)`, "JSON objects"},
		{"unknown_field", `c=read(); send(c,"page",items=[],next_cursor=None,extra=1)`, "unknown field"},
		{"wrong_id", `c=read(); c["request_id"]="wrong"; send(c,"page",items=[],next_cursor=None)`, "request_id"},
		{"missing_cursor", `c=read(); send(c,"page",items=[])`, "next_cursor"},
		{"null_items", `c=read(); send(c,"page",items=None,next_cursor=None)`, "null"},
		{"candidate_overflow", `c=read(); send(c,"page",items=[dict(discovery_key=str(i),locator={}) for i in range(c["limit"]+1)],next_cursor=None)`, "at most"},
		{"duplicate_keys", `c=read(); print('{"type":"page","type":"page","request_id":'+json.dumps(c["request_id"])+',"items":[],"next_cursor":null}',flush=True)`, "duplicate field"},
		{"unflushed_line", `c=read(); sys.stdout.write(json.dumps(dict(type="page",request_id=c["request_id"],items=[],next_cursor=None)))`, "incomplete"},
		{"extra_response", `c=read(); send(c,"page",items=[],next_cursor=None); send(c,"page",items=[],next_cursor=None); stop()`, "request_id"},
		{"after_stopped", `c=read(); send(c,"page",items=[],next_cursor=None); stop(); print("unexpected",flush=True)`, "after stopped"},
		{"nonzero_exit", `c=read(); send(c,"page",items=[],next_cursor=None); stop(); sys.exit(7)`, "process exit"},
		{"stop_hang", `c=read(); send(c,"page",items=[],next_cursor=None); stop(); time.sleep(30)`, "did not exit"},
		{"repeat_cursor", `c=read(); send(c,"page",items=[],next_cursor="next"); c=read(); send(c,"page",items=[],next_cursor="next")`, "repeated next_cursor"},
		{"repeat_page", `c=read(); send(c,"page",items=[dict(discovery_key="known",source_id="known",locator={})],next_cursor="next"); c=read(); send(c,"page",items=[dict(discovery_key="known",source_id="known",locator={})],next_cursor=None)`, "repeated discovery page"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newRuntimeTestCrawler(t, tt.body, ProtocolV3, nil)
			if err := c.cfg.Catalog.MarkCrawlerSourceSeen(context.Background(), Kind, c.cfg.Driver.ID(), "known", "imported", "old", "", 1); err != nil {
				t.Fatal(err)
			}
			result, err := c.RunOnce(context.Background(), 1)
			if err == nil || !strings.Contains(err.Error(), tt.want) || result.StopReason != "protocol_error" {
				t.Fatalf("result=%+v err=%v want %s", result, err, tt.want)
			}
		})
	}
}

func TestStrictItemValidationAndOutputLimits(t *testing.T) {
	t.Parallel()
	base := Item{DiscoveryKey: "detail", SourceID: "源站:123/视频", Title: "Title", Media: MediaRef{Type: "url", URL: "https://example.com/video.mp4"}}
	if err := validateItem(base, Candidate{DiscoveryKey: "detail"}); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Item){
		func(i *Item) { i.SourceID = "" },
		func(i *Item) { i.DiscoveryKey = "wrong" },
		func(i *Item) { i.Media.Type = "file" },
		func(i *Item) { i.Media.URL = "" },
		func(i *Item) { i.Media = MediaRef{Type: "url", URL: "file:///etc/passwd"} },
		func(i *Item) {
			i.Media = MediaRef{Type: "url", URL: "https://example.com", Headers: map[string]string{"X-Test": "a\r\nb"}}
		},
		func(i *Item) { i.Thumbnail = &MediaRef{Type: "file", URL: "https://example.com/thumb.jpg"} },
	} {
		item := base
		mutate(&item)
		if err := validateItem(item, Candidate{DiscoveryKey: "detail"}); err == nil {
			t.Fatalf("accepted invalid item %+v", item)
		}
	}
	var response itemResponse
	for _, raw := range []string{
		`{"type":"item","request_id":"1","media_url":"https://example.com"}`,
		`{"type":"item","request_id":"1","media":{"type":"file","path":"/tmp/video.mp4"}}`,
		`{"type":"item","request_id":"1","media":{"type":"url","url":"https://example.com/video.mp4","path":"/tmp/video.mp4"}}`,
		`{"type":"item","request_id":"1","thumbnail":{"type":"file","path":"/tmp/thumb.jpg"}}`,
	} {
		if err := strictDecode([]byte(raw), &response); err == nil {
			t.Fatalf("accepted removed media field: %s", raw)
		}
	}
	for _, lim := range []struct {
		line  int
		total int64
	}{{16, 100}, {100, 16}} {
		var got error
		for output := range scanScriptOutput(context.Background(), strings.NewReader(strings.Repeat("x", 32)+"\n"), lim.line, lim.total) {
			got = output.err
		}
		if got == nil {
			t.Fatalf("missing output limit error for %+v", lim)
		}
	}
}
