package ytdlp

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/atomicfile"
)

const maxCookieFileBytes = 1 << 20 // 1 MiB

var cookieDomainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)

type CookieEntry struct {
	Domain    string `json:"domain"`
	SizeBytes int64  `json:"sizeBytes"`
	UpdatedAt string `json:"updatedAt"`
}

// NormalizeCookieDomain validates and canonicalizes a cookie domain label.
// Accepts "default" or a lowercase DNS domain (mapping twitter.com -> x.com, etc.).
func NormalizeCookieDomain(raw string) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(raw))
	domain = strings.TrimSuffix(domain, ".txt")
	domain = strings.Trim(domain, ".")
	if domain == "" {
		return "", errors.New("域名不能为空")
	}
	if domain == "default" {
		return "default", nil
	}
	if strings.Contains(domain, "..") || len(domain) > 253 || !cookieDomainPattern.MatchString(domain) || !strings.Contains(domain, ".") {
		return "", errors.New("域名格式无效，请填写如 youtube.com、x.com、pornhub.com 或 default")
	}
	return canonicalCookieAlias(domain), nil
}

func canonicalCookieAlias(domain string) string {
	switch domain {
	case "twitter.com", "fxtwitter.com", "vxtwitter.com", "fixupx.com", "fixvx.com":
		return "x.com"
	case "youtu.be":
		return "youtube.com"
	case "b23.tv":
		return "bilibili.com"
	case "pornhubpremium.com":
		return "pornhub.com"
	default:
		return domain
	}
}

func cookieFilePath(cookiesRoot, domain string) (string, error) {
	if strings.TrimSpace(cookiesRoot) == "" {
		return "", errors.New("cookies 目录未配置")
	}
	normalized, err := NormalizeCookieDomain(domain)
	if err != nil {
		return "", err
	}
	fileName := normalized + ".txt"
	if filepath.Base(fileName) != fileName || strings.ContainsAny(fileName, `/\`) {
		return "", errors.New("域名格式无效")
	}
	rootAbs, err := filepath.Abs(cookiesRoot)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, fileName)
	if filepath.Dir(target) != rootAbs {
		return "", errors.New("cookie 路径越界")
	}
	return target, nil
}

// ValidateNetscapeCookies performs basic format validation so malformed or
// binary uploads are rejected before yt-dlp sees them.
func ValidateNetscapeCookies(content []byte) error {
	if len(bytes.TrimSpace(content)) == 0 {
		return errors.New("Cookie 文件内容不能为空")
	}
	if len(content) > maxCookieFileBytes {
		return errors.New("Cookie 文件不能超过 1 MiB")
	}
	if bytes.IndexByte(content, 0) >= 0 {
		return errors.New("Cookie 文件必须为纯文本 Netscape cookies.txt 格式")
	}
	lines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	validLines := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#HttpOnly_") {
			trimmed = strings.TrimPrefix(trimmed, "#HttpOnly_")
		} else if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Count(trimmed, "\t") >= 6 {
			validLines++
		}
	}
	if validLines == 0 {
		return errors.New("未识别到有效的 Netscape cookies.txt 条目（每行应包含 7 列 Tab 分隔字段）")
	}
	return nil
}

// ListCookies lists configured domain cookie files without reading their secrets.
func ListCookies(cookiesRoot string) ([]CookieEntry, error) {
	if strings.TrimSpace(cookiesRoot) == "" {
		return []CookieEntry{}, nil
	}
	entries, err := os.ReadDir(cookiesRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []CookieEntry{}, nil
		}
		return nil, err
	}
	out := make([]CookieEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".txt") {
			continue
		}
		rawDomain := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		domain, err := NormalizeCookieDomain(rawDomain)
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		out = append(out, CookieEntry{
			Domain:    domain,
			SizeBytes: info.Size(),
			UpdatedAt: info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out, nil
}

// SaveCookie validates and atomically writes a Netscape cookies.txt with 0600 permissions.
func SaveCookie(cookiesRoot, domain string, content []byte) (CookieEntry, error) {
	if err := ValidateNetscapeCookies(content); err != nil {
		return CookieEntry{}, err
	}
	normalized, err := NormalizeCookieDomain(domain)
	if err != nil {
		return CookieEntry{}, err
	}
	target, err := cookieFilePath(cookiesRoot, normalized)
	if err != nil {
		return CookieEntry{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return CookieEntry{}, errors.New("无法创建 cookies 目录")
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".cookie-*.tmp")
	if err != nil {
		return CookieEntry{}, errors.New("无法创建临时 cookie 文件")
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return CookieEntry{}, errors.New("无法设置 cookie 文件权限")
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return CookieEntry{}, errors.New("无法写入 cookie 文件")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return CookieEntry{}, errors.New("无法同步 cookie 文件")
	}
	if err := tmp.Close(); err != nil {
		return CookieEntry{}, errors.New("无法保存 cookie 文件")
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return CookieEntry{}, errors.New("无法替换 cookie 文件")
	}
	_ = atomicfile.SyncDirectory(filepath.Dir(target))
	info, err := os.Stat(target)
	if err != nil {
		return CookieEntry{Domain: normalized, SizeBytes: int64(len(content)), UpdatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
	}
	return CookieEntry{
		Domain:    normalized,
		SizeBytes: info.Size(),
		UpdatedAt: info.ModTime().UTC().Format(time.RFC3339),
	}, nil
}

// DeleteCookie removes a domain cookie file safely.
func DeleteCookie(cookiesRoot, domain string) error {
	target, err := cookieFilePath(cookiesRoot, domain)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ResolveCookieFile returns the best matching cookie file path for rawURL:
// exact host -> registrable base domain (with site alias) -> default.txt.
func ResolveCookieFile(cookiesRoot, rawURL string) string {
	if strings.TrimSpace(cookiesRoot) == "" {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	base := BaseDomain(host)
	alias := canonicalCookieAlias(base)
	candidates := []string{host}
	if base != "" && base != host {
		candidates = append(candidates, base)
	}
	if alias != "" && alias != base && alias != host {
		candidates = append(candidates, alias)
	}
	// Also check legacy twitter.com.txt when normalized URL uses x.com.
	if alias == "x.com" {
		candidates = append(candidates, "twitter.com")
	}
	candidates = append(candidates, "default")

	rootResolved, err := filepath.EvalSymlinks(cookiesRoot)
	if err != nil {
		return ""
	}
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		file := filepath.Join(rootResolved, candidate+".txt")
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		if filepath.Dir(file) == rootResolved {
			return file
		}
	}
	return ""
}

// copyCookieFile copies the cookies.txt that applies to rawURL into dir and
// returns the copy's path, or "" when no cookie file applies. yt-dlp writes
// its --cookies file back on exit, so each run gets a private copy: parallel
// runs cannot overwrite each other and the administrator's upload stays as is.
func copyCookieFile(cookiesRoot, rawURL, dir string) (string, error) {
	source := ResolveCookieFile(cookiesRoot, rawURL)
	if source == "" {
		return "", nil
	}
	in, err := os.Open(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	defer in.Close()
	content, err := io.ReadAll(io.LimitReader(in, maxCookieFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(content) > maxCookieFileBytes {
		return "", errors.New("cookie file exceeds 1 MiB")
	}
	target := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(target, content, 0o600); err != nil {
		return "", err
	}
	return target, nil
}
