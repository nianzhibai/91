package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/frontend"
	"github.com/nianzhibai/91/backend/internal/requestmeta"
)

const (
	frontendHashedAssetCacheControl      = "public, max-age=31536000, immutable"
	frontendUnversionedAssetCacheControl = "no-cache"
)

const (
	responseCompressionThreshold = 1024
	responseBrotliQuality        = 4
	responseBrotliLGWin          = 18 // 256 KiB window vs 4.26 MiB default: ~16x smaller per-encoder ring buffer
)

var (
	brotliWriterPool = sync.Pool{
		New: func() any {
			return brotli.NewWriterOptions(io.Discard, brotli.WriterOptions{
				Quality: responseBrotliQuality,
				LGWin:   responseBrotliLGWin,
			})
		},
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}
)

var dynamicCompressibleContentTypes = map[string]struct{}{
	"application/javascript":    {},
	"application/json":          {},
	"application/manifest+json": {},
	"application/x-javascript":  {},
	"image/svg+xml":             {},
	"text/css":                  {},
	"text/html":                 {},
	"text/javascript":           {},
	"text/plain":                {},
}

type panicLogEntry struct {
	request *http.Request
	remote  string
}

func (panicLogEntry) Write(int, int, http.Header, time.Duration, any) {}

func (e panicLogEntry) Panic(value any, stack []byte) {
	var httpRec *applog.HTTPRecord
	if e.request != nil {
		httpRec = &applog.HTTPRecord{
			Method: applog.Method(e.request.Method),
			Path:   applog.RedactURL(e.request.URL.RequestURI()),
			Route:  requestLogRoute(e.request),
			Status: http.StatusInternalServerError,
			Remote: e.remote,
		}
	}
	ctx := context.Background()
	if e.request != nil {
		ctx = e.request.Context()
	}
	applog.LogPanic(ctx, httpRec, value, stack)
}

// requestLogMiddleware assigns a server-generated request ID, attaches a
// mutable RequestLogHint for inner route groups, hooks chi Recoverer panics,
// and emits one structured HTTP access record on completion.
func requestLogMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			requestID := applog.NewID()
			remote := requestmeta.ClientIP(r)
			if remote == "" {
				remote = r.RemoteAddr
			}

			ctx := context.WithValue(r.Context(), middleware.RequestIDKey, requestID)
			ctx = applog.WithFields(ctx, applog.Fields{RequestID: requestID})
			ctx, hint := applog.WithRequestLogHint(ctx)
			r = r.WithContext(ctx)
			r = middleware.WithLogEntry(r, panicLogEntry{request: r, remote: remote})
			w.Header().Set("X-Request-ID", requestID)

			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			elapsed := time.Since(started)
			status := ww.Status()
			level := requestLogLevel(r, hint.Mode, status, elapsed)
			if level == "" {
				return
			}
			target := applog.RedactURL(r.URL.RequestURI())
			if target == "" {
				target = "/"
			}
			applog.LogHTTP(r.Context(), level, applog.HTTPRecord{
				Method:     applog.Method(r.Method),
				Path:       target,
				Route:      requestLogRoute(r),
				Status:     status,
				Bytes:      ww.BytesWritten(),
				DurationMs: math.Round(float64(elapsed.Microseconds())/10.0) / 100.0,
				Remote:     remote,
			}, "")
		})
	}
}

// corsMiddleware 返回一个 chi 中间件，按白名单匹配 Origin 决定是否回写
// CORS 响应头。
//
// 设计要点：
//   - 不再反射任意 Origin。Origin 必须出现在 allowedOrigins 中才会得到
//     Access-Control-Allow-Origin / Allow-Credentials 的"放行"响应头；
//     不在白名单的跨源请求拿不到这些头，浏览器会拒绝读响应内容。
//   - 同源请求（浏览器不发 Origin 头，或 Origin 等于自己）不需要 CORS 头，
//     直接放行。
//   - 始终带 Vary: Origin，避免反代缓存把 A Origin 的允许头喂给 B Origin。
//   - 对不在白名单的 OPTIONS 预检直接 403，避免被当成"放行"信号。
//
// allowedOrigins 由 config.Server.AllowedOrigins 注入；默认为空 = 完全
// 不允许跨源（最安全的默认值，同源部署不受影响）。
func corsMiddleware(allowedOrigins []string) func(http.Handler) http.Handler {
	allow := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		o = strings.TrimSpace(o)
		if o == "" || o == "*" {
			// 通配符在带 cookie 的 CORS 下没意义且危险，直接忽略
			continue
		}
		allow[o] = struct{}{}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")

			// 任何走过 CORS 检查的响应都要带 Vary: Origin，避免缓存污染。
			w.Header().Add("Vary", "Origin")

			isAllowedOrigin := false
			if origin != "" {
				_, isAllowedOrigin = allow[origin]
			}

			if isAllowedOrigin {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Methods", "GET,HEAD,POST,PUT,DELETE,OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, If-Match, Range")
				w.Header().Set("Access-Control-Expose-Headers", "ETag, Content-Disposition, Content-Range, Accept-Ranges, X-Request-ID, Retry-After")
				w.Header().Set("Access-Control-Max-Age", "600")
			}

			if r.Method == http.MethodOptions {
				// 预检请求：只对白名单 Origin 返回 204；否则 403 让浏览器把请求拦下来。
				// 同源场景一般不会触发预检（浏览器只在跨源 + 复杂请求时才发 OPTIONS）。
				if isAllowedOrigin {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if origin != "" {
					http.Error(w, "cors: origin not allowed", http.StatusForbidden)
					return
				}
				// 没带 Origin 的 OPTIONS 不是 CORS 预检（可能是健康检查工具），
				// 直接交给下游处理。
			}

			next.ServeHTTP(w, r)
		})
	}
}

// responseCompressionMiddleware compresses bounded textual responses after
// their content type and size are known. Media proxy routes and range requests
// bypass the wrapper entirely. An early explicit Flush commits the buffered
// response uncompressed; after compression has started, Flush propagates
// through both the encoder and the underlying writer.
func responseCompressionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Header.Get("Range") != "" || isMediaRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		writer := &thresholdCompressionWriter{
			ResponseWriter: w,
			acceptEncoding: r.Header.Values("Accept-Encoding"),
			status:         http.StatusOK,
		}
		next.ServeHTTP(writer, r)
		_ = writer.finish()
	})
}

func isMediaRoute(requestPath string) bool {
	return requestPath == "/p" || strings.HasPrefix(requestPath, "/p/")
}

type thresholdCompressionWriter struct {
	http.ResponseWriter
	buffer         bytes.Buffer
	acceptEncoding []string
	encoding       string
	status         int
	wroteHeader    bool
	committed      bool
	target         io.Writer
	brotliWriter   *brotli.Writer
	gzipWriter     *gzip.Writer
}

func (w *thresholdCompressionWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *thresholdCompressionWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
}

func (w *thresholdCompressionWriter) Write(payload []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.committed {
		return w.target.Write(payload)
	}
	if !w.responseCanBeCompressed() {
		if err := w.commit(false); err != nil {
			return 0, err
		}
		return w.target.Write(payload)
	}
	// Fast path for single-write JSON/text payloads above threshold: commit
	// directly and write payload straight to the compressor without copying
	// into w.buffer first.
	if w.buffer.Len() == 0 && len(payload) >= responseCompressionThreshold {
		if err := w.commit(true); err != nil {
			return 0, err
		}
		return w.target.Write(payload)
	}
	written, err := w.buffer.Write(payload)
	if err != nil {
		return written, err
	}
	if w.buffer.Len() >= responseCompressionThreshold {
		if err := w.commit(true); err != nil {
			return written, err
		}
	}
	return written, nil
}

func (w *thresholdCompressionWriter) Flush() {
	if !w.committed {
		_ = w.commit(false)
	}
	if flusher, ok := w.target.(interface{ Flush() error }); ok {
		_ = flusher.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *thresholdCompressionWriter) finish() error {
	if !w.committed {
		if err := w.commit(w.buffer.Len() >= responseCompressionThreshold); err != nil {
			return err
		}
	}
	if w.brotliWriter != nil {
		err := w.brotliWriter.Close()
		w.brotliWriter.Reset(io.Discard)
		brotliWriterPool.Put(w.brotliWriter)
		w.brotliWriter = nil
		return err
	}
	if w.gzipWriter != nil {
		err := w.gzipWriter.Close()
		w.gzipWriter.Reset(io.Discard)
		gzipWriterPool.Put(w.gzipWriter)
		w.gzipWriter = nil
		return err
	}
	return nil
}

func (w *thresholdCompressionWriter) commit(compress bool) error {
	if w.committed {
		return nil
	}
	w.committed = true
	w.target = w.ResponseWriter

	if compress && w.responseCanBeCompressed() {
		addHeaderToken(w.Header(), "Vary", "Accept-Encoding")
		w.encoding = negotiateResponseEncoding(w.acceptEncoding)
		switch w.encoding {
		case "br":
			encoder := brotliWriterPool.Get().(*brotli.Writer)
			encoder.Reset(w.ResponseWriter)
			w.target = encoder
			w.brotliWriter = encoder
			w.Header().Set("Content-Encoding", "br")
		case "gzip":
			encoder := gzipWriterPool.Get().(*gzip.Writer)
			encoder.Reset(w.ResponseWriter)
			w.target = encoder
			w.gzipWriter = encoder
			w.Header().Set("Content-Encoding", "gzip")
		}
		if w.encoding != "" {
			w.Header().Del("Content-Length")
		}
	}

	w.ResponseWriter.WriteHeader(w.status)
	if w.buffer.Len() == 0 {
		return nil
	}
	_, err := w.target.Write(w.buffer.Bytes())
	w.buffer.Reset()
	return err
}

func (w *thresholdCompressionWriter) responseCanBeCompressed() bool {
	if w.status == http.StatusNoContent || w.status == http.StatusNotModified || w.status == http.StatusPartialContent {
		return false
	}
	if w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Range") != "" {
		return false
	}
	contentType := w.Header().Get("Content-Type")
	if index := strings.IndexByte(contentType, ';'); index >= 0 {
		contentType = contentType[:index]
	}
	_, ok := dynamicCompressibleContentTypes[strings.ToLower(strings.TrimSpace(contentType))]
	return ok
}

func negotiateResponseEncoding(values []string) string {
	if len(values) == 0 {
		return ""
	}
	// Zero-allocation fast path for the overwhelming majority of browser headers
	// (no q-values, simple comma-separated token lists).
	if len(values) == 1 && !strings.ContainsRune(values[0], ';') {
		hasGzip := false
		hasStar := false
		raw := values[0]
		for len(raw) > 0 {
			var tok string
			if idx := strings.IndexByte(raw, ','); idx >= 0 {
				tok = raw[:idx]
				raw = raw[idx+1:]
			} else {
				tok = raw
				raw = ""
			}
			tok = strings.TrimSpace(tok)
			if strings.EqualFold(tok, "br") {
				return "br"
			}
			if strings.EqualFold(tok, "gzip") {
				hasGzip = true
			} else if tok == "*" {
				hasStar = true
			}
		}
		if hasStar {
			return "br"
		}
		if hasGzip {
			return "gzip"
		}
		return ""
	}
	qualities := make(map[string]float64)
	specified := make(map[string]bool)
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			parts := strings.Split(item, ";")
			name := strings.ToLower(strings.TrimSpace(parts[0]))
			if name == "" {
				continue
			}
			quality := 1.0
			for _, parameter := range parts[1:] {
				key, raw, found := strings.Cut(strings.TrimSpace(parameter), "=")
				if !found || !strings.EqualFold(strings.TrimSpace(key), "q") {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
			}
			if !specified[name] || quality > qualities[name] {
				qualities[name] = quality
				specified[name] = true
			}
		}
	}
	qualityFor := func(name string) float64 {
		if specified[name] {
			return qualities[name]
		}
		if specified["*"] {
			return qualities["*"]
		}
		return 0
	}
	brotliQuality := qualityFor("br")
	gzipQuality := qualityFor("gzip")
	if brotliQuality <= 0 && gzipQuality <= 0 {
		return ""
	}
	if brotliQuality >= gzipQuality {
		return "br"
	}
	return "gzip"
}

func addHeaderToken(header http.Header, name, token string) {
	for _, value := range header.Values(name) {
		for _, existing := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header.Add(name, token)
}

func mountFrontend(r chi.Router, manager *frontend.Manager) error {
	switch mode := strings.TrimSpace(os.Getenv("VIDEO_FRONTEND_MODE")); mode {
	case "disabled":
		return nil
	case "", "auto":
	default:
		return fmt.Errorf("invalid VIDEO_FRONTEND_MODE %q: expected auto or disabled", mode)
	}
	dir, ok := resolveFrontendDir()
	if !ok {
		if dir := strings.TrimSpace(os.Getenv("VIDEO_FRONTEND_DIR")); dir != "" {
			return fmt.Errorf("VIDEO_FRONTEND_DIR %q must contain index.html or %s", dir, frontend.BundleFile)
		}
	} else {
		site, err := frontend.BuiltinSite(dir)
		if err != nil {
			return err
		}
		slog.Info("serving bundled frontend", "component", applog.ComponentServer, "stage", "frontend", "dir", site)
		dir = site
	}
	if manager != nil {
		serveAsset := func(w http.ResponseWriter, request *http.Request) {
			directory, err := manager.AssetDirectory(chi.URLParam(request, "name"), chi.URLParam(request, "version"))
			if err != nil {
				http.NotFound(w, request)
				return
			}
			asset := chi.URLParam(request, "*")
			if asset == "" || asset == "index.html" || path.Clean(asset) != asset {
				http.NotFound(w, request)
				return
			}
			if info, err := os.Stat(filepath.Join(directory, filepath.FromSlash(asset))); err != nil || !info.Mode().IsRegular() {
				http.NotFound(w, request)
				return
			}
			cloned := request.Clone(request.Context())
			urlCopy := *request.URL
			urlCopy.Path = "/" + asset
			cloned.URL = &urlCopy
			frontendHandler(directory)(w, cloned)
		}
		r.Get(frontend.AssetPrefix+"{name}/{version}/*", serveAsset)
		r.Head(frontend.AssetPrefix+"{name}/{version}/*", serveAsset)
		r.NotFound(func(w http.ResponseWriter, request *http.Request) {
			if strings.HasPrefix(request.URL.Path, frontend.AssetPrefix) {
				http.NotFound(w, request)
				return
			}
			active, err := manager.ActiveDirectory()
			if err != nil {
				// Keep the shipped recovery UI available after an API upgrade.
				active = dir
			}
			frontendHandler(active)(w, request)
		})
		return nil
	}
	if ok {
		r.NotFound(frontendHandler(dir))
	}
	return nil
}

func resolveFrontendDir() (string, bool) {
	candidates := []string{}
	if dir := strings.TrimSpace(os.Getenv("VIDEO_FRONTEND_DIR")); dir != "" {
		candidates = append(candidates, dir)
	} else {
		candidates = append(candidates, "./dist", "../dist")
	}
	for _, dir := range candidates {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		// A directory is either one site or a bundle of shipped frontends.
		for _, marker := range []string{"index.html", frontend.BundleFile} {
			if st, err := os.Stat(filepath.Join(dir, marker)); err == nil && !st.IsDir() {
				return dir, true
			}
		}
	}
	return "", false
}

func frontendHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if dir == "" || r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		if isBackendRoute(r.URL.Path) {
			http.NotFound(w, r)
			return
		}

		cleanPath := path.Clean("/" + r.URL.Path)
		if hasHiddenPathSegment(r.URL.Path) || hasHiddenPathSegment(cleanPath) {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(cleanPath, "/")
		if rel != "" && rel != "." {
			name := filepath.FromSlash(rel)
			assetPath := filepath.Join(dir, name)
			f, encoding, err := openFrontendAsset(r, assetPath, cleanPath)
			if err == nil {
				defer f.Close()
				if st, statErr := f.Stat(); statErr == nil && !st.IsDir() {
					if encoding != "" {
						w.Header().Set("Content-Encoding", encoding)
						if contentType := mime.TypeByExtension(filepath.Ext(name)); contentType != "" {
							w.Header().Set("Content-Type", contentType)
						}
					}
					serveFrontendContent(w, r, cleanPath, f, st)
					return
				}
			}
			if filepath.Ext(name) != "" {
				http.NotFound(w, r)
				return
			}
		}

		index, err := os.Open(filepath.Join(dir, "index.html"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer index.Close()
		info, err := index.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		serveFrontendContent(w, r, "/index.html", index, info)
	}
}

type frontendETagEntry struct {
	info os.FileInfo
	etag string
}

var (
	frontendETagMu    sync.RWMutex
	frontendETagCache = make(map[string]frontendETagEntry)
)

func cachedFrontendWeakETag(file *os.File, info os.FileInfo) (string, error) {
	key := file.Name()

	frontendETagMu.RLock()
	entry, ok := frontendETagCache[key]
	frontendETagMu.RUnlock()
	if ok && entry.info != nil &&
		os.SameFile(entry.info, info) &&
		entry.info.Size() == info.Size() &&
		entry.info.ModTime().Equal(info.ModTime()) {
		return entry.etag, nil
	}

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	etag := fmt.Sprintf(`W/"%x"`, hash.Sum(nil))

	frontendETagMu.Lock()
	if len(frontendETagCache) >= 512 {
		clear(frontendETagCache)
	}
	frontendETagCache[key] = frontendETagEntry{info: info, etag: etag}
	frontendETagMu.Unlock()
	return etag, nil
}

func serveFrontendContent(w http.ResponseWriter, r *http.Request, requestPath string, file *os.File, info os.FileInfo) {
	modified := info.ModTime()
	if strings.HasPrefix(requestPath, "/assets/") {
		w.Header().Set("Cache-Control", frontendHashedAssetCacheControl)
		addHeaderToken(w.Header(), "Vary", "Accept-Encoding")
	} else {
		// Stable URLs can switch to older files on rollback. Only content, not
		// modification time, identifies the representation currently selected.
		etag, err := cachedFrontendWeakETag(file, info)
		if err != nil {
			http.Error(w, "read frontend asset", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", frontendUnversionedAssetCacheControl)
		// Compression can change the wire bytes without changing the content.
		w.Header().Set("ETag", etag)
		// A zero time also ignores If-Modified-Since from previously cached pages.
		modified = time.Time{}
	}
	http.ServeContent(w, r, path.Base(requestPath), modified, file)
}

func openFrontendAsset(r *http.Request, assetPath, requestPath string) (*os.File, string, error) {
	if strings.HasPrefix(requestPath, "/assets/") && r.Header.Get("Range") == "" {
		if encoding := negotiateResponseEncoding(r.Header.Values("Accept-Encoding")); encoding != "" {
			extension := "." + encoding
			if encoding == "gzip" {
				extension = ".gz"
			}
			if file, err := os.Open(assetPath + extension); err == nil {
				return file, encoding, nil
			}
		}
	}
	file, err := os.Open(assetPath)
	return file, "", err
}

func isBackendRoute(p string) bool {
	return p == "/api" ||
		strings.HasPrefix(p, "/api/") ||
		p == "/admin/api" ||
		strings.HasPrefix(p, "/admin/api/") ||
		p == "/p" ||
		strings.HasPrefix(p, "/p/") ||
		p == "/peer" ||
		strings.HasPrefix(p, "/peer/")
}

func hasHiddenPathSegment(p string) bool {
	for _, segment := range strings.Split(p, "/") {
		if strings.HasPrefix(segment, ".") {
			return true
		}
	}
	return false
}

func parseBoolDefault(raw string, def bool) bool {
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return v
}

func parseIntDefault(raw string, def int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}
