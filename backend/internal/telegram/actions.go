package telegram

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

type buttonQuery struct {
	ID, SenderID, ReplyID int64
	Data                  string
}

const (
	taskPageSize = 5
	staleButton  = "任务已变化或按钮已过期，请用 /tasks 查看。"
)

// An incoming receipt can point at a job started by another user after
// deduplication. Never grant control based on receipt ownership alone.
func ownsJob(j *catalog.RemoteUploadJob, botID, senderID int64) bool {
	if botID <= 0 || senderID <= 0 {
		return false
	}
	switch j.SourceKind {
	case catalog.ImportSourceTelegram:
		src, err := catalog.DecodeTelegramSource(j)
		return err == nil && src.BotID == botID && src.SenderID == senderID
	case catalog.ImportSourceYTDLP:
		src, err := catalog.DecodeYTDLPSource(j)
		return err == nil && src.Origin == catalog.YTDLPOriginTelegram && src.BotID == botID && src.SenderID == senderID && j.Stage != "deduped"
	}
	return false
}

func (s *Service) jobControl(j *catalog.RemoteUploadJob, senderID int64) button {
	if !s.Allowed(senderID) || !ownsJob(j, s.BotID(), senderID) {
		return button{}
	}
	switch {
	case j.CanCancel() && s.cancelImport != nil:
		return button{label: "✖ 取消保存", data: fmt.Sprintf("cancel:%d", j.Sequence)}
	case j.State == catalog.RemoteUploadFailed || j.State == catalog.RemoteUploadCanceled:
		if j.SourceKind == catalog.ImportSourceYTDLP && !s.externalLinksEnabled() {
			return button{}
		}
		return button{label: "🔄 重新尝试", data: fmt.Sprintf("retry:%d:%d", j.Sequence, j.FinishedAt.UnixMilli())}
	}
	return button{}
}

func (s *Service) retryJob(ctx context.Context, j *catalog.RemoteUploadJob) error {
	if j.SourceKind == catalog.ImportSourceYTDLP {
		return s.cat.RetryYTDLPImport(ctx, j.ID)
	}
	return s.cat.RetryTelegramImport(ctx, j.ID, s.BotID())
}

func (s *Service) groupJobs(ctx context.Context, r catalog.TelegramReceipt) ([]*catalog.RemoteUploadJob, bool, error) {
	jobs := make([]*catalog.RemoteUploadJob, 0, len(r.JobIDs))
	terminal := true
	for _, id := range r.JobIDs {
		j, err := s.cat.GetRemoteUploadJob(ctx, id)
		if err != nil {
			return nil, false, err
		}
		jobs = append(jobs, j)
		terminal = terminal && j.Terminal()
	}
	return jobs, terminal, nil
}

// Bind retry-all to this set of failures. A stale click must not retry a later
// failure, a canceled item or a video that somebody else submitted.
func (s *Service) groupRetry(jobs []*catalog.RemoteUploadJob, senderID int64) (button, []*catalog.RemoteUploadJob) {
	var failed []*catalog.RemoteUploadJob
	hash := sha256.New()
	for _, j := range jobs {
		if j.State != catalog.RemoteUploadFailed {
			continue
		}
		if b := s.jobControl(j, senderID); b.data != "" {
			fmt.Fprintln(hash, b.data)
			failed = append(failed, j)
		}
	}
	if len(failed) == 0 {
		return button{}, nil
	}
	return button{label: fmt.Sprintf("🔄 重试失败项 (%d)", len(failed)), data: fmt.Sprintf("batch:%x", hash.Sum(nil)[:12])}, failed
}

func (s *Service) groupSummary(r catalog.TelegramReceipt, jobs []*catalog.RemoteUploadJob, terminal bool) botMessage {
	msg := renderMediaGroupMessage(jobs, r.DuplicateJobIDs, s.settings().SiteBaseURL, func(id string) int64 {
		for _, j := range jobs {
			if j.ID == id {
				return s.jobSpeed(j, time.Now())
			}
		}
		return -1
	})
	if terminal {
		if b, _ := s.groupRetry(jobs, r.SenderID); b.data != "" {
			msg.addRow(b)
		}
		msg.addRow(button{label: "📋 查看详情", data: "group"})
	}
	return msg
}

func (s *Service) pageJobs(ctx context.Context, r catalog.TelegramReceipt, page int, group []*catalog.RemoteUploadJob) ([]*catalog.RemoteUploadJob, error) {
	offset := page * taskPageSize
	if group != nil {
		return group[min(offset, len(group)):], nil
	}
	return s.cat.ListTelegramTasks(ctx, r.BotID, r.SenderID, offset, taskPageSize+1)
}

func (s *Service) taskPage(ctx context.Context, r catalog.TelegramReceipt, page int, group []*catalog.RemoteUploadJob) (botMessage, error) {
	jobs, err := s.pageJobs(ctx, r, page, group)
	if err != nil {
		return botMessage{}, err
	}
	offset := page * taskPageSize
	kind := responseTasks
	m := botMessage{text: "📋 <b>我的任务</b> · 按提交时间倒序"}
	if group != nil {
		kind = "group"
		m.text = "📁 <b>媒体组详情</b>"
	}
	if len(jobs) == 0 {
		m.text += "\n\n暂无可显示的任务。"
	}
	site := s.settings().SiteBaseURL
	for i, j := range jobs[:min(taskPageSize, len(jobs))] {
		n := offset + i + 1
		status := importProgressText(j)
		switch {
		case j.Stage == "duplicate" || slices.Contains(r.DuplicateJobIDs, j.ID):
			status = "♻️ 重复跳过"
		case j.State == catalog.RemoteUploadCompleted:
			status = "✅ 已保存"
		case j.State == catalog.RemoteUploadFailed:
			status = "❌ 保存失败"
		case j.State == catalog.RemoteUploadCanceled:
			status = "⏹ 已取消"
		}
		m.text += fmt.Sprintf("\n\n<b>%d. %s</b>\n%s", n, status, importMessageTitle(j))
		if j.State == catalog.RemoteUploadFailed && j.ErrorMessage != "" {
			m.text += "\n" + failureReason(j, 90)
		}
		if target := videoURL(j, site); target != "" {
			m.addRow(button{label: fmt.Sprintf("▶️ 打开第 %d 个视频", n), url: target})
		} else if b := s.jobControl(j, r.SenderID); b.data != "" {
			b.label = fmt.Sprintf("%d · %s", n, b.label)
			b.data = fmt.Sprintf("%s/%d/%s", kind, page, b.data)
			m.addRow(b)
		}
	}
	var nav []button
	if page > 0 {
		nav = append(nav, button{label: "上一页", data: fmt.Sprintf("%s/%d", kind, page-1)})
	}
	nav = append(nav, button{label: "🔄 刷新", data: fmt.Sprintf("%s/%d", kind, page)})
	if len(jobs) > taskPageSize {
		nav = append(nav, button{label: "下一页", data: fmt.Sprintf("%s/%d", kind, page+1)})
	}
	m.addRow(nav...)
	if group != nil {
		m.addRow(button{label: "返回媒体组", data: "summary"})
	} else {
		m.addRow(homeButton, statusButton)
	}
	return m, nil
}

func (s *Service) commandMessage(ctx context.Context, r catalog.TelegramReceipt) (botMessage, error) {
	switch r.Response {
	case responseStatus:
		return s.statusMessage(ctx, time.Now())
	case responseTasks:
		return s.taskPage(ctx, r, 0, nil)
	}
	return renderReceiptMessage(r, s.externalLinksEnabled(), s.settings().SiteBaseURL), nil
}

func (s *Service) handleCallback(ctx context.Context, c transport, q buttonQuery) {
	actionCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	msg, answer := s.buttonAction(actionCtx, q)
	if msg.text != "" && s.Allowed(q.SenderID) {
		reply := catalog.TelegramReceipt{BotID: s.BotID(), ChatID: q.SenderID, ReplyID: q.ReplyID}
		if _, err := c.Send(actionCtx, reply, msg); err != nil && answer == "" {
			answer = "暂时无法刷新，请重新发送命令。"
		}
	}
	// A failed edit or expired query must not replay a successful task action.
	ackCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	_ = c.AnswerCallback(ackCtx, q.ID, answer)
}

func (s *Service) buttonAction(ctx context.Context, q buttonQuery) (botMessage, string) {
	var empty botMessage
	if !s.Allowed(q.SenderID) {
		return empty, "请先联系管理员开通权限。"
	}
	if len(q.Data) == 0 || len(q.Data) > 64 {
		return empty, staleButton
	}
	r, err := s.cat.TelegramReceiptByReply(ctx, s.BotID(), q.SenderID, q.ReplyID)
	if err != nil {
		return empty, staleButton
	}
	kind, rest, _ := strings.Cut(q.Data, "/")
	if r.JobID != "" {
		j, err := s.cat.GetRemoteUploadJob(ctx, r.JobID)
		if err != nil {
			return empty, staleButton
		}
		return empty, s.applyJobControl(ctx, r.SenderID, j, q.Data)
	}

	var group []*catalog.RemoteUploadJob
	if len(r.JobIDs) > 0 {
		var terminal bool
		group, terminal, err = s.groupJobs(ctx, r)
		if err != nil || !terminal {
			return empty, staleButton
		}
		if q.Data == "summary" {
			return s.groupSummary(r, group, true), ""
		}
		if b, failed := s.groupRetry(group, r.SenderID); b.data == q.Data {
			count := 0
			for _, j := range failed {
				if s.Allowed(r.SenderID) && s.retryJob(ctx, j) == nil {
					count++
				}
			}
			if count == 0 {
				return empty, staleButton
			}
			s.wakeImportWorker()
			s.wakeNotify()
			return empty, fmt.Sprintf("已重新排队 %d/%d 项。", count, len(failed))
		}
		if kind != "group" {
			return empty, staleButton
		}
	} else {
		switch r.Response {
		case responseStart, responseHelp, responseStatus, responseTasks:
		default:
			return empty, staleButton
		}
		switch q.Data {
		case responseStart, responseHelp, responseStatus:
			r.Response = q.Data
			msg, err := s.commandMessage(ctx, r)
			if err != nil {
				return empty, "暂时无法读取，请稍后再试。"
			}
			return msg, ""
		}
		if kind != responseTasks {
			return empty, staleButton
		}
	}

	return s.pageAction(ctx, r, rest, group)
}

func (s *Service) pageAction(ctx context.Context, r catalog.TelegramReceipt, rest string, group []*catalog.RemoteUploadJob) (botMessage, string) {
	var empty botMessage
	pageText, control, hasControl := strings.Cut(rest, "/")
	page := 0
	if pageText != "" {
		n, err := strconv.ParseUint(pageText, 10, 24)
		if err != nil {
			return empty, staleButton
		}
		page = int(n)
	}
	var answer string
	if hasControl {
		jobs, err := s.pageJobs(ctx, r, page, group)
		if err != nil || control == "" {
			return empty, staleButton
		}
		for _, j := range jobs[:min(taskPageSize, len(jobs))] {
			if s.jobControl(j, r.SenderID).data == control {
				answer = s.applyJobControl(ctx, r.SenderID, j, control)
				break
			}
		}
		if answer == "" {
			return empty, staleButton
		}
		if group != nil {
			return empty, answer
		}
	}
	msg, err := s.taskPage(ctx, r, page, group)
	if err != nil {
		return empty, "暂时无法读取，请稍后再试。"
	}
	return msg, answer
}

func (s *Service) applyJobControl(ctx context.Context, senderID int64, j *catalog.RemoteUploadJob, control string) string {
	if control == "" || s.jobControl(j, senderID).data != control {
		return staleButton
	}
	if j.CanCancel() {
		if _, err := s.cancelImport(ctx, j.ID); err != nil {
			return "任务状态已变化，请刷新后查看。"
		}
		s.wakeNotify()
		return "已提交取消请求。"
	}
	if err := s.retryJob(ctx, j); err != nil {
		return "无法重试，请刷新任务或重新发送。"
	}
	s.wakeImportWorker()
	s.wakeNotify()
	return "已重新加入队列。"
}
