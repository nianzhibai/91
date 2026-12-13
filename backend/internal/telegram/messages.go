package telegram

import (
	"fmt"
	"html"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/mediaimport"
)

// Receipts store outcomes, not Telegram markup. Rendering stays here so changes
// to wording and layout do not affect reception, persistence, or delivery.
const (
	responseStart          = "start"
	responseHelp           = "help"
	responseTasks          = "tasks"
	responseUnknownCommand = "unknown_command"
	responseLinksDisabled  = "links_disabled"
	responseInvalidLink    = "invalid_message_link"
	responseUserID         = "user_id"
	responseStatus         = "status"
	responseNeedsAccess    = "needs_access"
	responseUnsupported    = "unsupported_media"
)

type button struct{ label, data, url string }

type botMessage struct {
	text     string
	videoURL string
	rows     [][]button
}

func (m *botMessage) addRow(buttons ...button) {
	if len(buttons) > 0 {
		m.rows = append(m.rows, buttons)
	}
}

var (
	tasksButton  = button{label: "📋 我的任务", data: responseTasks}
	statusButton = button{label: "📊 保存统计", data: responseStatus}
	helpButton   = button{label: "📖 使用说明", data: responseHelp}
	homeButton   = button{label: "🏠 返回首页", data: responseStart}
)

func renderReceiptMessage(r catalog.TelegramReceipt, links bool, site string) botMessage {
	var out botMessage
	switch r.Response {
	case responseStart:
		out.text = "🎬 <b>欢迎使用 91 视频助手</b>\n\n📹 直接发送或转发视频\n🔗 单独发送 Telegram 消息链接"
		if links {
			out.text += "\n🌐 发送 Pornhub、YouTube、X 等视频链接"
		}
		out.text += "\n\n我会在同一条消息里更新进度，保存完成后即可在媒体库查看。"
		out.addRow(tasksButton, statusButton)
		row := []button{helpButton}
		if site != "" {
			row = append(row, button{label: "🌐 打开网站", url: site})
		}
		out.addRow(row...)
	case responseHelp:
		out.text = "📖 <b>如何保存视频到 91</b>\n\n<b>发送或转发视频</b>\n视频说明会作为标题，多行合并，过长时会截短。没有说明时优先使用文件名。" +
			"\n\n<b>Telegram 消息链接</b>\n请单独发送机器人能访问的消息链接。媒体组会一起保存，只收视频。"
		if links {
			out.text += "\n\n<b>外部视频</b>\n直接发送分享内容，每条消息只处理第一个外部链接。自定义标题可用\n<code>/dl https://youtu.be/xxxx 旅行日记</code>"
		}
		out.text += "\n\n/tasks 我的任务 · /status 全站保存统计\n/id 查看我的 Telegram ID"
		out.addRow(homeButton, tasksButton)
	case responseUserID:
		out.text = "👤 <b>你的 Telegram ID</b>\n\n<code>" + strconv.FormatInt(r.SenderID, 10) + "</code>"
	case responseNeedsAccess:
		out.text = "🔒 <b>需要开通权限</b>\n\n请将下面的 Telegram ID 发给网站管理员。\n<code>" + strconv.FormatInt(r.SenderID, 10) + "</code>\n\n开通后，重新发送 /start 即可。"
	case responseUnknownCommand:
		out.text = "ℹ️ <b>未识别的命令</b>\n发送 /help 查看用法，或用 /tasks 查看保存进度。"
	case responseInvalidLink:
		out.text = "🔗 <b>无法识别 Telegram 消息链接</b>\n请单独发送频道或群组的消息链接，去掉附加文字，或直接转发视频。"
	case responseLinksDisabled:
		out.text = "🔗 <b>外部视频链接解析未开启</b>\n请联系管理员开启此功能，或直接发送视频文件。"
	case responseUnsupported:
		out.text = "ℹ️ <b>请发送视频</b>\n支持直接发送或转发视频、视频文件和 Telegram 消息链接。发送 /help 查看示例。"
	case catalog.TelegramResponseQueueFull:
		out.text = "⏳ <b>队列已满</b>\n本次未加入队列，请稍后重新发送视频或链接。"
	default:
		// Older receipts and rejection reasons are untrusted plain text.
		out.text = "ℹ️ <b>提示</b>\n\n" + messageText(r.Response, 600)
	}
	return out
}

func renderStatusMessage(stats catalog.TelegramImportStats) botMessage {
	out := botMessage{text: fmt.Sprintf("📊 <b>全站保存统计</b>\n所有用户通过 Telegram 提交的任务，按入库结果统计。\n\n"+
		"今日成功：%d 个\n今日失败：%d 个\n今日重复跳过：%d 个\n\n进行中：%d 个（含排队 %d 个）\n累计成功：%d 个",
		stats.TodayCompleted, stats.TodayFailed, stats.TodaySkipped, stats.Active, stats.Queued, stats.TotalCompleted)}
	out.addRow(button{label: "🔄 刷新", data: responseStatus}, tasksButton, homeButton)
	return out
}

func videoURL(j *catalog.RemoteUploadJob, site string) string {
	if j.State != catalog.RemoteUploadCompleted || j.CompletedVideoID == "" || site == "" {
		return ""
	}
	return strings.TrimRight(site, "/") + "/video/" + url.PathEscape(j.CompletedVideoID)
}

func failureReason(j *catalog.RemoteUploadJob, limit int) string {
	// Older persisted errors may still contain a retry promise.
	reason := strings.TrimSuffix(strings.TrimSuffix(j.ErrorMessage, "，将自动重试"), "，稍后自动重试")
	return messageText(reason, limit)
}

func durationText(seconds int64) string {
	if seconds < 60 {
		return fmt.Sprintf("%d 秒", seconds)
	}
	if seconds < 3600 {
		return fmt.Sprintf("%d 分 %02d 秒", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%d 小时 %02d 分", seconds/3600, seconds%3600/60)
}

// Coarse retry intervals keep idle retry_wait receipts idempotent across
// 5-second notification checks instead of editing a live second countdown.
func retryWaitText(remaining time.Duration) string {
	seconds := (remaining.Milliseconds() + 999) / 1000
	if seconds <= 0 {
		return "，即将重试"
	}
	if seconds <= 60 {
		return "，约 1 分钟内再试"
	}
	minutes := (seconds + 59) / 60
	if minutes < 60 {
		return fmt.Sprintf("，约 %d 分钟后再试", minutes)
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("，约 %d 小时后再试", minutes/60)
	}
	return fmt.Sprintf("，约 %d 小时 %d 分钟后再试", minutes/60, minutes%60)
}

func importMessageTitle(j *catalog.RemoteUploadJob) string {
	title := strings.TrimSpace(j.ResolvedTitle)
	if title == "" {
		title = strings.TrimSpace(j.RequestedTitle)
	}
	if title == "" && j.SourceKind == catalog.ImportSourceYTDLP {
		title = strings.TrimSpace(j.SourceLabel)
	}
	if title == "" {
		title = "未命名视频"
	}
	return messageText(title, 120)
}

func renderDuplicateImportMessage(j *catalog.RemoteUploadJob, siteBaseURL string) botMessage {
	return botMessage{
		text:     "♻️ <b>检测到重复视频</b>\n" + importMessageTitle(j) + "\n之前已保存，已跳过下载和入库",
		videoURL: videoURL(j, siteBaseURL),
	}
}

func renderImportMessage(j *catalog.RemoteUploadJob, siteBaseURL string, bytesPerSecond int64) botMessage {
	title := importMessageTitle(j)
	if source := messageText(j.SourceLabel, 40); source != "" && source != title {
		title += "\n来源：" + source
	}
	var out botMessage
	switch j.State {
	case catalog.RemoteUploadCompleted:
		out.text = "✅ <b>已保存</b>\n" + title + "\n已加入媒体库"
		if size := j.TotalBytes; size > 0 {
			out.text += " · " + formatDownloadBytes(size)
		}
		out.videoURL = videoURL(j, siteBaseURL)
	case catalog.RemoteUploadFailed:
		reason := failureReason(j, 300)
		if reason == "" {
			reason = "暂时无法完成保存，请在网站后台查看详情"
		}
		out.text = "❌ <b>保存失败</b>\n" + title + "\n" + reason
		if j.RetryCount > 0 {
			out.text += fmt.Sprintf("\n已自动重试 %d 次，任务已停止。", j.RetryCount)
		}
		if j.SourceKind == catalog.ImportSourceYTDLP && strings.Contains(reason, "HTTP 4") {
			out.text += "\n如需更改站点设置，请联系管理员。"
		}
		out.text += "\n可用 /tasks 查看任务。"
	case catalog.RemoteUploadCanceled:
		out.text = "⏹ <b>已取消保存</b>\n" + title
	default:
		icon := "⏳"
		if j.State == catalog.RemoteUploadDownloading && !j.CancelRequested {
			switch j.Stage {
			case "ytdlp_extracting":
				icon = "🔍"
			case "ytdlp_remuxing":
				icon = "🔄"
			default:
				icon = "⬇️"
			}
		}
		out.text = icon + " <b>" + importProgressText(j) + "</b>\n" + title
		if j.State == catalog.RemoteUploadQueued && j.Stage == "retry_wait" && !j.CancelRequested {
			if reason := failureReason(j, 150); reason != "" {
				out.text += "\n" + reason
			}
			if j.RetryCount > 0 {
				out.text += fmt.Sprintf("\n第 %d/%d 次自动重试", j.RetryCount, mediaimport.MaxImportRetries)
			} else {
				out.text += "\n等待服务恢复"
			}
			if j.NextAttempt > 0 {
				out.text += retryWaitText(time.Until(time.UnixMilli(j.NextAttempt)))
			}
			out.text += "。无需重新发送。"
		}
		if j.State == catalog.RemoteUploadDownloading && !j.CancelRequested && j.Stage != "ytdlp_extracting" && j.Stage != "ytdlp_remuxing" {
			if j.TotalBytes > 0 {
				downloaded := min(max(j.BytesDownloaded, 0), j.TotalBytes)
				ratio := float64(downloaded) / float64(j.TotalBytes)
				const width = 12
				filled := int(ratio * width)
				out.text += fmt.Sprintf("\n\n<code>%s%s %3d%%</code>\n%s / %s",
					strings.Repeat("█", filled), strings.Repeat("░", width-filled), int(ratio*100),
					formatDownloadBytes(downloaded), formatDownloadBytes(j.TotalBytes))
				if bytesPerSecond < 0 {
					out.text += "\n速度：测速中"
				} else {
					out.text += "\n速度：" + formatDownloadBytes(bytesPerSecond) + "/s"
					if remaining := j.TotalBytes - downloaded; bytesPerSecond > 0 && remaining > 0 {
						out.text += "\n预计剩余：" + durationText(1+(remaining-1)/bytesPerSecond)
					}
				}
			} else if j.BytesDownloaded > 0 {
				out.text += "\n\n已下载：" + formatDownloadBytes(j.BytesDownloaded)
				if bytesPerSecond >= 0 {
					out.text += "\n速度：" + formatDownloadBytes(bytesPerSecond) + "/s"
				}
			}
		}
	}
	return out
}

func formatDownloadBytes(size int64) string {
	for _, unit := range []struct {
		bytes int64
		name  string
	}{
		{1 << 30, "GiB"},
		{1 << 20, "MiB"},
		{1 << 10, "KiB"},
	} {
		if size >= unit.bytes {
			return fmt.Sprintf("%.1f %s", float64(size)/float64(unit.bytes), unit.name)
		}
	}
	return fmt.Sprintf("%d B", size)
}

func renderMediaGroupMessage(jobs []*catalog.RemoteUploadJob, duplicateJobIDs []string, siteBaseURL string, speed func(string) int64) botMessage {
	completed, failed, canceled, duplicates := 0, 0, 0, 0
	var active, firstCompleted *catalog.RemoteUploadJob
	var failures []string
	for i, job := range jobs {
		if slices.Contains(duplicateJobIDs, job.ID) {
			duplicates++
			if firstCompleted == nil {
				firstCompleted = job
			}
			continue
		}
		switch job.State {
		case catalog.RemoteUploadCompleted:
			completed++
			if firstCompleted == nil {
				firstCompleted = job
			}
		case catalog.RemoteUploadFailed:
			failed++
			if failed <= 3 {
				reason := failureReason(job, 70)
				if reason == "" {
					reason = "保存失败"
				}
				failures = append(failures, fmt.Sprintf("第 %d 个 · %s", i+1, reason))
			}
		case catalog.RemoteUploadCanceled:
			canceled++
		default:
			if active == nil || job.State != catalog.RemoteUploadQueued {
				active = job
			}
		}
	}
	heading := "⏳ <b>正在保存媒体组</b>"
	if active == nil {
		heading = "✅ <b>媒体组已保存</b>"
		if failed+canceled > 0 {
			heading = "⚠️ <b>媒体组处理完成</b>"
		}
	}
	out := botMessage{text: fmt.Sprintf("%s\n\n已保存：%d / %d", heading, completed, len(jobs))}
	if duplicates == len(jobs) && duplicates > 0 {
		out.text = fmt.Sprintf("♻️ <b>媒体组视频均已保存过</b>\n\n重复跳过：%d / %d\n已跳过下载和入库", duplicates, len(jobs))
	} else if duplicates > 0 {
		out.text = fmt.Sprintf("%s\n\n新增保存：%d / %d\n重复跳过：%d", heading, completed, len(jobs)-duplicates, duplicates)
	}
	if failed+canceled > 0 {
		out.text += fmt.Sprintf("\n失败：%d · 已取消：%d", failed, canceled)
		if len(failures) > 0 {
			out.text += "\n" + strings.Join(failures, "\n")
		}
		if failed > len(failures) {
			out.text += fmt.Sprintf("\n另有 %d 项失败", failed-len(failures))
		}
	}
	if active != nil {
		out.text += "\n\n" + renderImportMessage(active, "", speed(active.ID)).text
	} else if firstCompleted != nil {
		out.videoURL = videoURL(firstCompleted, siteBaseURL)
	}
	return out
}

func importProgressText(j *catalog.RemoteUploadJob) string {
	if j.CancelRequested {
		return "正在取消保存"
	}
	switch j.State {
	case catalog.RemoteUploadDownloading:
		switch j.Stage {
		case "ytdlp_extracting":
			return "正在解析视频链接"
		case "ytdlp_remuxing":
			return "正在处理视频"
		case "ytdlp_downloading":
			return "正在下载外部视频"
		default:
			if j.SourceKind == catalog.ImportSourceYTDLP {
				return "正在准备外部视频"
			}
			return "正在从 Telegram 下载视频"
		}
	case catalog.RemoteUploadValidating:
		return "正在校验视频"
	case catalog.RemoteUploadSaving:
		return "正在保存到媒体库"
	case catalog.RemoteUploadQueued:
		if j.Stage == "retry_wait" {
			return "等待重试保存"
		}
		if j.Stage == "ytdlp_queued" {
			return "已加入解析队列"
		}
	}
	return "已加入队列"
}

// Bound dynamic fields before escaping, keeping messages short and HTML intact.
// Collapse embedded newlines so captions and errors cannot disrupt the layout.
func messageText(text string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > limit {
		runes = append(runes[:limit-1], '…')
	}
	return html.EscapeString(string(runes))
}
