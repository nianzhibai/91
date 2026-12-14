package streamhttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHasSensitiveHeaders(t *testing.T) {
	if HasSensitiveHeaders(http.Header{"User-Agent": {"browser"}}) {
		t.Error("ordinary headers reported sensitive")
	}
	for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		if !HasSensitiveHeaders(http.Header{key: {"secret"}}) {
			t.Errorf("%s alone must be treated as sensitive", key)
		}
	}
}

func TestLoopbackRelayKeepsCredentialsOutOfCrossOriginRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("credentials leaked to target: %#v", r.Header)
		}
		if r.Header.Get("Range") != "bytes=1-3" {
			t.Errorf("Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 1-3/5")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "bcd")
	}))
	t.Cleanup(target.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Cookie") != "session=secret" {
			t.Errorf("origin credentials = %#v", r.Header)
		}
		http.Redirect(w, r, target.URL+"/video", http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	localURL, cleanup, err := StartLoopbackRelay(context.Background(), origin.URL+"/source", http.Header{
		"Authorization": {"Bearer secret"},
		"Cookie":        {"session=secret"},
	})
	if err != nil {
		t.Fatalf("StartLoopbackRelay: %v", err)
	}
	defer cleanup()
	req, _ := http.NewRequest(http.MethodGet, localURL, nil)
	req.Header.Set("Range", "bytes=1-3")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("relay request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || string(body) != "bcd" || resp.Header.Get("Content-Range") != "bytes 1-3/5" {
		t.Fatalf("response status=%d headers=%#v body=%q", resp.StatusCode, resp.Header, body)
	}
}

func TestClientCrossOriginRedirectHeaders(t *testing.T) {
	const explicitReferer = "https://provider.example/"
	for _, tc := range []struct {
		name        string
		sendReferer string
		wantReferer string
	}{
		{"drops implicit referer and credentials", "", ""},
		{"preserves explicit provider referer", explicitReferer, explicitReferer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Referer"); got != tc.wantReferer {
					t.Errorf("Referer = %q, want %q", got, tc.wantReferer)
				}
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("credentials leaked: %#v", r.Header)
				}
				if r.Header.Get("Range") != "bytes=2-5" || r.Header.Get("User-Agent") != "91-webdav" {
					t.Errorf("range/ua = %q / %q", r.Header.Get("Range"), r.Header.Get("User-Agent"))
				}
				w.Header().Set("Content-Range", "bytes 2-5/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "2345")
			}))
			t.Cleanup(cdn.Close)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Basic secret" {
					t.Errorf("origin Authorization = %q", r.Header.Get("Authorization"))
				}
				http.Redirect(w, r, cdn.URL+"/video.mp4", http.StatusFound)
			}))
			t.Cleanup(origin.Close)

			req, _ := http.NewRequest(http.MethodGet, origin.URL+"/dav/video.mp4", nil)
			req.Header.Set("Authorization", "Basic secret")
			req.Header.Set("Cookie", "session=secret")
			req.Header.Set("Range", "bytes=2-5")
			req.Header.Set("User-Agent", "91-webdav")
			if tc.sendReferer != "" {
				req.Header.Set("Referer", tc.sendReferer)
			}
			resp, err := NewClient(0).Do(req)
			if err != nil {
				t.Fatalf("redirected request: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" {
				t.Fatalf("response = status %d body %q", resp.StatusCode, body)
			}
		})
	}
}
