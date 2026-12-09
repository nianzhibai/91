package ytdlp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

const (
	probeTimeout      = 90 * time.Second
	idleWatchdogDelay = 180 * time.Second
	maxStderrCapture  = 16 << 10
	maxScannerToken   = 2 << 20
)

// Status describes runtime readiness of yt-dlp, its JS runtime, and configured cookies.
type Status struct {
	Enabled          bool          `json:"enabled"`
	Available        bool          `json:"available"`
	BinaryPath       string        `json:"binaryPath"`
	Version          string        `json:"version"`
	JSRuntime        string        `json:"jsRuntime"`
	JSRuntimePath    string        `json:"jsRuntimePath"`
	JSRuntimeVersion string        `json:"jsRuntimeVersion"`
	CookiesDir       string        `json:"cookiesDir"`
	Cookies          []CookieEntry `json:"cookies"`
	Error            string        `json:"error,omitempty"`
	Config           config.YTDLP  `json:"config"`
}

// ProbeEntry describes one resolved external video item.
type ProbeEntry struct {
	URL            string
	Extractor      string
	ID             string
	Title          string
	Author         string
	Duration       int
	Filesize       int64
	FilesizeApprox int64
	IsLive         bool
	LiveStatus     string
	Tags           []string
	SourceLabel    string
}

// ProbeResult is returned by metadata probing before any media bytes are downloaded.
type ProbeResult struct {
	IsPlaylist bool
	GroupTitle string
	Entries    []ProbeEntry
}

type DownloadRequest struct {
	JobID        string
	URL          string
	PlaylistItem int
	// CheckDisk is called during the download with the bytes currently on disk in
	// the run directory to sync disk claims; returning true stops as out of space.
	CheckDisk func(onDiskBytes int64) (low bool)
}

type DownloadResult struct {
	FilePath      string
	ThumbnailPath string
	Size          int64
	TempDir       string
}

type Runner interface {
	Probe(ctx context.Context, cfg config.YTDLP, ffmpegPath, targetURL string) (*ProbeResult, error)
	Download(ctx context.Context, cfg config.YTDLP, ffmpegPath string, req DownloadRequest, onProgress func(Progress)) (*DownloadResult, error)
}

type ExecRunner struct{}

// ResolveBinary resolves the yt-dlp executable path. When binary_path is a bare
// command name, it checks both storage.data_dir/tools/ and PATH, preferring the
// newer version so container upgrades never get shadowed by an older managed copy.
func ResolveBinary(cfg config.YTDLP) string {
	bin := strings.TrimSpace(cfg.BinaryPath)
	if bin == "" {
		bin = config.DefaultYTDLPBinaryPath
	}
	if strings.ContainsAny(bin, `/\`) {
		if resolved, err := exec.LookPath(bin); err == nil {
			return resolved
		}
		return ""
	}
	var managed, system string
	if strings.TrimSpace(cfg.ToolsRoot) != "" {
		candidate := filepath.Join(cfg.ToolsRoot, bin)
		if isExecutableFile(candidate) {
			managed = candidate
		}
	}
	if resolved, err := exec.LookPath(bin); err == nil {
		system = resolved
	}
	switch {
	case managed == "":
		return system
	case system == "" || managed == system:
		return managed
	default:
		managedVer := probeBinaryVersion(managed)
		systemVer := probeBinaryVersion(system)
		if managedVer == "" && systemVer != "" {
			return system
		}
		if systemVer != "" && CompareVersions(systemVer, managedVer) > 0 {
			return system
		}
		return managed
	}
}

// ResolveJSRuntime resolves a JS runtime supported by yt-dlp EJS (preferring Deno).
func ResolveJSRuntime(cfg config.YTDLP) (runtimeName, binaryPath string) {
	if explicit := strings.TrimSpace(cfg.JSRuntimePath); explicit != "" {
		resolved := explicit
		if !strings.ContainsAny(explicit, `/\`) {
			if strings.TrimSpace(cfg.ToolsRoot) != "" {
				candidate := filepath.Join(cfg.ToolsRoot, explicit)
				if isExecutableFile(candidate) {
					resolved = candidate
				}
			}
			if resolved == explicit {
				if p, err := exec.LookPath(explicit); err == nil {
					resolved = p
				} else {
					return "", ""
				}
			}
		} else if !isExecutableFile(resolved) {
			return "", ""
		}
		return inferJSRuntimeName(resolved), resolved
	}

	candidates := []struct {
		runtime string
		command string
	}{
		{"deno", "deno"},
		{"node", "node"},
		{"quickjs", "qjs"},
	}
	for _, c := range candidates {
		if strings.TrimSpace(cfg.ToolsRoot) != "" {
			managed := filepath.Join(cfg.ToolsRoot, c.command)
			if isExecutableFile(managed) {
				return c.runtime, managed
			}
		}
		if resolved, err := exec.LookPath(c.command); err == nil {
			return c.runtime, resolved
		}
	}
	return "", ""
}

func inferJSRuntimeName(binaryPath string) string {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(binaryPath), filepath.Ext(binaryPath)))
	switch {
	case strings.Contains(base, "deno"):
		return "deno"
	case strings.Contains(base, "node"):
		return "node"
	case strings.Contains(base, "qjs") || strings.Contains(base, "quickjs"):
		return "quickjs"
	default:
		return "deno"
	}
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

// InspectStatus probes yt-dlp, JS runtime availability, and configured cookies.
func InspectStatus(ctx context.Context, cfg config.YTDLP) Status {
	out := Status{
		Enabled:    cfg.Enabled,
		CookiesDir: cfg.CookiesRoot,
		Cookies:    []CookieEntry{},
		Config:     cfg,
	}
	if cookies, err := ListCookies(cfg.CookiesRoot); err == nil {
		out.Cookies = cookies
	}
	bin := ResolveBinary(cfg)
	out.BinaryPath = bin
	if bin == "" {
		if cfg.Enabled {
			out.Error = "未找到 yt-dlp 可执行文件，请检查 ytdlp.binary_path 或安装 yt-dlp"
		}
		return out
	}
	verCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if raw, err := exec.CommandContext(verCtx, bin, "--version").Output(); err == nil {
		out.Version = strings.TrimSpace(string(raw))
		out.Available = true
	} else {
		out.Error = "无法执行 yt-dlp --version"
		return out
	}

	rtName, rtPath := ResolveJSRuntime(cfg)
	out.JSRuntime = rtName
	out.JSRuntimePath = rtPath
	if rtPath != "" {
		rtCtx, rtCancel := context.WithTimeout(ctx, 3*time.Second)
		defer rtCancel()
		if raw, err := exec.CommandContext(rtCtx, rtPath, "--version").Output(); err == nil {
			firstLine := strings.SplitN(strings.TrimSpace(string(raw)), "\n", 2)[0]
			out.JSRuntimeVersion = strings.TrimSpace(firstLine)
		}
	}
	return out
}

// FormatSelector builds the -f expression prioritizing browser-compatible H.264/AAC MP4.
func FormatSelector(cfg config.YTDLP) string {
	if strings.TrimSpace(cfg.Format) != "" {
		return strings.TrimSpace(cfg.Format)
	}
	if h := cfg.EffectiveMaxHeight(); h > 0 {
		return fmt.Sprintf(
			"bestvideo[vcodec^=avc1][height<=%d]+bestaudio[acodec^=mp4a]/bestvideo[vcodec^=avc1][height<=%d]+bestaudio/bestvideo[height<=%d]+bestaudio/best[height<=%d]/best",
			h, h, h, h,
		)
	}
	return "bestvideo[vcodec^=avc1]+bestaudio[acodec^=mp4a]/bestvideo[vcodec^=avc1]+bestaudio/bestvideo+bestaudio/best"
}

// workRoot is the directory under which each yt-dlp run gets its own
// temporary directory.
func workRoot(cfg config.YTDLP) string {
	if root := strings.TrimSpace(cfg.WorkRoot); root != "" {
		return root
	}
	return filepath.Join(os.TempDir(), "91-ytdlp")
}

// resolveFFmpegLocation turns a configured ffmpeg binary name or path into an
// absolute filesystem path accepted by yt-dlp's --ffmpeg-location flag. yt-dlp
// checks os.path.exists on --ffmpeg-location and skips merging when given a
// bare command name like "ffmpeg", so bare names must be resolved via PATH (or
// omitted when absent so yt-dlp can still fall back to its own PATH lookup).
func resolveFFmpegLocation(ffmpegPath string) string {
	raw := strings.TrimSpace(ffmpegPath)
	if raw == "" {
		return ""
	}
	if strings.ContainsAny(raw, `/\`) || filepath.Base(raw) != raw {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return ""
		}
		if _, err := os.Stat(abs); err != nil {
			return ""
		}
		return abs
	}
	resolved, err := exec.LookPath(raw)
	if err != nil {
		return ""
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		return abs
	}
	return resolved
}

// cookieFile is the run's private copy from copyCookieFile, or "".
func commonYTDLPArgs(cfg config.YTDLP, ffmpegPath, cookieFile string) []string {
	args := []string{
		"--no-config",
		"--no-exec",
		"--no-batch-file",
		"--no-colors",
		"--no-warnings",
	}
	if ffLoc := resolveFFmpegLocation(ffmpegPath); ffLoc != "" {
		args = append(args, "--ffmpeg-location", ffLoc)
	}
	if strings.TrimSpace(cfg.Proxy) != "" {
		args = append(args, "--proxy", strings.TrimSpace(cfg.Proxy))
	}
	if cookieFile != "" {
		args = append(args, "--cookies", cookieFile)
	}
	if rtName, rtPath := ResolveJSRuntime(cfg); rtName != "" && rtPath != "" {
		args = append(args, "--js-runtimes", rtName+":"+rtPath)
	}
	if strings.TrimSpace(cfg.Impersonate) != "" {
		args = append(args, "--impersonate", strings.TrimSpace(cfg.Impersonate))
	}
	return args
}

func cleanCommandEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		env = append(env, kv)
	}
	return env
}

type rawProbeJSON struct {
	Type           string         `json:"_type"`
	ID             string         `json:"id"`
	Title          string         `json:"title"`
	Uploader       string         `json:"uploader"`
	Channel        string         `json:"channel"`
	ExtractorKey   string         `json:"extractor_key"`
	Extractor      string         `json:"extractor"`
	WebpageURL     string         `json:"webpage_url"`
	OriginalURL    string         `json:"original_url"`
	URL            string         `json:"url"`
	Duration       any            `json:"duration"`
	Filesize       any            `json:"filesize"`
	FilesizeApprox any            `json:"filesize_approx"`
	IsLive         bool           `json:"is_live"`
	LiveStatus     string         `json:"live_status"`
	Tags           []string       `json:"tags"`
	Categories     []string       `json:"categories"`
	Entries        []rawProbeJSON `json:"entries"`
}

func (r *ExecRunner) Probe(ctx context.Context, cfg config.YTDLP, ffmpegPath, targetURL string) (*ProbeResult, error) {
	bin := ResolveBinary(cfg)
	if bin == "" {
		return nil, &mediaimport.SourceError{
			Message:             "yt-dlp 未安装或不可用，请检查配置",
			WaitForAvailability: true,
		}
	}
	runDir, err := newRunDir(cfg, ".ytdlp-probe-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(runDir)
	cookieFile, err := copyCookieFile(cfg.CookiesRoot, targetURL, runDir)
	if err != nil {
		return nil, &mediaimport.SourceError{Message: "无法读取站点 Cookie 文件"}
	}
	args := probeArgs(cfg, ffmpegPath, targetURL, cookieFile)

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	stdout, stderr, err := runCommandOutput(probeCtx, bin, args)
	if err != nil {
		return nil, classifyCommandError(err, stderr, errors.Is(probeCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil, false, false)
	}
	return parseProbeJSON(stdout, targetURL, cfg.MaxPlaylistItems)
}

// newRunDir creates a private directory under workRoot for one yt-dlp run.
func newRunDir(cfg config.YTDLP, pattern string) (string, error) {
	root := workRoot(cfg)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return "", &mediaimport.SourceError{
			Message:             "无法创建 yt-dlp 临时下载目录",
			WaitForAvailability: true,
		}
	}
	dir, err := os.MkdirTemp(root, pattern)
	if err != nil {
		return "", &mediaimport.SourceError{
			Message:             "无法创建 yt-dlp 任务目录",
			WaitForAvailability: true,
		}
	}
	return dir, nil
}

func probeArgs(cfg config.YTDLP, ffmpegPath, targetURL, cookieFile string) []string {
	parsedURL, _ := url.Parse(targetURL)
	args := commonYTDLPArgs(cfg, ffmpegPath, cookieFile)
	args = append(args,
		"--dump-single-json",
		"--flat-playlist",
		"--skip-download",
		"--playlist-end", strconv.Itoa(cfg.MaxPlaylistItems+1),
	)
	if ShouldUseNoPlaylist(parsedURL) {
		args = append(args, "--no-playlist")
	}
	return append(args, "--", targetURL)
}

func downloadArgs(cfg config.YTDLP, ffmpegPath string, req DownloadRequest, runDir, cookieFile string) []string {
	args := commonYTDLPArgs(cfg, ffmpegPath, cookieFile)
	// --print implies --quiet in yt-dlp, which silences --progress-template unless
	// --progress is passed explicitly.
	args = append(args, "--newline", "--progress")
	if req.PlaylistItem > 0 {
		args = append(args, "--playlist-items", strconv.Itoa(req.PlaylistItem))
	} else {
		args = append(args, "--no-playlist")
	}
	args = append(args,
		"--paths", "home:"+runDir,
		"--paths", "temp:"+runDir,
		"-o", "media.%(ext)s",
		"-f", FormatSelector(cfg),
		"--merge-output-format", "mp4",
		"--postprocessor-args", "Merger+ffmpeg:-movflags +faststart",
		"--max-filesize", strconv.FormatInt(cfg.MaxFileSizeBytes, 10),
		"--match-filter", "!is_live & !is_upcoming",
		"--print", "after_move:"+fileLinePrefix+"%(filepath)s",
		"--progress-template", "download:"+progressLinePrefix+"%(progress.status)s\t%(progress.downloaded_bytes)s\t%(progress.total_bytes)s\t%(progress.total_bytes_estimate)s\t%(progress.speed)s\t%(progress.fragment_index)s\t%(progress.fragment_count)s",
	)
	if cfg.UsesSourceThumbnail() {
		args = append(args, "--write-thumbnail")
	}
	return append(args, "--", req.URL)
}

func parseProbeJSON(data []byte, fallbackURL string, maxItems int) (*ProbeResult, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, &mediaimport.SourceError{Message: "无法解析该链接的视频信息"}
	}
	var raw rawProbeJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &mediaimport.SourceError{Message: "无法解析 yt-dlp 返回的视频元数据"}
	}
	fallbackHost := ""
	if u, err := url.Parse(fallbackURL); err == nil {
		fallbackHost = u.Hostname()
	}

	if strings.EqualFold(raw.Type, "playlist") || len(raw.Entries) > 0 {
		if len(raw.Entries) == 0 {
			return nil, &mediaimport.SourceError{Message: "该链接中未找到可下载的视频"}
		}
		if maxItems > 0 && len(raw.Entries) > maxItems {
			return nil, &mediaimport.SourceError{
				Message: fmt.Sprintf("该链接包含超过 %d 个视频，暂不支持自动展开整个列表，请发送单个视频链接", maxItems),
			}
		}
		entries := make([]ProbeEntry, 0, len(raw.Entries))
		for _, item := range raw.Entries {
			entry := rawToProbeEntry(item, fallbackURL, fallbackHost)
			if entry.Extractor == "" {
				entry.Extractor = firstNonEmpty(raw.ExtractorKey, raw.Extractor)
			}
			if entry.Author == "" {
				entry.Author = firstNonEmpty(raw.Uploader, raw.Channel)
			}
			if entry.SourceLabel == "" {
				entry.SourceLabel = SourceLabelForExtractor(entry.Extractor, fallbackHost)
			}
			entries = append(entries, entry)
		}
		if len(entries) == 1 {
			if entries[0].Title == "" {
				entries[0].Title = strings.TrimSpace(raw.Title)
			}
			return &ProbeResult{IsPlaylist: false, GroupTitle: strings.TrimSpace(raw.Title), Entries: entries}, nil
		}
		return &ProbeResult{
			IsPlaylist: true,
			GroupTitle: strings.TrimSpace(raw.Title),
			Entries:    entries,
		}, nil
	}

	entry := rawToProbeEntry(raw, fallbackURL, fallbackHost)
	return &ProbeResult{
		IsPlaylist: false,
		GroupTitle: entry.Title,
		Entries:    []ProbeEntry{entry},
	}, nil
}

func rawToProbeEntry(raw rawProbeJSON, fallbackURL, fallbackHost string) ProbeEntry {
	entryURL := firstNonEmpty(raw.WebpageURL, raw.URL, raw.OriginalURL, fallbackURL)
	if !strings.HasPrefix(strings.ToLower(entryURL), "http://") && !strings.HasPrefix(strings.ToLower(entryURL), "https://") {
		entryURL = fallbackURL
	}
	extractor := firstNonEmpty(raw.ExtractorKey, raw.Extractor)
	tags := make([]string, 0, len(raw.Tags)+len(raw.Categories))
	tags = append(tags, raw.Tags...)
	tags = append(tags, raw.Categories...)
	return ProbeEntry{
		URL:            entryURL,
		Extractor:      extractor,
		ID:             strings.TrimSpace(raw.ID),
		Title:          strings.TrimSpace(raw.Title),
		Author:         firstNonEmpty(raw.Uploader, raw.Channel),
		Duration:       int(parseAnyFloat(raw.Duration)),
		Filesize:       int64(parseAnyFloat(raw.Filesize)),
		FilesizeApprox: int64(parseAnyFloat(raw.FilesizeApprox)),
		IsLive:         raw.IsLive,
		LiveStatus:     strings.ToLower(strings.TrimSpace(raw.LiveStatus)),
		Tags:           tags,
		SourceLabel:    SourceLabelForExtractor(extractor, fallbackHost),
	}
}

func parseAnyFloat(v any) float64 {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return 0
		}
		return val
	case int:
		if val < 0 {
			return 0
		}
		return float64(val)
	case int64:
		if val < 0 {
			return 0
		}
		return float64(val)
	case json.Number:
		if f, err := val.Float64(); err == nil && f > 0 {
			return f
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil && f > 0 {
			return f
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (r *ExecRunner) Download(
	ctx context.Context,
	cfg config.YTDLP,
	ffmpegPath string,
	req DownloadRequest,
	onProgress func(Progress),
) (*DownloadResult, error) {
	bin := ResolveBinary(cfg)
	if bin == "" {
		return nil, &mediaimport.SourceError{
			Message:             "yt-dlp 未安装或不可用，请检查配置",
			WaitForAvailability: true,
		}
	}
	tempDir, err := newRunDir(cfg, ".ytdlp-"+sanitizeDirToken(req.JobID)+"-*")
	if err != nil {
		return nil, err
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = os.RemoveAll(tempDir)
		}
	}()

	cookieFile, err := copyCookieFile(cfg.CookiesRoot, req.URL, tempDir)
	if err != nil {
		return nil, &mediaimport.SourceError{Message: "无法读取站点 Cookie 文件"}
	}
	args := downloadArgs(cfg, ffmpegPath, req, tempDir, cookieFile)

	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultYTDLPTimeoutSeconds) * time.Second
	}
	runCtx, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()

	cmd := exec.Command(bin, args...)
	cmd.Env = cleanCommandEnv()
	setProcAttr(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, &mediaimport.SourceError{
			Message:             "无法启动 yt-dlp 进程",
			WaitForAvailability: true,
		}
	}

	var idleFired atomic.Bool
	var diskLowFired atomic.Bool
	var stopOnce sync.Once
	stopCmd := func() {
		stopOnce.Do(func() {
			terminateProcessGroup(cmd)
			time.AfterFunc(2*time.Second, func() {
				killProcessGroup(cmd)
			})
		})
	}

	idleWatchdog := time.AfterFunc(idleWatchdogDelay, func() {
		idleFired.Store(true)
		stopCmd()
	})
	defer idleWatchdog.Stop()

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			stopCmd()
		case <-doneCh:
		}
	}()

	// Monitor disk space and sync tempDir's on-disk bytes while yt-dlp runs so
	// concurrent imports do not count already-written bytes twice.
	var checkDiskCh chan struct{}
	var monitorDone chan struct{}
	if req.CheckDisk != nil {
		checkDiskCh = make(chan struct{}, 1)
		monitorDone = make(chan struct{})
		go func() {
			defer close(monitorDone)
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			check := func() bool {
				if req.CheckDisk(dirSizeBytes(tempDir)) {
					diskLowFired.Store(true)
					stopCmd()
					return true
				}
				return false
			}
			for {
				select {
				case <-doneCh:
					return
				case <-runCtx.Done():
					return
				case <-checkDiskCh:
					if check() {
						return
					}
				case <-ticker.C:
					if check() {
						return
					}
				}
			}
		}()
	}

	var stderrBuf limitedBuffer
	stderrBuf.limit = maxStderrCapture
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := stderrPipe.Read(buf)
			if n > 0 {
				idleWatchdog.Reset(idleWatchdogDelay)
				_, _ = stderrBuf.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	var outputPath string
	var lastDiskSync time.Time
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64<<10), maxScannerToken)
	for scanner.Scan() {
		idleWatchdog.Reset(idleWatchdogDelay)
		line := strings.TrimSpace(scanner.Text())
		if p, ok := parseProgressLine(line); ok {
			if checkDiskCh != nil && (p.Status == "finished" || lastDiskSync.IsZero() || time.Since(lastDiskSync) >= 250*time.Millisecond) {
				lastDiskSync = time.Now()
				select {
				case checkDiskCh <- struct{}{}:
				default:
				}
			}
			if onProgress != nil {
				onProgress(p)
			}
			continue
		}
		if path, ok := parseFileLine(line); ok {
			outputPath = path
		}
	}
	wg.Wait()
	waitErr := cmd.Wait()
	close(doneCh)
	if monitorDone != nil {
		<-monitorDone
	}

	if waitErr != nil {
		timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		return nil, classifyCommandError(waitErr, stderrBuf.String(), timedOut, idleFired.Load(), diskLowFired.Load())
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if outputPath == "" {
		outputPath = findDownloadedMedia(tempDir)
	}
	if outputPath == "" {
		return nil, &mediaimport.SourceError{Message: "yt-dlp 未输出有效的视频文件"}
	}
	resolvedOut, err := verifyInsideDir(tempDir, outputPath)
	if err != nil {
		return nil, &mediaimport.SourceError{Message: "yt-dlp 输出路径无效"}
	}
	info, err := os.Stat(resolvedOut)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, &mediaimport.SourceError{Message: "下载的视频文件为空"}
	}
	if info.Size() > cfg.MaxFileSizeBytes {
		return nil, &mediaimport.SourceError{Message: "视频超过配置的单文件大小限制"}
	}

	finalSize, err := normalizeMP4Faststart(
		ctx,
		runCtx,
		ffmpegPath,
		resolvedOut,
		tempDir,
		info.Size(),
		cfg.MaxFileSizeBytes,
		req.CheckDisk,
		func() {
			if onProgress != nil {
				onProgress(Progress{
					Status:          "finished",
					DownloadedBytes: info.Size(),
					TotalBytes:      info.Size(),
				})
			}
		},
	)
	if err != nil {
		return nil, err
	}

	thumbPath := ""
	if cfg.UsesSourceThumbnail() {
		thumbPath = findDownloadedThumbnail(tempDir)
	}

	cleanupOnErr = false
	return &DownloadResult{
		FilePath:      resolvedOut,
		ThumbnailPath: thumbPath,
		Size:          finalSize,
		TempDir:       tempDir,
	}, nil
}

func runCommandOutput(ctx context.Context, bin string, args []string) ([]byte, string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = cleanCommandEnv()
	setProcAttr(cmd)

	var stdout bytes.Buffer
	var stderr limitedBuffer
	stderr.limit = maxStderrCapture
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		select {
		case <-ctx.Done():
			stopOnce.Do(func() {
				terminateProcessGroup(cmd)
				time.AfterFunc(2*time.Second, func() {
					killProcessGroup(cmd)
				})
			})
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	return stdout.Bytes(), stderr.String(), err
}

func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func findDownloadedMedia(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var bestPath string
	var bestSize int64
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		switch ext {
		case ".mp4", ".mkv", ".webm", ".mov", ".avi":
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() && info.Size() > bestSize {
				bestSize = info.Size()
				bestPath = filepath.Join(dir, entry.Name())
			}
		}
	}
	return bestPath
}

func findDownloadedThumbnail(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp":
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				return filepath.Join(dir, entry.Name())
			}
		}
	}
	return ""
}

func verifyInsideDir(root, candidate string) (string, error) {
	rootAbs, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	candAbs, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if candAbs == rootAbs || !strings.HasPrefix(candAbs, rootAbs+string(os.PathSeparator)) {
		return "", errors.New("output path escapes work directory")
	}
	return candAbs, nil
}

func sanitizeDirToken(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "job"
	}
	return b.String()
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		// Keep the tail where yt-dlp prints its final ERROR: line.
		if len(p) >= b.limit {
			b.buf.Reset()
			_, _ = b.buf.Write(p[len(p)-b.limit:])
		} else {
			keep := b.limit - len(p)
			existing := b.buf.Bytes()
			if len(existing) > keep {
				existing = existing[len(existing)-keep:]
			}
			var next bytes.Buffer
			next.Write(existing)
			next.Write(p)
			b.buf = next
		}
		return len(p), nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ io.Writer = (*limitedBuffer)(nil)
