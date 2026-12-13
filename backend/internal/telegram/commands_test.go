package telegram

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
)

func TestServiceRegistersCommandsWithoutBlockingReception(t *testing.T) {
	s, cat := testService(t)
	s.client = nil
	s.setState("connecting", nil)
	started := make(chan struct{})
	accepted := make(chan struct{})
	s.SetWake(func() {
		select {
		case <-accepted:
		default:
			close(accepted)
		}
	})
	s.newTransport = func(config.Telegram, string) (transport, error) {
		return &fakeTransport{
			run: func(ctx context.Context, ready func(user) error, handle func(context.Context, []update) error, _ func(bool)) error {
				if err := ready(user{ID: 123, Username: "test_bot"}); err != nil {
					return err
				}
				select {
				case <-started:
				case <-ctx.Done():
					return ctx.Err()
				}
				if err := handle(ctx, []update{videoUpdate(1, 42)}); err != nil {
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			},
			commands: func(ctx context.Context) error { close(started); <-ctx.Done(); return ctx.Err() },
		}, nil
	}
	s.Start(context.Background())
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("menu synchronization blocked reception")
	}
	jobs, err := cat.ListImportJobs(context.Background(), "telegram", "", 0, 30)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
}

func TestMyTasksPaginatesAndControlsOnlyOwnedExternalJobs(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	s.cfg.AllowedUserIDs = []int64{42, 99}
	s.ytdlpEnabled = func() bool { return true }
	s.cancelImport = cat.CancelRemoteUploadJob
	send := func(id, user int64, text string) {
		t.Helper()
		u := videoUpdate(id, user)
		u.Message.Video = nil
		u.Message.Text = text
		if err := s.accept(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	send(1, 42, "/tasks")
	rs, err := cat.PendingTelegramReceipts(ctx, s.BotID())
	if err != nil || len(rs) != 1 {
		t.Fatal(err)
	}
	for i := 1; i <= taskPageSize+1; i++ {
		send(int64(i+1), 42, fmt.Sprintf("/dl https://example.com/v%d 名称%d", i, i))
	}
	send(50, 99, "/dl https://example.com/private SECRET")
	var msg botMessage
	c := &fakeTransport{send: func(_ context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
		msg = m
		return 55, nil
	}}
	s.notifyOne(ctx, c, rs[0])
	if strings.Contains(msg.text, "SECRET") || strings.Contains(msg.text, "名称1") || !strings.Contains(msg.text, "名称6") {
		t.Fatalf("incorrect page: %s", msg.text)
	}
	q := buttonQuery{ID: 1, SenderID: 42, ReplyID: 55, Data: "tasks/1"}
	s.handleCallback(ctx, c, q)
	if !strings.Contains(msg.text, "名称1") || strings.Contains(msg.text, "名称6") {
		t.Fatalf("pagination: %s", msg.text)
	}
	click := func(want string) {
		t.Helper()
		q.Data = msg.rows[0][0].data
		s.handleCallback(ctx, c, q)
		jobs, err := cat.ListTelegramTasks(ctx, 123, 42, taskPageSize, 1)
		if err != nil || len(jobs) != 1 || jobs[0].State != want {
			t.Fatalf("personal control %s: %+v %v", q.Data, jobs, err)
		}
	}
	click(catalog.RemoteUploadCanceled)
	click(catalog.RemoteUploadQueued)
}
