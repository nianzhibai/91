package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/nianzhibai/91/backend/internal/applog"
)

func headerContainsToken(header http.Header, name, want string) bool {
	for _, value := range header.Values(name) {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}

func TestCORSMiddleware(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		allowed         []string
		method, origin  string
		wantCode        int
		wantCalled      bool
		wantAllowOrigin string
		wantCreds       string
		checkPreflight  bool
	}{
		{"whitelisted GET", []string{"https://video.example.com"}, http.MethodGet, "https://video.example.com", http.StatusOK, true, "https://video.example.com", "true", false},
		{"unknown GET", []string{"https://video.example.com"}, http.MethodGet, "https://evil.com", http.StatusOK, true, "", "", false},
		{"same-origin GET", []string{"https://video.example.com"}, http.MethodGet, "", http.StatusOK, true, "", "", false},
		{"wildcard ignored", []string{"*", "  ", "https://video.example.com"}, http.MethodGet, "https://anywhere.example", http.StatusOK, true, "", "", false},
		{"unknown preflight", []string{"https://video.example.com"}, http.MethodOptions, "https://evil.com", http.StatusForbidden, false, "", "", false},
		{"whitelisted preflight", []string{"https://video.example.com"}, http.MethodOptions, "https://video.example.com", http.StatusNoContent, false, "https://video.example.com", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			handler := corsMiddleware(tc.allowed)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(tc.method, "/admin/api/config.yaml", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.method == http.MethodOptions {
				req.Header.Set("Access-Control-Request-Method", "PUT")
				req.Header.Set("Access-Control-Request-Headers", "Content-Type, If-Match")
			}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != tc.wantCode || called != tc.wantCalled {
				t.Fatalf("status=%d called=%v, want %d/%v", rr.Code, called, tc.wantCode, tc.wantCalled)
			}
			if got := rr.Header().Get("Access-Control-Allow-Origin"); got != tc.wantAllowOrigin {
				t.Fatalf("Allow-Origin = %q, want %q", got, tc.wantAllowOrigin)
			}
			if got := rr.Header().Get("Access-Control-Allow-Credentials"); got != tc.wantCreds {
				t.Fatalf("Allow-Credentials = %q, want %q", got, tc.wantCreds)
			}
			if tc.wantAllowOrigin != "" && !headerContainsToken(rr.Header(), "Vary", "Origin") {
				t.Fatalf("Vary = %v, want Origin", rr.Header().Values("Vary"))
			}
			if tc.checkPreflight {
				if rr.Header().Get("Access-Control-Allow-Methods") == "" {
					t.Fatal("missing Allow-Methods")
				}
				for _, h := range []string{"If-Match", "Range"} {
					if !strings.Contains(rr.Header().Get("Access-Control-Allow-Headers"), h) {
						t.Errorf("Allow-Headers missing %s", h)
					}
				}
				for _, h := range []string{"ETag", "Content-Range", "Content-Disposition"} {
					if !strings.Contains(rr.Header().Get("Access-Control-Expose-Headers"), h) {
						t.Errorf("Expose-Headers missing %s", h)
					}
				}
			}
		})
	}
}

func TestResponseCompressionMiddleware(t *testing.T) {
	t.Parallel()
	largeJSON := strings.Repeat(`{"title":"benchmark"}`, 256)

	t.Run("compresses large json with brotli", func(t *testing.T) {
		h := responseCompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, largeJSON)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/list", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0.5, br;q=1")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Header().Get("Content-Encoding") != "br" || !headerContainsToken(rr.Header(), "Vary", "Accept-Encoding") {
			t.Fatalf("headers = %v", rr.Header())
		}
		decoded, err := io.ReadAll(brotli.NewReader(rr.Body))
		if err != nil || string(decoded) != largeJSON {
			t.Fatalf("brotli decode failed: err=%v len=%d", err, len(decoded))
		}
	})

	t.Run("compresses large error with gzip", func(t *testing.T) {
		payload := strings.Repeat("upstream failure ", 256)
		h := responseCompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/list", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadGateway || rr.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("status=%d encoding=%q", rr.Code, rr.Header().Get("Content-Encoding"))
		}
		reader, err := gzip.NewReader(rr.Body)
		if err != nil {
			t.Fatal(err)
		}
		if decoded, err := io.ReadAll(reader); err != nil || string(decoded) != payload {
			t.Fatalf("gzip decode mismatch: err=%v", err)
		}
	})

	t.Run("skips small media early-flush and special responses", func(t *testing.T) {
		large := strings.Repeat("response", responseCompressionThreshold)
		for _, tc := range []struct {
			name, method, path, body, rangeHdr string
			status                             int
			flush                              bool
		}{
			{"small", http.MethodGet, "/api/settings/theme", `{"theme":"dark"}`, "", http.StatusOK, false},
			{"media", http.MethodGet, "/p/preview/video", large, "", http.StatusOK, false},
			{"early-flush", http.MethodGet, "/admin/api/backups/id/restore", large, "", http.StatusOK, true},
			{"head", http.MethodHead, "/api/list", "", "", http.StatusOK, false},
			{"range", http.MethodGet, "/api/list", large, "bytes=0-99", http.StatusPartialContent, false},
			{"not-modified", http.MethodGet, "/api/list", "", "", http.StatusNotModified, false},
		} {
			h := responseCompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				if tc.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", "bytes 0-99/1000")
				}
				if tc.flush {
					w.(http.Flusher).Flush()
				} else if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
				}
				if tc.body != "" {
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Accept-Encoding", "br, gzip")
			if tc.rangeHdr != "" {
				req.Header.Set("Range", tc.rangeHdr)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.status || rr.Header().Get("Content-Encoding") != "" || rr.Body.String() != tc.body {
				t.Fatalf("%s: code=%d encoding=%q bodyLen=%d", tc.name, rr.Code, rr.Header().Get("Content-Encoding"), rr.Body.Len())
			}
		}
	})
}

func TestNegotiateResponseEncoding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ header, want string }{
		{"gzip, br", "br"},
		{"br;q=0, gzip;q=0.4", "gzip"},
		{"gzip;q=0, *;q=0.2", "br"},
		{"br;q=0, gzip;q=0", ""},
		{"identity", ""},
	} {
		if got := negotiateResponseEncoding([]string{tc.header}); got != tc.want {
			t.Errorf("negotiateResponseEncoding(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestRequestLogMiddleware(t *testing.T) {
	var console bytes.Buffer
	rt, err := applog.OpenRuntime(applog.RuntimeConfig{
		Directory: t.TempDir(), Level: applog.LevelInfo, ConsoleFormat: applog.ConsoleFormatText,
		ConsoleWriter: &console, FileEnabled: true, MaxTotalSizeBytes: 4 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	prev := slog.Default()
	slog.SetDefault(rt.Logger())
	t.Cleanup(func() { slog.SetDefault(prev) })

	var capturedReqID string
	router := chi.NewRouter()
	router.Use(requestLogMiddleware())
	router.Use(middleware.Recoverer)
	router.Get("/api/list", func(w http.ResponseWriter, r *http.Request) {
		capturedReqID = applog.ContextFields(r.Context()).RequestID
		if r.URL.Query().Get("deviceCode") != "private-code" {
			t.Error("request query was mutated")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	router.Route("/admin/api", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(applog.QuietRequestLog)
			r.Get("/drives/{id}/runtime", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			r.Get("/logs", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		})
		r.With(applog.SkipSuccessRequestLog).Get("/logs/stream", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	router.Get("/api/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })

	// Quiet and skip-success 200 routes produce no access logs.
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/api/drives/one/runtime", nil))
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/api/logs/stream", nil))
	if console.Len() != 0 {
		t.Fatalf("quiet/stream 200 logged: %q", console.String())
	}

	// Normal request: XFF remote, server-generated X-Request-ID, query credentials redacted.
	req := httptest.NewRequest(http.MethodGet, "/api/list?deviceCode=private-code&loginUuid=private-uuid", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("X-Forwarded-For", "203.0.113.25")
	req.Header.Set("X-Request-ID", "untrusted-client-value")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if capturedReqID == "" || capturedReqID == "untrusted-client-value" || rr.Header().Get("X-Request-ID") != capturedReqID {
		t.Fatal("request ID was not generated and propagated")
	}

	// Quiet 401 is logged as warn with route pattern.
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/admin/api/logs", nil))

	// Panic is recovered with stack and matching request ID.
	panicRR := httptest.NewRecorder()
	router.ServeHTTP(panicRR, httptest.NewRequest(http.MethodGet, "/api/panic", nil))
	if panicRR.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d", panicRR.Code)
	}

	httpLogs, err := rt.Store().Query(context.Background(), applog.Query{Source: applog.SourceHTTP, Limit: 10})
	if err != nil || len(httpLogs.Entries) != 3 {
		t.Fatalf("http logs = %+v err=%v", httpLogs, err)
	}
	listEntry := httpLogs.Entries[0]
	if listEntry.RequestID != capturedReqID || listEntry.HTTP == nil || listEntry.HTTP.Remote != "203.0.113.25" || listEntry.HTTP.Status != http.StatusNoContent {
		t.Fatalf("list entry = %+v", listEntry)
	}
	if strings.Contains(console.String()+listEntry.Message+listEntry.HTTP.Path, "private-") {
		t.Fatal("credential leaked into logs")
	}
	if quietErr := httpLogs.Entries[1]; quietErr.Level != applog.LevelWarn || quietErr.HTTP == nil || quietErr.HTTP.Route != "/admin/api/logs" {
		t.Fatalf("quiet 401 entry = %+v", quietErr)
	}
	panicLogs, err := rt.Store().Query(context.Background(), applog.Query{Source: applog.SourceApp, Levels: []applog.Level{applog.LevelError}, Limit: 10})
	if err != nil || len(panicLogs.Entries) != 1 || panicLogs.Entries[0].Stack == "" || panicLogs.Entries[0].RequestID != panicRR.Header().Get("X-Request-ID") {
		t.Fatalf("panic logs = %+v err=%v", panicLogs, err)
	}
}

func TestRequestLogLevelPolicy(t *testing.T) {
	t.Parallel()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name    string
		req     *http.Request
		mode    applog.RequestLogMode
		status  int
		elapsed time.Duration
		want    applog.Level
	}{
		{"default 200", nil, applog.RequestLogDefault, 200, 10 * time.Millisecond, applog.LevelInfo},
		{"quiet fast 200", nil, applog.RequestLogQuiet, 200, time.Second - time.Nanosecond, ""},
		{"quiet slow 200", nil, applog.RequestLogQuiet, 200, time.Second, applog.LevelWarn},
		{"quiet 401", nil, applog.RequestLogQuiet, 401, 2 * time.Millisecond, applog.LevelWarn},
		{"quiet 503", nil, applog.RequestLogQuiet, 503, 2 * time.Millisecond, applog.LevelError},
		{"stream long 200", nil, applog.RequestLogSkipSuccess, 200, time.Hour, ""},
		{"stream 503", nil, applog.RequestLogSkipSuccess, 503, time.Second, applog.LevelError},
		{"client canceled", httptest.NewRequest(http.MethodGet, "/api/list", nil).WithContext(canceledCtx), applog.RequestLogDefault, 500, 0, applog.LevelWarn},
	} {
		if got := requestLogLevel(tc.req, tc.mode, tc.status, tc.elapsed); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
