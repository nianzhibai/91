package ytdlp

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

var httpStatusPattern = regexp.MustCompile(`\bhttp( ?error)?[ \t]+([0-9]{3})\b`)

func commandHTTPStatus(text string) string {
	var bare, explicit string
	for _, match := range httpStatusPattern.FindAllStringSubmatch(text, -1) {
		if match[1] != "" {
			explicit = match[2]
		} else {
			bare = match[2]
		}
	}
	if explicit != "" {
		return explicit
	}
	return bare
}

func splitCommandStderr(lower string) (errText, warnings string) {
	if i := strings.LastIndex(lower, "\nerror:"); i >= 0 {
		return lower[i+1:], lower[:i]
	}
	if strings.HasPrefix(lower, "error:") {
		return lower, ""
	}
	var nonWarnings []string
	for _, line := range strings.Split(lower, "\n") {
		if !strings.HasPrefix(strings.TrimLeft(line, " \t"), "warning:") {
			nonWarnings = append(nonWarnings, line)
		}
	}
	return strings.Join(nonWarnings, "\n"), ""
}

func warningHTTPStatus(warnings string) string {
	var lines []string
	inWarning := false
	for _, line := range strings.Split(warnings, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case strings.HasPrefix(trimmed, "warning:"):
			inWarning = true
		case strings.HasPrefix(trimmed, "error:"):
			inWarning = false
			lines = lines[:0]
		}
		if inWarning {
			lines = append(lines, line)
		}
	}
	return commandHTTPStatus(strings.Join(lines, "\n"))
}

// classifyCommandError converts raw yt-dlp stderr into a safe, redacted
// user-facing mediaimport.SourceError and decides whether automatic retry applies.
func classifyCommandError(err error, stderr string, timedOut, idleTimedOut, diskLow bool) error {
	if diskLow {
		return &mediaimport.SourceError{
			Message:             "磁盘可用空间不足，无法继续下载外部视频",
			WaitForAvailability: true,
		}
	}
	if idleTimedOut {
		return &mediaimport.SourceError{
			Message:    "外部视频下载长时间无进度，将自动重试",
			RetryAfter: 15 * time.Second,
		}
	}
	if timedOut || errors.Is(err, context.DeadlineExceeded) {
		return &mediaimport.SourceError{
			Message:    "外部视频解析或下载超时，将自动重试",
			RetryAfter: 15 * time.Second,
		}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}

	// Ignore warnings from earlier attempts and optional resources. Some extractors
	// (e.g. Douyin) report the HTTP status only in warnings before a cookie error.
	lower, warnings := splitCommandStderr(strings.ToLower(stderr))
	needsCookies := strings.Contains(lower, "fresh cookies") || strings.Contains(lower, "cookies are needed")
	status := commandHTTPStatus(lower)
	if status == "" && needsCookies {
		status = warningHTTPStatus(warnings)
	}
	switch {
	case status == "412":
		return &mediaimport.SourceError{
			Message: "目标站点触发风控（HTTP 412），请检查站点 Cookie 和代理出口后重试",
		}
	case status == "403":
		return &mediaimport.SourceError{
			Message: "目标站点拒绝访问（HTTP 403），请检查访问权限或更新对应站点的 Cookie 后重试",
		}
	case status == "401":
		return &mediaimport.SourceError{
			Message: "目标站点拒绝访问（HTTP 401），可尝试配置对应站点 Cookie 或更换代理",
		}
	case strings.Contains(lower, "sign in to confirm you're not a bot"),
		strings.Contains(lower, "sign in to confirm you’re not a bot"),
		strings.Contains(lower, "confirm your age"),
		needsCookies,
		strings.Contains(lower, "use --cookies"),
		strings.Contains(lower, "login required"),
		strings.Contains(lower, "nsfw tweet requires authentication"),
		strings.Contains(lower, "requires authentication"),
		strings.Contains(lower, "only available for registered users"):
		return &mediaimport.SourceError{
			Message: "该视频需要登录或有效 Cookie，请在后台为对应站点配置 cookies.txt",
		}
	case strings.Contains(lower, "not available in your country"),
		strings.Contains(lower, "geo-restricted"),
		strings.Contains(lower, "blocked it in your country"),
		strings.Contains(lower, "not available in your region"):
		return &mediaimport.SourceError{
			Message: "该视频存在地区限制，请检查 ytdlp.proxy 代理出口地区",
		}
	case strings.Contains(lower, "unsupported url"):
		return &mediaimport.SourceError{
			Message: "yt-dlp 不支持解析该链接",
		}
	case strings.Contains(lower, "no video could be found"),
		strings.Contains(lower, "no video formats found"),
		strings.Contains(lower, "video unavailable"),
		strings.Contains(lower, "private video"),
		strings.Contains(lower, "this video has been removed"),
		strings.Contains(lower, "has been deleted"),
		strings.Contains(lower, "status not found"),
		status == "404":
		return &mediaimport.SourceError{
			Message: "视频不存在、已删除、为私密内容或该链接不含可下载视频",
		}
	case strings.Contains(lower, "is live"),
		strings.Contains(lower, "live event"),
		strings.Contains(lower, "premieres in"),
		strings.Contains(lower, "does not pass filter (!is_live"):
		return &mediaimport.SourceError{
			Message: "暂不支持保存直播或尚未开播的视频",
		}
	case strings.Contains(lower, "file is larger than max-filesize"),
		strings.Contains(lower, "max-filesize"):
		return &mediaimport.SourceError{
			Message: "视频超过配置的单文件大小限制",
		}
	case status == "429",
		strings.Contains(lower, "too many requests"),
		strings.Contains(lower, "rate limit"):
		return &mediaimport.SourceError{
			Message:    "目标站点触发限流，稍后自动重试",
			RetryAfter: time.Minute,
		}
	case strings.Contains(lower, "impersonate target"),
		strings.Contains(lower, "curl_cffi"):
		return &mediaimport.SourceError{
			Message: "当前 yt-dlp 不支持配置的浏览器伪装（impersonate），请检查 ytdlp.impersonate 或升级 yt-dlp",
		}
	case strings.Contains(lower, "timed out"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "connection aborted"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "temporary failure in name resolution"),
		strings.Contains(lower, "unable to download webpage"),
		strings.Contains(lower, "proxyerror"),
		status == "500",
		status == "502",
		status == "503",
		status == "504":
		return &mediaimport.SourceError{
			Message:    "外部视频连接或下载中断，将自动重试",
			RetryAfter: 15 * time.Second,
		}
	default:
		return &mediaimport.SourceError{
			Message: "外部视频解析或下载失败，请在后台日志查看详情",
		}
	}
}
