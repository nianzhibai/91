package scriptcrawler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/readretry"
	"golang.org/x/net/proxy"
)

const (
	defaultDownloadStallTimeout = 120 * time.Second
	downloadCopyBufferSize      = 256 * 1024
	maxMediaCmdOutputBytes      = 64 * 1024
	maxDownloadResumeAttempts   = 2
	maxDownloadRangeChunks      = 64
)

var errDownloadStalled = errors.New("download stalled without receiving data")

type cappedOutputBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *cappedOutputBuffer) Write(p []byte) (int, error) {
	remaining := b.max - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func runCommandCapped(cmd *exec.Cmd, maxBytes int) ([]byte, error) {
	out := &cappedOutputBuffer{max: maxBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	return out.buf.Bytes(), err
}

// wrapStallReader aborts a body read if no bytes arrive within timeout.
func wrapStallReader(ctx context.Context, body io.ReadCloser, timeout time.Duration) io.Reader {
	if timeout <= 0 {
		return body
	}
	return &stallReader{ctx: ctx, body: body, timeout: timeout}
}

type stallReader struct {
	ctx     context.Context
	body    io.ReadCloser
	timeout time.Duration
}

func (s *stallReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(s.timeout, func() {
		_ = s.body.Close()
	})
	n, err := s.body.Read(p)
	stopped := timer.Stop()
	if err != nil && !stopped && s.ctx.Err() == nil {
		return n, fmt.Errorf("%w (%s)", errDownloadStalled, s.timeout)
	}
	return n, err
}

func (c *Importer) stallTimeout() time.Duration {
	if c.cfg.DownloadStallTimeout < 0 {
		return 0
	}
	if c.cfg.DownloadStallTimeout == 0 {
		return defaultDownloadStallTimeout
	}
	return c.cfg.DownloadStallTimeout
}

func (c *Importer) materializeMedia(ctx context.Context, ref MediaRef, dst string) (int64, error) {
	attemptCtx, cancel := c.downloadAttemptContext(ctx)
	defer cancel()
	size, err := c.downloadAtomic(attemptCtx, ref, dst)
	if err != nil && errors.Is(context.Cause(attemptCtx), errOperationTimeout) {
		err = fmt.Errorf("download: %w: %w", errOperationTimeout, err)
	}
	return size, err
}

// materializeMediaPart downloads ref directly into partPath without renaming
// to a final published path yet. Callers validate, deduplicate, and commit
// catalog state before publishing partPath to its final location.
func (c *Importer) materializeMediaPart(ctx context.Context, ref MediaRef, partPath string) (int64, error) {
	attemptCtx, cancel := c.downloadAttemptContext(ctx)
	defer cancel()
	size, err := c.downloadToPart(attemptCtx, ref, partPath)
	if err != nil && errors.Is(context.Cause(attemptCtx), errOperationTimeout) {
		err = fmt.Errorf("download: %w: %w", errOperationTimeout, err)
	}
	return size, err
}

func (c *Importer) validateDownloadedVideo(ctx context.Context, path string) error {
	_, err := c.probeDownloadedVideo(ctx, path)
	return err
}

// probeDownloadedVideo verifies that path contains at least one video stream
// and extracts its preferred duration (longest video stream first, then format
// fallback) using the same rules as preview probing.
func (c *Importer) probeDownloadedVideo(ctx context.Context, mediaPath string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{
		"-v", "error",
		"-show_entries", "stream=codec_type,duration:format=duration",
		"-of", "default=noprint_wrappers=0",
		mediaPath,
	}
	out, err := runCommandCapped(exec.CommandContext(ctx, c.cfg.FFprobePath, args...), maxMediaCmdOutputBytes)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return 0, fmt.Errorf("ffprobe: %s", msg)
	}
	probe, hasVideo := parseFFprobeDefaultOutput(string(out))
	if !hasVideo {
		return 0, errors.New("ffprobe: no video stream")
	}
	return mediaasset.PreferredSourceDuration(probe), nil
}

func parseFFprobeDefaultOutput(text string) (mediaasset.MediaProbe, bool) {
	var probe mediaasset.MediaProbe
	hasVideo := false
	section := ""
	var curStream mediaasset.ProbeStream
	inStream := false

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch line {
		case "[STREAM]":
			section = "stream"
			curStream = mediaasset.ProbeStream{}
			inStream = true
			continue
		case "[/STREAM]":
			if inStream {
				if strings.EqualFold(curStream.CodecType, "video") {
					hasVideo = true
				}
				probe.Streams = append(probe.Streams, curStream)
				inStream = false
			}
			section = ""
			continue
		case "[FORMAT]":
			section = "format"
			continue
		case "[/FORMAT]":
			section = ""
			continue
		}

		key, val, ok := strings.Cut(line, "=")
		if !ok {
			if strings.EqualFold(line, "video") {
				hasVideo = true
			}
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch section {
		case "stream":
			switch key {
			case "codec_type":
				curStream.CodecType = val
				if strings.EqualFold(val, "video") {
					hasVideo = true
				}
			case "duration":
				curStream.Duration = val
			}
		case "format":
			if key == "duration" {
				probe.Format.Duration = val
			}
		default:
			if key == "codec_type" && strings.EqualFold(val, "video") {
				hasVideo = true
			} else if key == "duration" && probe.Format.Duration == "" {
				probe.Format.Duration = val
			}
		}
	}
	if inStream {
		if strings.EqualFold(curStream.CodecType, "video") {
			hasVideo = true
		}
		probe.Streams = append(probe.Streams, curStream)
	}
	return probe, hasVideo
}

func strongETag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		return ""
	}
	return raw
}

func parseContentRange(raw string) (start, end, total int64, ok bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 6 || !strings.EqualFold(raw[:6], "bytes ") {
		return 0, 0, 0, false
	}
	rangeSpec, totalStr, hasSlash := strings.Cut(strings.TrimSpace(raw[6:]), "/")
	if !hasSlash {
		return 0, 0, 0, false
	}
	startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(rangeSpec), "-")
	if !hasDash {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	t, err3 := strconv.ParseInt(strings.TrimSpace(totalStr), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || s < 0 || e < s || t <= e {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

func (c *Importer) downloadAttemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.cfg.DownloadTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, c.cfg.DownloadTimeout, errOperationTimeout)
}

func (c *Importer) downloadAtomic(ctx context.Context, ref MediaRef, dst string) (int64, error) {
	tmp := dst + ".part"
	size, err := c.downloadToPart(ctx, ref, tmp)
	if err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return size, nil
}

func (c *Importer) downloadToPart(ctx context.Context, ref MediaRef, partPath string) (int64, error) {
	src := strings.TrimSpace(ref.URL)
	if src == "" {
		return 0, errors.New("empty url")
	}
	if _, err := url.Parse(src); err != nil {
		return 0, fmt.Errorf("parse url: %w", err)
	}
	if looksLikeHLSURL(src) {
		return c.downloadHLSToPart(ctx, ref, partPath)
	}
	if err := os.MkdirAll(filepath.Dir(partPath), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	cleanup := true
	defer func() {
		if out != nil {
			_ = out.Close()
		}
		if cleanup {
			_ = os.Remove(partPath)
		}
	}()

	buf := make([]byte, downloadCopyBufferSize)
	var written int64
	var expectedTotal int64 = -1
	acceptsRange := false
	etag := ""
	lastModified := ""
	stall := c.stallTimeout()
	retries := 0
	chunks := 0
	backoffNext := false

	for {
		if backoffNext {
			if err := readretry.Wait(ctx, time.Duration(retries)*300*time.Millisecond); err != nil {
				return 0, err
			}
			backoffNext = false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return 0, err
		}
		req.Header = mediaRequestHeaders(ref)
		resuming := written > 0 && acceptsRange
		if resuming {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", written))
			if etag != "" {
				req.Header.Set("If-Range", etag)
			} else if lastModified != "" {
				req.Header.Set("If-Range", lastModified)
			}
		}
		resp, err := c.cfg.HTTPClient.Do(req)
		if err != nil {
			if retries < maxDownloadResumeAttempts && ctx.Err() == nil && readretry.Transient(err) && (written == 0 || acceptsRange) {
				retries++
				backoffNext = true
				continue
			}
			return 0, err
		}

		var chunkExpected int64 = -1
		if resuming {
			switch resp.StatusCode {
			case http.StatusPartialContent:
				start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
				if !ok || start != written {
					_ = resp.Body.Close()
					return 0, fmt.Errorf("invalid content-range %q at offset %d", resp.Header.Get("Content-Range"), written)
				}
				if expectedTotal > 0 && total != expectedTotal {
					_ = resp.Body.Close()
					return 0, fmt.Errorf("content-range total %d does not match expected %d", total, expectedTotal)
				}
				if etag != "" {
					if respETag := strings.TrimSpace(resp.Header.Get("ETag")); respETag != "" && respETag != etag {
						_ = resp.Body.Close()
						return 0, fmt.Errorf("resource ETag changed during resume (%q -> %q)", etag, respETag)
					}
				} else if lastModified != "" {
					if respLM := strings.TrimSpace(resp.Header.Get("Last-Modified")); respLM != "" && respLM != lastModified {
						_ = resp.Body.Close()
						return 0, fmt.Errorf("resource Last-Modified changed during resume (%q -> %q)", lastModified, respLM)
					}
				}
				expectedTotal = total
				chunkExpected = end - start + 1
				if resp.ContentLength > 0 && resp.ContentLength != chunkExpected {
					_ = resp.Body.Close()
					return 0, fmt.Errorf("partial content-length %d does not match content-range length %d", resp.ContentLength, chunkExpected)
				}
			case http.StatusOK:
				// Server ignored Range or validator changed; restart cleanly from byte 0.
				if _, seekErr := out.Seek(0, io.SeekStart); seekErr != nil {
					_ = resp.Body.Close()
					return 0, seekErr
				}
				if truncErr := out.Truncate(0); truncErr != nil {
					_ = resp.Body.Close()
					return 0, truncErr
				}
				written = 0
				chunks = 0
				expectedTotal = resp.ContentLength
				chunkExpected = resp.ContentLength
				etag = strongETag(resp.Header.Get("ETag"))
				lastModified = strings.TrimSpace(resp.Header.Get("Last-Modified"))
				acceptsRange = strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
			default:
				_ = resp.Body.Close()
				if retries < maxDownloadResumeAttempts && ctx.Err() == nil && isTransientHLSError(nil, resp.StatusCode) {
					retries++
					backoffNext = true
					continue
				}
				return 0, fmt.Errorf("http %d", resp.StatusCode)
			}
		} else {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				_ = resp.Body.Close()
				if retries < maxDownloadResumeAttempts && ctx.Err() == nil && isTransientHLSError(nil, resp.StatusCode) {
					retries++
					backoffNext = true
					continue
				}
				return 0, fmt.Errorf("http %d", resp.StatusCode)
			}
			expectedTotal = resp.ContentLength
			chunkExpected = resp.ContentLength
			etag = strongETag(resp.Header.Get("ETag"))
			lastModified = strings.TrimSpace(resp.Header.Get("Last-Modified"))
			if strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes") {
				acceptsRange = true
			}
		}

		bodyReader := io.Reader(resp.Body)
		if stall > 0 {
			bodyReader = wrapStallReader(ctx, resp.Body, stall)
		}
		n, copyErr := io.CopyBuffer(out, bodyReader, buf)
		written += n
		if copyErr == nil && chunkExpected > 0 && n != chunkExpected {
			copyErr = io.ErrUnexpectedEOF
		}

		if copyErr == nil {
			if expectedTotal > 0 && written > expectedTotal {
				_ = resp.Body.Close()
				return 0, fmt.Errorf("downloaded %d bytes exceeds expected %d", written, expectedTotal)
			}
			if expectedTotal > 0 && written < expectedTotal {
				_ = resp.Body.Close()
				if acceptsRange && n > 0 && chunks < maxDownloadRangeChunks && ctx.Err() == nil {
					chunks++
					continue
				}
				return 0, fmt.Errorf("incomplete download: got %d of %d bytes: %w", written, expectedTotal, io.ErrUnexpectedEOF)
			}
			closeErr := out.Close()
			out = nil
			if closeErr != nil {
				_ = resp.Body.Close()
				return 0, closeErr
			}
			if written <= 0 {
				_ = resp.Body.Close()
				return 0, errors.New("empty body")
			}
			// Keep the downloaded file intact before closing resp.Body so
			// cancellation hooks triggered by Body.Close cannot lose finished bytes.
			cleanup = false
			_ = resp.Body.Close()
			return written, nil
		}

		_ = resp.Body.Close()
		canRetry := retries < maxDownloadResumeAttempts &&
			ctx.Err() == nil &&
			(readretry.Transient(copyErr) || errors.Is(copyErr, errDownloadStalled) || errors.Is(copyErr, io.ErrUnexpectedEOF)) &&
			(written == 0 || acceptsRange || (expectedTotal > 0 && written < expectedTotal))
		if !canRetry {
			return 0, copyErr
		}
		retries++
		backoffNext = true
		if written > 0 && !acceptsRange {
			// Restart from byte 0 on servers that did not advertise Range support.
			if _, seekErr := out.Seek(0, io.SeekStart); seekErr != nil {
				return 0, seekErr
			}
			if truncErr := out.Truncate(0); truncErr != nil {
				return 0, truncErr
			}
			written = 0
		}
	}
}

func (c *Importer) downloadHLSAtomic(ctx context.Context, ref MediaRef, dst string) (int64, error) {
	tmp := dst + ".part"
	size, err := c.downloadHLSToPart(ctx, ref, tmp)
	if err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return size, nil
}

func (c *Importer) downloadHLSToPart(ctx context.Context, ref MediaRef, partPath string) (int64, error) {
	ref.URL = strings.TrimSpace(ref.URL)
	input, closeRelay, relay, err := startHLSRelayWithOptions(ctx, c.cfg.HTTPClient, ref, c.stallTimeout())
	if err != nil {
		return 0, err
	}
	defer closeRelay()
	if err := os.MkdirAll(filepath.Dir(partPath), 0o755); err != nil {
		return 0, err
	}
	_ = os.Remove(partPath)
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-y",
	}
	args = append(args, c.ffmpegHLSInputOptions(ctx)...)
	args = append(args,
		"-i", input,
		"-c", "copy",
		"-bsf:a", "aac_adtstoasc",
		"-movflags", "+faststart",
		"-f", "mp4",
		partPath,
	)
	cmd := exec.CommandContext(ctx, c.cfg.FFmpegPath, args...)
	// Source requests already use the Go client; ambient proxies must not
	// divert FFmpeg's loopback requests to another server.
	cmd.Env = append(os.Environ(), "http_proxy=", "https_proxy=", "HTTP_PROXY=", "HTTPS_PROXY=", "all_proxy=", "ALL_PROXY=")
	out, err := runCommandCapped(cmd, maxMediaCmdOutputBytes)
	if err != nil {
		_ = os.Remove(partPath)
		if requestErr := relay.error(); requestErr != nil && ctx.Err() == nil {
			return 0, fmt.Errorf("HLS download: %s", redactMediaURLs(requestErr.Error()))
		}
		return 0, mediaCommandError("ffmpeg hls", err, out)
	}
	info, err := os.Stat(partPath)
	if err != nil {
		_ = os.Remove(partPath)
		return 0, err
	}
	if info.IsDir() || info.Size() <= 0 {
		_ = os.Remove(partPath)
		return 0, errors.New("empty hls output")
	}
	return info.Size(), nil
}

func looksLikeHLSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err == nil && u != nil && strings.EqualFold(path.Ext(u.Path), ".m3u8") {
		return true
	}
	return strings.Contains(strings.ToLower(raw), ".m3u8")
}

func mediaRequestHeaders(ref MediaRef) http.Header {
	headers := make(http.Header)
	headers.Set("User-Agent", defaultUserAgent)
	for k, v := range ref.Headers {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		headers.Set(k, v)
	}
	return headers
}

func mediaCommandError(tool string, err error, output []byte) error {
	msg := strings.TrimSpace(redactMediaURLs(string(output)))
	if msg == "" {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return fmt.Errorf("%s: %w: %s", tool, err, msg)
}

func redactMediaURLs(text string) string {
	fields := strings.Fields(text)
	for i, field := range fields {
		if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
			suffix := ""
			for len(field) > 0 {
				last := field[len(field)-1]
				if last != '.' && last != ',' && last != ';' && last != ')' {
					break
				}
				suffix = string(last) + suffix
				field = field[:len(field)-1]
			}
			fields[i] = "https://<redacted>" + suffix
		}
	}
	return strings.Join(fields, " ")
}

func configureExplicitProxy(transport *http.Transport, raw string) error {
	proxyURL := strings.TrimSpace(raw)
	if proxyURL == "" {
		return nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid proxy URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		transport.Proxy = http.ProxyURL(u)
		transport.DialContext = nil
		return nil
	case "socks5", "socks5h":
		dialContext, err := socksProxyDialContext(u)
		if err != nil {
			return err
		}
		transport.Proxy = nil
		transport.DialContext = dialContext
		return nil
	default:
		return fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
}

func socksProxyDialContext(proxyURL *url.URL) (func(context.Context, string, string) (net.Conn, error), error) {
	var auth *proxy.Auth
	if proxyURL.User != nil {
		username := proxyURL.User.Username()
		password, _ := proxyURL.User.Password()
		auth = &proxy.Auth{User: username, Password: password}
	}
	dialer, err := proxy.SOCKS5("tcp", proxyURL.Host, auth, &net.Dialer{Timeout: 60 * time.Second})
	if err != nil {
		return nil, err
	}
	remoteDNS := strings.EqualFold(proxyURL.Scheme, "socks5h")
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		target := addr
		if !remoteDNS {
			resolved, err := resolveSocksTarget(ctx, addr)
			if err != nil {
				return nil, err
			}
			target = resolved
		}
		if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
			return ctxDialer.DialContext(ctx, network, target)
		}
		type result struct {
			conn net.Conn
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			conn, err := dialer.Dial(network, target)
			ch <- result{conn: conn, err: err}
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			return res.conn, res.err
		}
	}, nil
}

func resolveSocksTarget(ctx context.Context, addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil {
		return addr, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return "", err
	}
	for _, addr := range ips {
		if ip4 := addr.IP.To4(); ip4 != nil {
			return net.JoinHostPort(ip4.String(), port), nil
		}
	}
	if len(ips) > 0 && ips[0].IP != nil {
		return net.JoinHostPort(ips[0].IP.String(), port), nil
	}
	return "", fmt.Errorf("resolve %s: no address", host)
}
