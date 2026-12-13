package telegram

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestNotificationsEditAndSkipUnchangedContent(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	if err := s.accept(ctx, videoUpdate(1, 42)); err != nil {
		t.Fatal(err)
	}
	receipts, _ := cat.PendingTelegramReceipts(ctx, 123)
	r := receipts[0]
	calls := 0
	c := &fakeTransport{send: func(ctx context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
		calls++
		if calls == 1 && r.ReplyID != 0 {
			t.Error("initial message edited")
		}
		if calls == 2 && r.ReplyID != 55 {
			t.Error("progress did not edit initial reply")
		}
		if calls == 2 && !strings.Contains(m.text, "速度：1.0 MiB/s") {
			t.Error("progress did not include the measured download speed")
		}
		assertValidMessage(t, m.text)
		return 55, nil
	}}
	s.notifyOne(ctx, c, r)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		receipts, _ = cat.PendingTelegramReceipts(ctx, 123)
		if len(receipts) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(receipts) == 0 {
		t.Fatal("active receipt lost")
	}
	r = receipts[0]
	s.notifyOne(ctx, c, r)
	if calls != 1 {
		t.Fatal("unchanged notification resent")
	}
	if err := cat.TransitionRemoteUploadJob(ctx, r.JobID, catalog.RemoteUploadQueued, catalog.RemoteUploadDownloading); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpdateRemoteUploadProgress(ctx, r.JobID, 1<<20, 1<<30); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-2 * time.Second)
	s.downloadProgress.start(r.JobID, started)
	s.downloadProgress.update(r.JobID, 1<<20, started.Add(time.Second))
	s.notifyOne(ctx, c, r)
	if calls != 2 {
		t.Fatal("progress was not edited")
	}
}
func TestDeletedNotificationResendsWithoutChangingJob(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	_ = s.accept(ctx, videoUpdate(1, 42))
	receipts, _ := cat.PendingTelegramReceipts(ctx, 123)
	r := receipts[0]
	r.ReplyID = 88
	calls := 0
	c := &fakeTransport{send: func(ctx context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
		calls++
		if calls == 1 {
			return 0, &APIError{Code: 400}
		}
		if r.ReplyID != 0 || r.MessageID != 1 {
			t.Error("resend lost reply context")
		}
		return 55, nil
	}}
	s.notifyOne(ctx, c, r)
	job, _ := cat.GetRemoteUploadJob(ctx, r.JobID)
	if calls != 2 || job.State != catalog.RemoteUploadQueued {
		t.Fatalf("calls=%d job=%+v", calls, job)
	}
}
func TestNotificationFailureDoesNotChangeImport(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	_ = s.accept(ctx, videoUpdate(1, 42))
	receipts, _ := cat.PendingTelegramReceipts(ctx, 123)
	s.notifyOne(ctx, &fakeTransport{send: func(context.Context, catalog.TelegramReceipt, botMessage) (int64, error) {
		return 0, &APIError{Code: 429, RetryAfter: time.Minute}
	}}, receipts[0])
	jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 30)
	if len(jobs) != 1 || jobs[0].State != catalog.RemoteUploadQueued {
		t.Fatal("notification changed import")
	}
}
func TestImportProgressReflectsMeasuredStage(t *testing.T) {
	for _, tc := range []struct{ state, stage, want string }{
		{"downloading", "telegram_download", "正在从 Telegram 下载"}, {"validating", "", "正在校验"}, {"saving", "", "正在保存到媒体库"}, {"queued", "retry_wait", "等待重试"},
	} {
		got := importProgressText(&catalog.RemoteUploadJob{State: tc.state, Stage: tc.stage})
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s", tc.state, got)
		}
	}
}

func TestForwardedMediaGroupEditsOneReplyForProgressFailureAndRetry(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	for _, u := range []update{albumPhoto(1, "共同说明"), albumVideo(2, ""), albumVideo(3, "")} {
		if err := s.accept(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	flushTestAlbum(t, s)
	receipts, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 1 || len(receipts[0].JobIDs) != 2 {
		t.Fatalf("missing shared album receipt: %+v %v", receipts, err)
	}
	r := receipts[0]
	calls := 0
	transport := &fakeTransport{send: func(ctx context.Context, receipt catalog.TelegramReceipt, message botMessage) (int64, error) {
		calls++
		if receipt.MessageID != 2 || (calls == 1 && receipt.ReplyID != 0) || (calls > 1 && receipt.ReplyID != 55) {
			t.Fatalf("album notification used another reply: %+v", receipt)
		}
		assertValidMessage(t, message.text)
		if !strings.Contains(message.text, "已保存：0 / 2") {
			t.Fatalf("notification lost the group count: %s", message.text)
		}
		if calls == 2 && (!strings.Contains(message.text, "正在从 Telegram 下载视频") || !strings.Contains(message.text, "40%")) {
			t.Fatalf("shared reply lost video progress: %s", message.text)
		}
		if calls == 3 && (!strings.Contains(message.text, "失败：2") || !strings.Contains(message.text, "媒体组处理完成")) {
			t.Fatalf("shared reply lost final failures: %s", message.text)
		}
		if calls == 4 && (!strings.Contains(message.text, "失败：1") || !strings.Contains(message.text, "正在保存媒体组")) {
			t.Fatalf("retry did not resume the group reply: %s", message.text)
		}
		return 55, nil
	}}
	s.notifyOne(ctx, transport, r)
	r.ReplyID = 55
	if err := cat.TransitionRemoteUploadJob(ctx, r.JobIDs[0], catalog.RemoteUploadQueued, catalog.RemoteUploadDownloading); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpdateRemoteUploadProgress(ctx, r.JobIDs[0], 2, 5); err != nil {
		t.Fatal(err)
	}
	s.notifyOne(ctx, transport, r)
	for _, id := range r.JobIDs {
		if err := cat.FailRemoteUploadJob(ctx, id, "下载失败"); err != nil {
			t.Fatal(err)
		}
	}
	s.notifyOne(ctx, transport, r)
	if err := cat.RetryTelegramImport(ctx, r.JobIDs[1], 123); err != nil {
		t.Fatal(err)
	}
	receipts, err = cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 1 || receipts[0].ReplyID != 55 {
		t.Fatalf("retry lost the persisted group reply: %+v %v", receipts, err)
	}
	s.notifyOne(ctx, transport, receipts[0])
	if calls != 4 {
		t.Fatalf("unexpected album notifications: %d", calls)
	}
}

func TestTaskButtonsCheckReceiptOwnerAndLiveState(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	s.cfg.AllowedUserIDs = []int64{42, 99}
	s.cancelImport = cat.CancelRemoteUploadJob
	for i, uid := range []int64{42, 99} {
		if err := s.accept(ctx, videoUpdate(int64(i+1), uid)); err != nil {
			t.Fatal(err)
		}
	}
	receipts, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 2 || receipts[0].JobID != receipts[1].JobID {
		t.Fatal("missing shared task", err)
	}
	jobID := receipts[0].JobID
	messages := map[int64]botMessage{}
	answers := 0
	c := &fakeTransport{
		send: func(_ context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
			messages[r.SenderID] = m
			return r.SenderID + 100, nil
		},
		answer: func(id int64, text string) { answers++ },
	}
	for _, r := range receipts {
		s.notifyOne(ctx, c, r)
	}
	if len(messages[99].rows) != 0 {
		t.Fatal("forwarding a shared task gave another user control")
	}
	data := messages[42].rows[0][0].data
	check := func(user, reply int64, action, state string) {
		t.Helper()
		before := answers
		s.handleCallback(ctx, c, buttonQuery{ID: 1, SenderID: user, ReplyID: reply, Data: action})
		job, err := cat.GetRemoteUploadJob(ctx, jobID)
		if err != nil || job.State != state || answers != before+1 {
			t.Fatalf("callback %s: got %v, %v, answers=%d", action, job, err, answers)
		}
	}
	check(99, 142, data, catalog.RemoteUploadQueued)
	check(99, 199, data, catalog.RemoteUploadQueued)
	s.cfg.AllowedUserIDs = []int64{99}
	check(42, 142, data, catalog.RemoteUploadQueued)
	s.cfg.AllowedUserIDs = []int64{42}
	check(42, 142, data, catalog.RemoteUploadCanceled)
	check(42, 142, data, catalog.RemoteUploadCanceled)
	pending, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil {
		t.Fatal(err)
	}
	var ownerReceipt catalog.TelegramReceipt
	for _, r := range pending {
		if r.SenderID == 42 {
			ownerReceipt = r
		}
	}
	if ownerReceipt.ReplyID != 142 {
		t.Fatalf("cancel did not immediately schedule receipt refresh: %+v", pending)
	}
	s.notifyOne(ctx, c, ownerReceipt)
	retry := messages[42].rows[0][0].data
	check(42, 142, retry, catalog.RemoteUploadQueued)
	check(42, 142, retry, catalog.RemoteUploadQueued)
}

func TestGroupButtonsRetryOnlyFailedItems(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	for _, u := range []update{albumVideo(1, "a"), albumVideo(2, "b"), albumVideo(3, "c")} {
		if err := s.accept(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	flushTestAlbum(t, s)
	rs, err := cat.PendingTelegramReceipts(ctx, s.BotID())
	if err != nil || len(rs) != 1 || len(rs[0].JobIDs) != 3 {
		t.Fatalf("receipts: %+v %v", rs, err)
	}
	r := rs[0]
	for _, id := range r.JobIDs[:2] {
		if err := cat.FailRemoteUploadJob(ctx, id, "network <error>"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cat.CancelRemoteUploadJob(ctx, r.JobIDs[2]); err != nil {
		t.Fatal(err)
	}
	var msg botMessage
	s.notifyOne(ctx, &fakeTransport{send: func(_ context.Context, _ catalog.TelegramReceipt, m botMessage) (int64, error) {
		msg = m
		return 55, nil
	}}, r)
	assertValidMessage(t, msg.text)
	q := buttonQuery{SenderID: r.SenderID, ReplyID: 55, Data: "group"}
	details, _ := s.buttonAction(ctx, q)
	if !strings.Contains(assertValidMessage(t, details.text), "network <error>") {
		t.Fatal("failure details lost")
	}
	q.Data = msg.rows[0][0].data
	s.buttonAction(ctx, q)
	s.buttonAction(ctx, q)
	for i, id := range r.JobIDs {
		j, err := cat.GetRemoteUploadJob(ctx, id)
		if err != nil || (i < 2 && j.State != catalog.RemoteUploadQueued) || (i == 2 && j.State != catalog.RemoteUploadCanceled) {
			t.Fatalf("unexpected state %d: %+v, %v", i, j, err)
		}
	}
}
