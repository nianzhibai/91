package telegram

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
)

func (s *Service) notify(ctx context.Context) {
	for ctx.Err() == nil {
		s.mu.RLock()
		c, botID := s.client, s.botID
		s.mu.RUnlock()
		// Restore and setup errors must not trigger notifications to old chats.
		if c != nil && s.Available() {
			receipts, err := s.cat.PendingTelegramReceipts(ctx, botID)
			if err == nil {
				for _, r := range receipts {
					if ctx.Err() != nil {
						return
					}
					s.notifyOne(ctx, c, r)
					if !wait(ctx, time.Second) {
						return
					}
				}
			}
		}
		t := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-s.notifyWake:
			t.Stop()
		}
	}
}
func (s *Service) jobSpeed(j *catalog.RemoteUploadJob, now time.Time) int64 {
	if j != nil && j.SourceKind == catalog.ImportSourceYTDLP {
		s.mu.RLock()
		fn := s.externalSpeed
		s.mu.RUnlock()
		if fn != nil {
			return fn(j.ID, now)
		}
		return -1
	}
	if j == nil {
		return -1
	}
	return s.downloadProgress.speed(j.ID, now)
}

func (s *Service) notifyOne(ctx context.Context, c transport, r catalog.TelegramReceipt) {
	var message botMessage
	state := "replied"
	if len(r.JobIDs) > 0 {
		jobs, terminal, err := s.groupJobs(ctx, r)
		if err != nil {
			return
		}
		message = s.groupSummary(r, jobs, terminal)
		state = "group:terminal"
		if !terminal {
			state = ""
		}
	} else if r.JobID != "" {
		j, err := s.cat.GetRemoteUploadJob(ctx, r.JobID)
		if err != nil {
			return
		}
		message = renderImportMessage(j, s.settings().SiteBaseURL, s.jobSpeed(j, time.Now()))
		if slices.Contains(r.DuplicateJobIDs, j.ID) {
			message = renderDuplicateImportMessage(j, s.settings().SiteBaseURL)
		}
		if j.State == catalog.RemoteUploadQueued && j.Stage != "retry_wait" && !j.CancelRequested {
			if n, err := s.cat.TelegramQueueAhead(ctx, j); err == nil && n > 0 {
				message.text += fmt.Sprintf("\n同类任务中，前面还有 %d 个", n)
			}
		}
		if b := s.jobControl(j, r.SenderID); b.data != "" {
			message.addRow(b)
		}
		state = j.State
		if !j.Terminal() {
			state = ""
		}
	} else {
		if !s.Allowed(r.SenderID) && r.Response != responseUserID {
			r.Response = responseNeedsAccess
		}
		var err error
		message, err = s.commandMessage(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			applog.Warn(ctx, "读取 Telegram 任务信息失败", err, "component", applog.ComponentTelegram, "stage", r.Response)
			message = botMessage{text: "⚠️ 暂时无法读取任务，请稍后重试 /tasks。"}
			if r.Response == responseStatus {
				message.text = "⚠️ 暂时无法读取保存统计，请稍后重试 /status。"
			}
		}
	}
	if r.Response == catalog.TelegramResponseFirstLink {
		message.text += "\n\n本次只处理第一个链接。其余链接请分开发送。"
	}
	if state == "" {
		// Keep unchanged progress idempotent, including its available actions.
		digest := sha256.New()
		fmt.Fprint(digest, message.text, message.rows)
		state = fmt.Sprintf("progress:%x", digest.Sum(nil))
	}
	if r.Delivered == state {
		// Move unchanged tasks behind other eligible receipts as well.
		_ = s.cat.SaveTelegramNotification(ctx, r, r.ReplyID, state, 0)
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	replyID, err := c.Send(sendCtx, r, message)
	var apiErr *APIError
	if err != nil && r.ReplyID != 0 && errors.As(err, &apiErr) && apiErr.Code == 400 {
		r.ReplyID = 0
		replyID, err = c.Send(sendCtx, r, message)
	}
	if err != nil {
		delay := time.Duration(1<<min(r.Attempts, 8)) * 10 * time.Second
		if errors.As(err, &apiErr) && apiErr.RetryAfter > delay {
			delay = apiErr.RetryAfter
		}
		_ = s.cat.SaveTelegramNotification(ctx, r, 0, "", delay)
		return
	}
	if replyID == 0 {
		replyID = r.ReplyID
	}
	_ = s.cat.SaveTelegramNotification(ctx, r, replyID, state, 0)
}
