package scopedproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTransportUsesProxyOnlyForOptedInContext(t *testing.T) {
	var originCalls, proxyCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		originCalls.Add(1)
		_, _ = io.WriteString(w, "origin")
	}))
	t.Cleanup(origin.Close)

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		if r.URL.Host == "" || !strings.HasSuffix(r.URL.Path, "/proxied") {
			t.Errorf("proxy request URL = %q, want absolute target ending /proxied", r.URL.String())
		}
		_, _ = io.WriteString(w, "proxy")
	}))
	t.Cleanup(proxyServer.Close)

	client := &http.Client{Transport: NewTransport(nil)}
	do := func(ctx context.Context, path string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	if body := do(context.Background(), "/direct"); body != "origin" || originCalls.Load() != 1 || proxyCalls.Load() != 0 {
		t.Fatalf("direct body/calls = %q/%d/%d", body, originCalls.Load(), proxyCalls.Load())
	}
	ctx, err := WithURL(context.Background(), proxyServer.URL)
	if err != nil {
		t.Fatalf("configure proxy: %v", err)
	}
	if body := do(ctx, "/proxied"); body != "proxy" || originCalls.Load() != 1 || proxyCalls.Load() != 1 {
		t.Fatalf("proxied body/calls = %q/%d/%d", body, originCalls.Load(), proxyCalls.Load())
	}
	if body := do(context.Background(), "/direct-after-proxy"); body != "origin" || originCalls.Load() != 2 || proxyCalls.Load() != 1 {
		t.Fatalf("post-proxy direct body/calls = %q/%d/%d", body, originCalls.Load(), proxyCalls.Load())
	}
}

func TestNormalizeSupportedSchemes(t *testing.T) {
	for _, value := range []string{
		"http://127.0.0.1:7890",
		"https://user:pass@proxy.example:443",
		"socks5://127.0.0.1:1080",
		"socks5h://proxy.example:1080",
	} {
		if got, err := Normalize("  " + value + "  "); err != nil || got != value {
			t.Fatalf("Normalize(%q) = %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"proxy.example:7890", "ftp://proxy.example"} {
		if _, err := Normalize(value); err == nil {
			t.Fatalf("Normalize(%q) succeeded", value)
		}
	}
}
