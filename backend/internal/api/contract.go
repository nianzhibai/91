package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/go-chi/chi/v5"
	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/httpapi"
)

//go:embed openapi.json
var openAPIDocument []byte

var (
	openAPICacheOnce sync.Once
	openAPIETag      string
	openAPIBrotli    []byte
	openAPIGzip      []byte
)

func initOpenAPICache() {
	openAPICacheOnce.Do(func() {
		sum := sha256.Sum256(openAPIDocument)
		openAPIETag = fmt.Sprintf(`W/"%x"`, sum[:16])

		var brBuf bytes.Buffer
		brw := brotli.NewWriterLevel(&brBuf, 5)
		if _, err := brw.Write(openAPIDocument); err == nil && brw.Close() == nil {
			openAPIBrotli = brBuf.Bytes()
		}

		var gzBuf bytes.Buffer
		gzw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
		if err == nil {
			if _, err := gzw.Write(openAPIDocument); err == nil && gzw.Close() == nil {
				openAPIGzip = gzBuf.Bytes()
			}
		}
	})
}

func (a *AdminServer) registerAuthRoutes(r chi.Router) {
	r.With(applog.QuietRequestLog).Get("/setup", a.handleSetupStatus)
	r.Post("/setup", a.handleSetup)
	r.Post("/login", a.handleLogin)
	r.Post("/logout", a.handleLogout)
	r.With(applog.QuietRequestLog).Get("/me", a.handleMe)
}

func (a *AdminServer) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"name": "91", "version": a.installedVersion(), "apiVersion": httpapi.Version,
		"auth":      map[string]string{"type": "cookie", "login": "/api/auth/login", "session": "/api/auth/me"},
		"endpoints": map[string]string{"openapi": "/api/openapi.json", "media": "/p/", "admin": "/admin/api"},
	})
}

func handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	initOpenAPICache()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", openAPIETag)
	w.Header().Add("Vary", "Accept-Encoding")
	if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, openAPIETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	ae := strings.ToLower(r.Header.Get("Accept-Encoding"))
	if len(openAPIBrotli) > 0 && strings.Contains(ae, "br") && !strings.Contains(ae, "br;q=0") {
		w.Header().Set("Content-Encoding", "br")
		_, _ = w.Write(openAPIBrotli)
		return
	}
	if len(openAPIGzip) > 0 && strings.Contains(ae, "gzip") && !strings.Contains(ae, "gzip;q=0") {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(openAPIGzip)
		return
	}
	_, _ = w.Write(openAPIDocument)
}
