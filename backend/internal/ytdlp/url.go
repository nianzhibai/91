package ytdlp

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxURLBytes = 4096

var rawURLPattern = regexp.MustCompile(`https?://[^\s<>"]+`)

var blockedRemotePrefixes = mustPrefixes(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"::/96",
	"::1/128",
	"64:ff9b::/96",
	"64:ff9b:1::/48",
	"100::/64",
	"2001::/32",
	"2001:db8::/32",
	"2002::/16",
	"fc00::/7",
	"fe80::/10",
	"fec0::/10",
	"ff00::/8",
)

var cloudMetadataAddresses = map[netip.Addr]struct{}{
	netip.MustParseAddr("100.100.100.200"): {},
	netip.MustParseAddr("168.63.129.16"):   {},
	netip.MustParseAddr("169.254.169.254"): {},
	netip.MustParseAddr("169.254.170.2"):   {},
}

func mustPrefixes(values ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		out = append(out, netip.MustParsePrefix(value))
	}
	return out
}

// ExtractExternalURL finds the first non-Telegram HTTP(S) URL in Telegram
// message entities or freeform share text (such as Bilibili/Douyin share copy).
func ExtractExternalURL(text string, entityURLs []string) (string, bool) {
	for _, candidate := range entityURLs {
		if cleaned, ok := cleanExtractedURL(candidate); ok {
			return cleaned, true
		}
	}
	for _, match := range rawURLPattern.FindAllString(text, 8) {
		if cleaned, ok := cleanExtractedURL(match); ok {
			return cleaned, true
		}
	}
	return "", false
}

func cleanExtractedURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	// Trim trailing punctuation commonly attached by mobile share copy.
	raw = strings.TrimRight(raw, ".,;:!?\"'】）)]>》」。，；！？、…")
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || isTelegramHost(host) {
		return "", false
	}
	return u.String(), true
}

func isTelegramHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "t.me", "www.t.me", "telegram.me", "www.telegram.me", "telegram.dog", "www.telegram.dog":
		return true
	default:
		return false
	}
}

// NormalizeURL parses and normalizes an external video URL (including common
// X/Twitter embed mirrors such as fxtwitter/vxtwitter/fixupx) and returns a
// safe display label for the platform.
func NormalizeURL(raw string) (*url.URL, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", errors.New("视频链接不能为空")
	}
	if len(raw) > maxURLBytes {
		return nil, "", errors.New("视频链接过长")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" {
		return nil, "", errors.New("视频链接格式无效")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return nil, "", errors.New("仅支持 HTTP/HTTPS 视频链接")
	}
	if u.User != nil {
		return nil, "", errors.New("视频链接不能包含用户名或密码")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, "", errors.New("视频链接缺少主机名")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, "", errors.New("视频链接端口无效")
		}
	}
	if isTelegramHost(host) {
		return nil, "", errors.New("请直接发送 Telegram 消息链接")
	}
	// Normalize common X/Twitter embed proxy mirrors used in Telegram chats.
	switch host {
	case "fxtwitter.com", "www.fxtwitter.com", "vxtwitter.com", "www.vxtwitter.com",
		"fixvx.com", "www.fixvx.com", "fixupx.com", "www.fixupx.com",
		"twitter.com", "www.twitter.com", "mobile.twitter.com", "mobile.x.com", "www.x.com":
		if port := u.Port(); port != "" {
			u.Host = "x.com:" + port
		} else {
			u.Host = "x.com"
		}
	}
	u.Fragment = ""
	return u, SourceLabelForHost(u.Hostname()), nil
}

// ShouldUseNoPlaylist returns true when u directly targets a single video
// (such as YouTube watch?v=...&list=... or /shorts/...) so incidental playlist
// query parameters do not trigger downloading an entire playlist.
func ShouldUseNoPlaylist(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	path := strings.TrimRight(u.Path, "/")
	switch host {
	case "youtu.be", "www.youtu.be":
		return len(strings.Trim(path, "/")) > 0
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com":
		if path == "/watch" && strings.TrimSpace(u.Query().Get("v")) != "" {
			return true
		}
		if strings.HasPrefix(path, "/shorts/") || strings.HasPrefix(path, "/live/") || strings.HasPrefix(path, "/embed/") {
			return true
		}
		return false
	default:
		return false
	}
}

// SourceLabelForHost converts a hostname into a concise platform label.
func SourceLabelForHost(host string) string {
	base := BaseDomain(host)
	switch base {
	case "youtube.com", "youtu.be":
		return "YouTube"
	case "x.com", "twitter.com", "t.co":
		return "X"
	case "pornhub.com", "pornhubpremium.com":
		return "Pornhub"
	case "bilibili.com", "b23.tv":
		return "Bilibili"
	case "douyin.com", "iesdouyin.com":
		return "Douyin"
	case "tiktok.com":
		return "TikTok"
	case "instagram.com":
		return "Instagram"
	default:
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" {
			return "外部链接"
		}
		return host
	}
}

// SourceLabelForExtractor returns a human-friendly label from a yt-dlp extractor key.
func SourceLabelForExtractor(extractor, fallbackHost string) string {
	key := strings.ToLower(strings.TrimSpace(extractor))
	switch {
	case strings.HasPrefix(key, "youtube"):
		return "YouTube"
	case key == "twitter" || strings.HasPrefix(key, "twitter:") || key == "x":
		return "X"
	case strings.HasPrefix(key, "pornhub"):
		return "Pornhub"
	case strings.HasPrefix(key, "bilibili"):
		return "Bilibili"
	case strings.HasPrefix(key, "douyin"):
		return "Douyin"
	case strings.HasPrefix(key, "tiktok"):
		return "TikTok"
	case strings.HasPrefix(key, "instagram"):
		return "Instagram"
	case key != "" && key != "generic":
		return strings.TrimSpace(extractor)
	default:
		return SourceLabelForHost(fallbackHost)
	}
}

// ValidateTargetURL checks URL syntax and enforces SSRF protections.
// Literal private IPs and local hostnames are always blocked; in direct mode
// (hasProxy == false) DNS resolution is also verified to resolve only public IPs.
func ValidateTargetURL(ctx context.Context, raw string, hasProxy bool) (*url.URL, string, error) {
	u, label, err := NormalizeURL(raw)
	if err != nil {
		return nil, "", err
	}
	host := strings.ToLower(strings.TrimSpace(strings.Trim(u.Hostname(), "[]")))
	if isBlockedLocalHostname(host) {
		return nil, "", errors.New("视频链接必须指向公网地址")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !isPublicIP(addr) {
			return nil, "", errors.New("视频链接必须指向公网地址")
		}
		return u, label, nil
	}
	if !hasProxy {
		resolveCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, "", errors.New("无法解析视频链接主机，如需代理请检查 ytdlp.proxy 配置")
		}
		for _, ip := range ips {
			if !isPublicIP(ip) {
				return nil, "", errors.New("视频链接必须指向公网地址")
			}
		}
	}
	return u, label, nil
}

func isBlockedLocalHostname(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" || host == "metadata.google.internal" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func isPublicIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() ||
		ip.IsUnspecified() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() {
		return false
	}
	if _, blocked := cloudMetadataAddresses[ip]; blocked {
		return false
	}
	for _, prefix := range blockedRemotePrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// BaseDomain extracts a normalized registrable domain (eTLD+1) for cookie
// matching and platform labeling, collapsing subdomains like cn.pornhub.com.
func BaseDomain(host string) string {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return host
	}
	parts := strings.Split(host, ".")
	if len(parts) <= 2 {
		return host
	}
	lastTwo := parts[len(parts)-2] + "." + parts[len(parts)-1]
	switch lastTwo {
	case "co.uk", "org.uk", "ac.uk", "com.cn", "net.cn", "org.cn", "co.jp", "ne.jp", "com.tw", "com.hk", "com.au", "com.br":
		if len(parts) >= 3 {
			return parts[len(parts)-3] + "." + lastTwo
		}
	}
	return lastTwo
}
