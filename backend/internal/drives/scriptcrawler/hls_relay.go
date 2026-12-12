package scriptcrawler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nianzhibai/91/backend/internal/hlsplaylist"
	"github.com/nianzhibai/91/backend/internal/readretry"
)

const (
	maxHLSPlaylistBytes          = 4 * 1024 * 1024
	defaultHLSPrefetchWorkers    = 4
	defaultHLSPrefetchWindow     = 8
	defaultHLSMaxSegmentBytes    = 16 * 1024 * 1024
	defaultHLSMaxCacheBytes      = 64 * 1024 * 1024
	defaultHLSSegmentMaxAttempts = 3
)

type cachedHLSSegment struct {
	ready     chan struct{}
	status    int
	headers   http.Header
	body      []byte
	tooLarge  bool
	err       error
	accounted int64
}

// hlsRelay keeps all source requests in the importer's HTTP client. FFmpeg
// receives local URLs for playlists, segments, initialization maps and keys,
// so it shares ordinary downloads' proxy, TLS and request-header behavior.
//
// For multi-segment media playlists without byte-range sub-segments, the relay
// lazily prefetches upcoming segments concurrently once FFmpeg starts reading
// full segments, and retries transient segment failures transparently.
type hlsRelay struct {
	ctx          context.Context
	client       *http.Client
	headers      http.Header
	base         url.URL
	stallTimeout time.Duration

	mu        sync.Mutex
	resources map[string]*url.URL
	paths     map[string]string
	firstErr  error

	// Sliding-window prefetch state (protected by mu).
	segmentOrder []string
	segmentIndex map[string]int
	cache        map[string]*cachedHLSSegment
	cacheBytes   int64
	prefetchSem  chan struct{}
	prefetchWG   sync.WaitGroup
}

func startHLSRelay(ctx context.Context, client *http.Client, ref MediaRef) (string, func(), *hlsRelay, error) {
	return startHLSRelayWithOptions(ctx, client, ref, defaultDownloadStallTimeout)
}

func startHLSRelayWithOptions(ctx context.Context, client *http.Client, ref MediaRef, stallTimeout time.Duration) (string, func(), *hlsRelay, error) {
	if client == nil {
		return "", nil, nil, fmt.Errorf("HLS HTTP client is not configured")
	}
	if err := validateHTTPURL(ref.URL); err != nil {
		return "", nil, nil, err
	}
	source, _ := url.Parse(ref.URL)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, fmt.Errorf("start HLS relay: %w", err)
	}
	relayCtx, cancel := context.WithCancel(ctx)
	relay := &hlsRelay{
		ctx:          relayCtx,
		client:       client,
		headers:      mediaRequestHeaders(ref),
		base:         url.URL{Scheme: "http", Host: listener.Addr().String(), Path: "/" + uuid.NewString()},
		stallTimeout: stallTimeout,
		resources:    make(map[string]*url.URL),
		paths:        make(map[string]string),
		segmentIndex: make(map[string]int),
		cache:        make(map[string]*cachedHLSSegment),
		prefetchSem:  make(chan struct{}, defaultHLSPrefetchWorkers),
	}
	input, err := relay.resourceURL(source)
	if err != nil {
		cancel()
		_ = listener.Close()
		return "", nil, nil, err
	}
	server := &http.Server{
		Handler:           relay,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return relayCtx },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	closeRelay := func() {
		cancel()
		_ = server.Close()
		<-done
		relay.prefetchWG.Wait()
		relay.mu.Lock()
		relay.cache = nil
		relay.cacheBytes = 0
		relay.mu.Unlock()
	}
	return input, closeRelay, relay, nil
}

func (h *hlsRelay) resourceURL(source *url.URL) (string, error) {
	if (source.Scheme != "http" && source.Scheme != "https") || source.Host == "" {
		return "", fmt.Errorf("HLS resources must use absolute HTTP(S) URLs")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := source.String()
	resourcePath, ok := h.paths[key]
	if !ok {
		resourcePath = fmt.Sprintf("%s/%d%s", h.base.Path, len(h.resources), path.Ext(source.Path))
		h.resources[resourcePath] = source
		h.paths[key] = resourcePath
	}
	local := h.base
	local.Path = resourcePath
	return local.String(), nil
}

func (h *hlsRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	h.mu.Lock()
	source := h.resources[r.URL.Path]
	segIdx, isSegment := h.segmentIndex[r.URL.Path]
	h.mu.Unlock()
	if source == nil {
		http.NotFound(w, r)
		return
	}

	// Only trigger concurrent segment prefetch on un-ranged GET requests for
	// known media segments from multi-segment non-byterange playlists.
	unrangedSegmentGET := isSegment && r.Method == http.MethodGet &&
		r.URL.RawQuery == "" && r.Header.Get("Range") == "" && r.Header.Get("If-Range") == ""
	if unrangedSegmentGET {
		h.schedulePrefetch(segIdx + 1)
		if entry := h.takePrefetched(r.URL.Path); entry != nil {
			select {
			case <-entry.ready:
			case <-r.Context().Done():
				return
			}
			if !entry.tooLarge {
				if entry.err != nil {
					h.fail(w, entry.err)
					return
				}
				copyHLSHeaders(w.Header(), entry.headers)
				w.WriteHeader(entry.status)
				if _, err := w.Write(entry.body); err != nil {
					h.recordError(err)
				}
				return
			}
		}
	}

	target := *source
	if r.URL.RawQuery != "" {
		if target.RawQuery != "" {
			target.RawQuery += "&"
		}
		target.RawQuery += r.URL.RawQuery
	}

	resp, body, err := h.doUpstreamWithRetry(r.Context(), r.Method, target.String(), r.Header)
	if err != nil {
		h.fail(w, err)
		return
	}
	defer resp.Body.Close()

	prefix, _ := body.Peek(len("#EXTM3U"))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && bytes.Equal(prefix, []byte("#EXTM3U")) {
		data, err := io.ReadAll(io.LimitReader(body, maxHLSPlaylistBytes+1))
		if err == nil && len(data) > maxHLSPlaylistBytes {
			err = fmt.Errorf("HLS playlist exceeds %d bytes", maxHLSPlaylistBytes)
		}
		if err != nil {
			h.fail(w, err)
			return
		}
		base := &target
		if resp.Request != nil && resp.Request.URL != nil {
			base = resp.Request.URL
		}
		playlist, err := h.rewritePlaylist(string(data), base)
		if err != nil {
			h.fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, playlist)
		return
	}
	copyHLSHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 128*1024)
	if _, err := io.CopyBuffer(w, body, buf); err != nil {
		h.recordError(err)
	}
}

func (h *hlsRelay) doUpstreamWithRetry(ctx context.Context, method, rawURL string, clientHeaders http.Header) (*http.Response, *bufio.Reader, error) {
	var lastErr error
	for attempt := 0; attempt < defaultHLSSegmentMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(attempt) * 200 * time.Millisecond
			if err := readretry.Wait(ctx, delay); err != nil {
				return nil, nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header = h.headers.Clone()
		// HLS byte ranges refer to the uncompressed representation, and playlists
		// must remain readable here before their resource URLs are rewritten.
		req.Header.Set("Accept-Encoding", "identity")
		for _, name := range []string{"Range", "If-Range"} {
			if value := clientHeaders.Get(name); value != "" {
				req.Header.Set(name, value)
			}
		}
		resp, err := h.client.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || !isTransientHLSError(err, 0) {
				return nil, nil, err
			}
			continue
		}
		if isTransientHLSError(nil, resp.StatusCode) && attempt+1 < defaultHLSSegmentMaxAttempts {
			// Close immediately instead of draining an untrusted error body
			// before the stall watchdog is attached.
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("upstream HTTP %d", resp.StatusCode)
			continue
		}
		reader := io.Reader(resp.Body)
		if h.stallTimeout > 0 {
			reader = wrapStallReader(ctx, resp.Body, h.stallTimeout)
		}
		return resp, bufio.NewReaderSize(reader, 64*1024), nil
	}
	return nil, nil, lastErr
}

func (h *hlsRelay) schedulePrefetch(startIdx int) {
	h.mu.Lock()
	if len(h.segmentOrder) < 2 || h.cache == nil {
		h.mu.Unlock()
		return
	}
	endIdx := min(startIdx+defaultHLSPrefetchWindow, len(h.segmentOrder))
	type job struct {
		path   string
		source *url.URL
		entry  *cachedHLSSegment
	}
	var jobs []job
	for i := startIdx; i < endIdx; i++ {
		if h.cacheBytes >= defaultHLSMaxCacheBytes {
			break
		}
		segPath := h.segmentOrder[i]
		if _, exists := h.cache[segPath]; exists {
			continue
		}
		src := h.resources[segPath]
		if src == nil {
			continue
		}
		entry := &cachedHLSSegment{ready: make(chan struct{})}
		h.cache[segPath] = entry
		jobs = append(jobs, job{path: segPath, source: src, entry: entry})
	}
	h.mu.Unlock()

	for _, j := range jobs {
		h.prefetchWG.Add(1)
		go func(segPath string, src *url.URL, entry *cachedHLSSegment) {
			defer h.prefetchWG.Done()
			defer close(entry.ready)
			select {
			case h.prefetchSem <- struct{}{}:
				defer func() { <-h.prefetchSem }()
			case <-h.ctx.Done():
				entry.err = h.ctx.Err()
				return
			}
			h.fetchIntoCache(segPath, src, entry)
		}(j.path, j.source, j.entry)
	}
}

func (h *hlsRelay) fetchIntoCache(segPath string, src *url.URL, entry *cachedHLSSegment) {
	var lastErr error
	for attempt := 0; attempt < defaultHLSSegmentMaxAttempts; attempt++ {
		if attempt > 0 {
			if err := readretry.Wait(h.ctx, time.Duration(attempt)*200*time.Millisecond); err != nil {
				entry.err = err
				return
			}
		}
		resp, body, err := h.doUpstreamWithRetry(h.ctx, http.MethodGet, src.String(), nil)
		if err != nil {
			entry.err = err
			return
		}
		if resp.ContentLength > defaultHLSMaxSegmentBytes {
			_ = resp.Body.Close()
			entry.tooLarge = true
			return
		}
		data, readErr := io.ReadAll(io.LimitReader(body, defaultHLSMaxSegmentBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if h.ctx.Err() != nil || !isTransientHLSError(readErr, 0) {
				entry.err = readErr
				return
			}
			continue
		}
		if int64(len(data)) > defaultHLSMaxSegmentBytes {
			entry.tooLarge = true
			return
		}
		entry.status = resp.StatusCode
		entry.headers = resp.Header.Clone()
		entry.body = data
		h.mu.Lock()
		if h.cache != nil {
			if cur, ok := h.cache[segPath]; ok && cur == entry {
				entry.accounted = int64(len(data))
				h.cacheBytes += entry.accounted
			}
		}
		h.mu.Unlock()
		return
	}
	entry.err = lastErr
}

func (h *hlsRelay) takePrefetched(segPath string) *cachedHLSSegment {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cache == nil {
		return nil
	}
	entry, ok := h.cache[segPath]
	if !ok {
		return nil
	}
	delete(h.cache, segPath)
	if entry.accounted > 0 {
		h.cacheBytes = max(0, h.cacheBytes-entry.accounted)
		entry.accounted = 0
	}
	return entry
}

func (h *hlsRelay) rewritePlaylist(playlist string, base *url.URL) (string, error) {
	isMediaPlaylist := strings.Contains(playlist, "#EXTINF:") &&
		!strings.Contains(playlist, "#EXT-X-STREAM-INF:") &&
		!strings.Contains(playlist, "#EXT-X-BYTERANGE:")

	resolve := func(raw string) (string, error) {
		if raw == "" {
			return "", fmt.Errorf("HLS resource URI is empty")
		}
		reference, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("invalid HLS resource URI: %w", err)
		}
		return h.resourceURL(base.ResolveReference(reference))
	}
	rewritten, err := hlsplaylist.Rewrite(playlist, resolve)
	if err != nil {
		return "", err
	}
	if isMediaPlaylist {
		var segments []string
		for _, line := range strings.Split(rewritten, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
				segments = append(segments, u.Path)
			}
		}
		if len(segments) >= 2 {
			h.mu.Lock()
			h.segmentOrder = segments
			h.segmentIndex = make(map[string]int, len(segments))
			for i, segPath := range segments {
				if _, dup := h.segmentIndex[segPath]; !dup {
					h.segmentIndex[segPath] = i
				}
			}
			h.mu.Unlock()
		}
	}
	return rewritten, nil
}

func copyHLSHeaders(dst, src http.Header) {
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
}

func isTransientHLSError(err error, status int) bool {
	if status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout || status == http.StatusTooManyRequests {
		return true
	}
	if err == nil {
		return false
	}
	// Do not retry explicit local proxy connection refusal or invalid proxy config.
	if errors.Is(err, context.Canceled) {
		return false
	}
	return readretry.Transient(err) || errors.Is(err, errDownloadStalled)
}

func (h *hlsRelay) recordError(err error) {
	// net/http errors include the signed source URL in their message. Keep
	// the underlying failure without exposing that URL in task results.
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		err = requestErr.Err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.firstErr == nil {
		h.firstErr = err
	}
}

func (h *hlsRelay) error() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.firstErr
}

func (h *hlsRelay) fail(w http.ResponseWriter, err error) {
	h.recordError(err)
	http.Error(w, "HLS source request failed", http.StatusBadGateway)
}
