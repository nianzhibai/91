package ytdlp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/atomicfile"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/scopedproxy"
)

const (
	defaultYTDLPReleaseAPIURL = "https://api.github.com/repos/yt-dlp/yt-dlp/releases/latest"
	maxChecksumsBytes         = 1 << 20   // 1 MiB
	maxYTDLPBinaryBytes       = 100 << 20 // 100 MiB
)

type UpdateCheck struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	HasUpdate      bool   `json:"hasUpdate"`
	CanUpdate      bool   `json:"canUpdate"`
	AssetName      string `json:"assetName"`
	ReleaseURL     string `json:"releaseUrl"`
	CheckedAt      string `json:"checkedAt"`
}

type UpdateResult struct {
	PreviousVersion string `json:"previousVersion"`
	CurrentVersion  string `json:"currentVersion"`
	BinaryPath      string `json:"binaryPath"`
	Updated         bool   `json:"updated"`
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// AssetNameForPlatform returns the official yt-dlp standalone release asset name
// for the given GOOS/GOARCH pair.
func AssetNameForPlatform(goos, goarch string) (string, bool) {
	switch goos {
	case "linux":
		switch goarch {
		case "amd64":
			return "yt-dlp_linux", true
		case "arm64":
			return "yt-dlp_linux_aarch64", true
		}
	case "darwin":
		if goarch == "amd64" || goarch == "arm64" {
			return "yt-dlp_macos", true
		}
	case "windows":
		if goarch == "amd64" {
			return "yt-dlp.exe", true
		}
	}
	return "", false
}

// CompareVersions compares yt-dlp CalVer versions (e.g. "2026.12.06" vs "2026.12.10").
// Returns -1 if a < b, 0 if equal, 1 if a > b.
func CompareVersions(a, b string) int {
	pa := parseVersionParts(a)
	pb := parseVersionParts(b)
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func parseVersionParts(raw string) []int {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "v")
	if raw == "" {
		return nil
	}
	fields := strings.Split(raw, ".")
	parts := make([]int, 0, len(fields))
	for _, field := range fields {
		digits := leadingDigits(field)
		if digits == "" {
			parts = append(parts, 0)
			continue
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			parts = append(parts, 0)
			continue
		}
		parts = append(parts, n)
	}
	return parts
}

func leadingDigits(s string) string {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end]
}

type cachedBinaryVersion struct {
	size    int64
	modTime int64
	version string
}

var (
	binaryVersionCacheMu sync.Mutex
	binaryVersionCache   = make(map[string]cachedBinaryVersion)
)

func probeBinaryVersion(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	binaryVersionCacheMu.Lock()
	if cached, ok := binaryVersionCache[path]; ok && cached.size == info.Size() && cached.modTime == info.ModTime().UnixNano() {
		binaryVersionCacheMu.Unlock()
		return cached.version
	}
	binaryVersionCacheMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return ""
	}
	ver := strings.TrimSpace(string(out))
	binaryVersionCacheMu.Lock()
	binaryVersionCache[path] = cachedBinaryVersion{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		version: ver,
	}
	binaryVersionCacheMu.Unlock()
	return ver
}

func invalidateBinaryVersionCache(path string) {
	binaryVersionCacheMu.Lock()
	delete(binaryVersionCache, path)
	binaryVersionCacheMu.Unlock()
}

func hasExplicitBinaryPath(cfg config.YTDLP) bool {
	bin := strings.TrimSpace(cfg.BinaryPath)
	return bin != "" && strings.ContainsAny(bin, `/\`)
}

func managedBinaryPath(cfg config.YTDLP) string {
	if strings.TrimSpace(cfg.ToolsRoot) == "" {
		return ""
	}
	name := "yt-dlp"
	if runtime.GOOS == "windows" {
		name = "yt-dlp.exe"
	}
	return filepath.Join(cfg.ToolsRoot, name)
}

func (s *Service) updateHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if s.httpClient != nil {
		return s.httpClient, nil
	}
	return &http.Client{Transport: scopedproxy.NewTransport(nil), Timeout: timeout}, nil
}

func (s *Service) fetchLatestRelease(ctx context.Context, cfg config.YTDLP) (githubRelease, error) {
	client, err := s.updateHTTPClient(cfg.Proxy, 15*time.Second)
	if err != nil {
		return githubRelease{}, err
	}
	reqCtx, err := scopedproxy.WithURL(ctx, cfg.Proxy)
	if err != nil {
		return githubRelease{}, errors.New("ytdlp.proxy 配置无效")
	}
	apiURL := strings.TrimSpace(s.releaseAPIURL)
	if apiURL == "" {
		apiURL = defaultYTDLPReleaseAPIURL
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "91")
	resp, err := client.Do(req)
	if err != nil {
		return githubRelease{}, errors.New("无法连接 GitHub 检查 yt-dlp 更新，请检查网络或 ytdlp.proxy")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return githubRelease{}, fmt.Errorf("检查 yt-dlp 更新失败（HTTP %d）", resp.StatusCode)
	}
	var release githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&release); err != nil {
		return githubRelease{}, errors.New("无法解析 yt-dlp 发布信息")
	}
	if strings.TrimSpace(release.TagName) == "" {
		return githubRelease{}, errors.New("yt-dlp 最新版本号为空")
	}
	return release, nil
}

// CheckUpdate queries the latest yt-dlp GitHub release and compares it against
// the currently resolved binary.
func (s *Service) CheckUpdate(ctx context.Context) (UpdateCheck, error) {
	cfg := s.Settings()
	currentBin := ResolveBinary(cfg)
	currentVersion := ""
	if currentBin != "" {
		currentVersion = probeBinaryVersion(currentBin)
	}
	assetName, supported := AssetNameForPlatform(s.platformOS(), s.platformArch())
	out := UpdateCheck{
		CurrentVersion: currentVersion,
		AssetName:      assetName,
		CheckedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	release, err := s.fetchLatestRelease(ctx, cfg)
	if err != nil {
		return out, err
	}
	latest := strings.TrimSpace(release.TagName)
	out.LatestVersion = latest
	out.ReleaseURL = strings.TrimSpace(release.HTMLURL)
	out.HasUpdate = latest != "" && (currentVersion == "" || CompareVersions(latest, currentVersion) > 0)
	_, _, assetsReady := findReleaseAssets(release, assetName)
	out.CanUpdate = supported && assetsReady && !hasExplicitBinaryPath(cfg) && strings.TrimSpace(cfg.ToolsRoot) != ""
	return out, nil
}

// UpdateBinary downloads the latest official yt-dlp standalone binary, verifies
// its SHA-256 against SHA2-256SUMS, self-tests --version, and atomically installs
// it into storage.data_dir/tools/yt-dlp without restarting 91.
func (s *Service) UpdateBinary(ctx context.Context) (UpdateResult, error) {
	if !s.updateMu.TryLock() {
		return UpdateResult{}, errors.New("已有 yt-dlp 更新正在进行，请稍候")
	}
	defer s.updateMu.Unlock()

	cfg := s.Settings()
	if hasExplicitBinaryPath(cfg) {
		return UpdateResult{}, errors.New("当前 yt-dlp 使用自定义绝对路径（ytdlp.binary_path），请手动更新或改回默认 yt-dlp")
	}
	if strings.TrimSpace(cfg.ToolsRoot) == "" {
		return UpdateResult{}, errors.New("未配置托管工具目录")
	}
	assetName, supported := AssetNameForPlatform(s.platformOS(), s.platformArch())
	if !supported {
		return UpdateResult{}, fmt.Errorf("当前平台（%s/%s）暂不支持自动更新 yt-dlp", s.platformOS(), s.platformArch())
	}

	currentBin := ResolveBinary(cfg)
	currentVersion := ""
	if currentBin != "" {
		currentVersion = probeBinaryVersion(currentBin)
	}

	release, err := s.fetchLatestRelease(ctx, cfg)
	if err != nil {
		return UpdateResult{}, err
	}
	latest := strings.TrimSpace(release.TagName)
	if currentVersion != "" && CompareVersions(latest, currentVersion) <= 0 {
		return UpdateResult{
			PreviousVersion: currentVersion,
			CurrentVersion:  currentVersion,
			BinaryPath:      currentBin,
			Updated:         false,
		}, nil
	}

	binaryURL, checksumsURL, ok := findReleaseAssets(release, assetName)
	if !ok {
		return UpdateResult{}, fmt.Errorf("最新 yt-dlp 发布中缺少 %s 或 SHA2-256SUMS", assetName)
	}

	client, err := s.updateHTTPClient(cfg.Proxy, 5*time.Minute)
	if err != nil {
		return UpdateResult{}, err
	}
	reqCtx, err := scopedproxy.WithURL(ctx, cfg.Proxy)
	if err != nil {
		return UpdateResult{}, errors.New("ytdlp.proxy 配置无效")
	}

	expectedSHA, err := fetchExpectedSHA256(reqCtx, client, checksumsURL, assetName)
	if err != nil {
		return UpdateResult{}, err
	}

	if err := os.MkdirAll(cfg.ToolsRoot, 0o755); err != nil {
		return UpdateResult{}, errors.New("无法创建 yt-dlp 工具目录")
	}
	tmpFile, err := os.CreateTemp(cfg.ToolsRoot, ".yt-dlp-update-*.tmp")
	if err != nil {
		return UpdateResult{}, errors.New("无法创建 yt-dlp 更新临时文件")
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	actualSHA, err := downloadToFileWithSHA256(reqCtx, client, binaryURL, tmpFile, maxYTDLPBinaryBytes)
	closeErr := tmpFile.Close()
	if err != nil {
		return UpdateResult{}, err
	}
	if closeErr != nil {
		return UpdateResult{}, errors.New("无法保存下载的 yt-dlp 二进制文件")
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return UpdateResult{}, errors.New("yt-dlp 二进制 SHA-256 校验失败，已中止更新")
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return UpdateResult{}, errors.New("无法设置 yt-dlp 可执行权限")
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer verifyCancel()
	out, err := exec.CommandContext(verifyCtx, tmpPath, "--version").Output()
	if err != nil {
		return UpdateResult{}, errors.New("新下载的 yt-dlp 无法在本机正常运行，已放弃替换")
	}
	verifiedVersion := strings.TrimSpace(string(out))
	if verifiedVersion == "" {
		return UpdateResult{}, errors.New("新下载的 yt-dlp 未返回有效版本号，已放弃替换")
	}

	target := managedBinaryPath(cfg)
	if err := os.Rename(tmpPath, target); err != nil {
		return UpdateResult{}, errors.New("无法替换 yt-dlp 二进制文件，请检查目录权限")
	}
	_ = atomicfile.SyncDirectory(cfg.ToolsRoot)
	invalidateBinaryVersionCache(target)
	s.wake()

	return UpdateResult{
		PreviousVersion: currentVersion,
		CurrentVersion:  verifiedVersion,
		BinaryPath:      target,
		Updated:         true,
	}, nil
}

func findReleaseAssets(release githubRelease, assetName string) (binaryURL, checksumsURL string, ok bool) {
	for _, asset := range release.Assets {
		switch asset.Name {
		case assetName:
			binaryURL = strings.TrimSpace(asset.BrowserDownloadURL)
		case "SHA2-256SUMS":
			checksumsURL = strings.TrimSpace(asset.BrowserDownloadURL)
		}
	}
	return binaryURL, checksumsURL, binaryURL != "" && checksumsURL != ""
}

func fetchExpectedSHA256(ctx context.Context, client *http.Client, checksumsURL, assetName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "91")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("无法下载 yt-dlp 校验文件 SHA2-256SUMS")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 SHA2-256SUMS 失败（HTTP %d）", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumsBytes))
	if err != nil {
		return "", errors.New("读取 SHA2-256SUMS 失败")
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == assetName && len(fields[0]) == 64 {
			if _, err := hex.DecodeString(fields[0]); err == nil {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", fmt.Errorf("SHA2-256SUMS 中未找到 %s 的校验值", assetName)
}

func downloadToFileWithSHA256(ctx context.Context, client *http.Client, downloadURL string, dst *os.File, maxBytes int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "91")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("下载 yt-dlp 二进制失败，请检查网络或 ytdlp.proxy")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 yt-dlp 二进制失败（HTTP %d）", resp.StatusCode)
	}
	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxBytes+1)
	written, err := io.Copy(io.MultiWriter(dst, hasher), limited)
	if err != nil {
		return "", errors.New("写入 yt-dlp 二进制文件失败")
	}
	if written <= 0 {
		return "", errors.New("下载的 yt-dlp 文件为空")
	}
	if written > maxBytes {
		return "", errors.New("下载的 yt-dlp 文件超过大小上限")
	}
	if err := dst.Sync(); err != nil {
		return "", errors.New("同步 yt-dlp 文件失败")
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func (s *Service) platformOS() string {
	if s.goos != "" {
		return s.goos
	}
	return runtime.GOOS
}

func (s *Service) platformArch() string {
	if s.goarch != "" {
		return s.goarch
	}
	return runtime.GOARCH
}
