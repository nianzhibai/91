package telegram

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/bin"
	mt "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
)

func TestServiceRegistersCommandsWithoutBlockingReception(t *testing.T) {
	s, cat := testService(t)
	s.client = nil
	s.setState("connecting", nil)
	started, accepted := make(chan struct{}), make(chan struct{})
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
				must(t, ready(user{ID: 123, Username: "test_bot"}))
				<-started
				must(t, handle(ctx, []update{videoUpdate(1, 42)}))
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
		must(t, s.Shutdown(ctx))
	}()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("command registration blocked reception")
	}
	if jobs, err := cat.ListImportJobs(context.Background(), "telegram", "", 0, 10); err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
}

func TestPrivateCommandAccessAndCallbackRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	for _, tc := range []struct {
		cmd, chat  string
		uid        int64
		wantIgnore bool
	}{{"/id", "private", 99, false}, {"/status", "group", 42, true}, {"", "private", 99, true}} {
		u := videoUpdate(1, tc.uid)
		u.Message.Video, u.Message.Text, u.Message.Chat.Type = nil, tc.cmd, tc.chat
		in, err := s.prepareImport(ctx, u)
		must(t, err)
		if (in.Receipt.Response == "__ignore__") != tc.wantIgnore || in.Source != nil {
			t.Fatalf("access %+v -> %+v", tc, in.Receipt)
		}
	}

	state, err := openRuntimeState(filepath.Join(t.TempDir(), "state.json"), func() {})
	must(t, err)
	var data []byte
	var edited, answered bool
	c := &mtprotoClient{state: state, api: tg.NewClient(mt.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		switch req := in.(type) {
		case *tg.MessagesSendMessageRequest:
			data = req.ReplyMarkup.(*tg.ReplyInlineMarkup).Rows[0].Buttons[0].Type.(*tg.InlineButtonTypeCallback).Data
			out.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: 55}
		case *tg.MessagesEditMessageRequest:
			edited = req.ID == 55 && req.Peer.(*tg.InputPeerUser).UserID == 42
			out.(*tg.UpdatesBox).Updates = &tg.Updates{}
		case *tg.MessagesSetBotCallbackAnswerRequest:
			answered = req.QueryID == 789
			out.(*tg.BoolBox).Bool = &tg.BoolTrue{}
		}
		return nil
	}))}
	u := videoUpdate(7, 42)
	u.Message.Video, u.Message.Text = nil, "/start"
	must(t, s.accept(ctx, u))
	rs, _ := cat.PendingTelegramReceipts(ctx, 123)
	s.notifyOne(ctx, c, rs[0])
	batch, err := c.normalize(ctx, &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateBotCallbackQuery{UserID: 42, Peer: &tg.PeerUser{UserID: 42}, MsgID: 55, QueryID: 789, Data: data},
		&tg.UpdateBotCallbackQuery{UserID: 99, Peer: &tg.PeerUser{UserID: 42}, MsgID: 55, Data: data},
		&tg.UpdateBotCallbackQuery{UserID: 42, Peer: &tg.PeerChat{ChatID: 42}, MsgID: 55, Data: data},
	}})
	if err != nil || len(batch) != 1 || batch[0].Callback == nil {
		t.Fatalf("callback filter=%v err=%v", batch, err)
	}
	s.handleCallback(ctx, c, *batch[0].Callback)
	if !edited || !answered {
		t.Fatalf("edited=%v answered=%v", edited, answered)
	}
}

func TestMyTasksPaginatesAndControlsOnlyOwnedExternalJobs(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	s.cfg.AllowedUserIDs, s.ytdlpEnabled, s.cancelImport = []int64{42, 99}, func() bool { return true }, cat.CancelRemoteUploadJob
	send := func(id, uid int64, text string) {
		u := videoUpdate(id, uid)
		u.Message.Video, u.Message.Text = nil, text
		must(t, s.accept(ctx, u))
	}
	send(1, 42, "/tasks")
	rs, _ := cat.PendingTelegramReceipts(ctx, s.BotID())
	for i := 1; i <= taskPageSize+1; i++ {
		send(int64(i+1), 42, fmt.Sprintf("/dl https://example.com/v%d 名称%d", i, i))
	}
	send(50, 99, "/dl https://example.com/private SECRET")
	var msg botMessage
	c := &fakeTransport{send: func(_ context.Context, _ catalog.TelegramReceipt, m botMessage) (int64, error) {
		msg = m
		return 55, nil
	}}
	s.notifyOne(ctx, c, rs[0])
	if strings.Contains(msg.text, "SECRET") || strings.Contains(msg.text, "名称1") || !strings.Contains(msg.text, "名称6") {
		t.Fatalf("page 0 = %s", msg.text)
	}
	q := buttonQuery{ID: 1, SenderID: 42, ReplyID: 55, Data: "tasks/1"}
	s.handleCallback(ctx, c, q)
	if !strings.Contains(msg.text, "名称1") || strings.Contains(msg.text, "名称6") {
		t.Fatalf("page 1 = %s", msg.text)
	}
	for _, want := range []string{catalog.RemoteUploadCanceled, catalog.RemoteUploadQueued} {
		q.Data = msg.rows[0][0].data
		s.handleCallback(ctx, c, q)
		if jobs, err := cat.ListTelegramTasks(ctx, 123, 42, taskPageSize, 1); err != nil || len(jobs) != 1 || jobs[0].State != want {
			t.Fatalf("control %s: jobs=%+v err=%v", q.Data, jobs, err)
		}
	}
}

func TestTaskButtonsEnforceOwnerAndAllowlist(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	s.cfg.AllowedUserIDs, s.cancelImport = []int64{42, 99}, cat.CancelRemoteUploadJob
	must(t, s.accept(ctx, videoUpdate(1, 42)))
	must(t, s.accept(ctx, videoUpdate(2, 99)))
	rs, _ := cat.PendingTelegramReceipts(ctx, 123)
	jobID, msgs, answers := rs[0].JobID, map[int64]botMessage{}, 0
	c := &fakeTransport{
		send: func(_ context.Context, r catalog.TelegramReceipt, m botMessage) (int64, error) {
			msgs[r.SenderID] = m
			return r.SenderID + 100, nil
		},
		answer: func(int64, string) { answers++ },
	}
	for _, r := range rs {
		s.notifyOne(ctx, c, r)
	}
	if len(msgs[99].rows) != 0 {
		t.Fatal("non-owner received task buttons")
	}
	check := func(uid, reply int64, action, want string) {
		t.Helper()
		before := answers
		s.handleCallback(ctx, c, buttonQuery{ID: 1, SenderID: uid, ReplyID: reply, Data: action})
		if j, err := cat.GetRemoteUploadJob(ctx, jobID); err != nil || j.State != want || answers != before+1 {
			t.Fatalf("action %s: job=%+v err=%v", action, j, err)
		}
	}
	data := msgs[42].rows[0][0].data
	check(99, 142, data, catalog.RemoteUploadQueued)
	s.cfg.AllowedUserIDs = []int64{99}
	check(42, 142, data, catalog.RemoteUploadQueued)
	s.cfg.AllowedUserIDs = []int64{42}
	check(42, 142, data, catalog.RemoteUploadCanceled)
	pending, _ := cat.PendingTelegramReceipts(ctx, 123)
	for _, r := range pending {
		if r.SenderID == 42 {
			s.notifyOne(ctx, c, r)
		}
	}
	check(42, 142, msgs[42].rows[0][0].data, catalog.RemoteUploadQueued)
}

func TestGroupButtonsRetryOnlyFailedItems(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	for _, u := range []update{albumVideo(1, "a"), albumVideo(2, "b"), albumVideo(3, "c")} {
		must(t, s.accept(ctx, u))
	}
	flushTestAlbum(t, s)
	rs, _ := cat.PendingTelegramReceipts(ctx, s.BotID())
	r := rs[0]
	must(t, cat.FailRemoteUploadJob(ctx, r.JobIDs[0], "net <err>"))
	must(t, cat.FailRemoteUploadJob(ctx, r.JobIDs[1], "net <err>"))
	_, err := cat.CancelRemoteUploadJob(ctx, r.JobIDs[2])
	must(t, err)
	var msg botMessage
	s.notifyOne(ctx, &fakeTransport{send: func(_ context.Context, _ catalog.TelegramReceipt, m botMessage) (int64, error) {
		msg = m
		return 55, nil
	}}, r)
	q := buttonQuery{SenderID: r.SenderID, ReplyID: 55, Data: msg.rows[0][0].data}
	s.buttonAction(ctx, q)
	s.buttonAction(ctx, q)
	for i, id := range r.JobIDs {
		j, err := cat.GetRemoteUploadJob(ctx, id)
		if err != nil || (i < 2 && j.State != catalog.RemoteUploadQueued) || (i == 2 && j.State != catalog.RemoteUploadCanceled) {
			t.Fatalf("item %d = %+v err=%v", i, j, err)
		}
	}
}

func TestExternalLinkRoutingAndUTF16EntityExtraction(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	enabled, woke := false, 0
	s.ytdlpEnabled = func() bool { return enabled }
	s.SetWake(func() { woke++ })
	send := func(id int64, text string) {
		u := videoUpdate(id, 42)
		u.Message.Video, u.Message.Text = nil, text
		must(t, s.accept(ctx, u))
	}
	send(100, "https://youtu.be/dQw4w9WgXcQ")
	if jobs, _ := cat.ListImportJobs(ctx, catalog.ImportSourceYTDLP, "", 0, 10); len(jobs) != 0 {
		t.Fatal("disabled ytdlp queued job")
	}
	enabled = true
	send(102, "快看 https://fxtwitter.com/user/status/42】")
	send(104, "/dl https://example.com/one https://example.com/one?token=SECRET 自定义标题")
	jobs, err := cat.ListImportJobs(ctx, catalog.ImportSourceYTDLP, "", 0, 10)
	if err != nil || len(jobs) != 2 || woke != 2 {
		t.Fatalf("jobs=%+v woke=%d err=%v", jobs, woke, err)
	}
	if src, err := catalog.DecodeYTDLPSource(jobs[0]); err != nil || src.URL != "https://example.com/one" || jobs[0].RequestedTitle != "自定义标题" {
		t.Fatalf("multi-link = %+v %+v", jobs[0], src)
	}
	if src, err := catalog.DecodeYTDLPSource(jobs[1]); err != nil || src.URL != "https://x.com/user/status/42" || jobs[1].SourceLabel != "X" {
		t.Fatalf("fxtwitter = %+v %+v", jobs[1], src)
	}
	if rs, _ := cat.PendingTelegramReceipts(ctx, 123); rs[len(rs)-1].Response != catalog.TelegramResponseFirstLink {
		t.Fatalf("missing first-link notice: %+v", rs[len(rs)-1])
	}
	prefix, link := "🎬精彩视频 ", "https://www.youtube.com/watch?v=abc"
	urls := extractMessageEntityURLs(prefix+link+" 结束", []tg.MessageEntityClass{
		&tg.MessageEntityURL{Offset: len(utf16.Encode([]rune(prefix))), Length: len(utf16.Encode([]rune(link)))},
		&tg.MessageEntityTextURL{Offset: 0, Length: 2, URL: "https://x.com/u/status/1"},
	})
	if len(urls) != 2 || urls[0] != link || urls[1] != "https://x.com/u/status/1" {
		t.Fatalf("UTF-16 URLs = %v", urls)
	}
}

func TestParseMessageLinks(t *testing.T) {
	for _, tc := range []struct {
		text string
		want messageLink
	}{
		{"https://t.me/chayinb/26307?single", messageLink{Username: "chayinb", MessageID: 26307}},
		{" t.me/chayinb/26307\n", messageLink{Username: "chayinb", MessageID: 26307}},
		{"https://t.me/s/chayinb/26307?single&t=10#video", messageLink{Username: "chayinb", MessageID: 26307}},
		{"http://telegram.me/channel/123/456", messageLink{Username: "channel", MessageID: 456}},
		{"https://t.me/c/123456789/26307?single", messageLink{ChannelID: 123456789, MessageID: 26307}},
		{"https://t.me/c/123456789/100/26307", messageLink{ChannelID: 123456789, MessageID: 26307}},
	} {
		if got, ok := parseMessageLink(tc.text); !ok || got != tc.want {
			t.Errorf("%q -> %+v %v", tc.text, got, ok)
		}
	}
	for _, bad := range []string{
		"", "/help", "https://example.com/c/1", "https://t.me.evil.test/c/1", "https://t.me@evil.test/c/1",
		"https://user@t.me/c/1", "https://t.me:443/c/1", "https://t.me/c", "https://t.me/+invite",
		"https://t.me/c/0", "https://t.me/c/2147483648", "https://t.me/c/0/1", "https://t.me/c/1?comment=2",
		"https://t.me/c/1 https://t.me/c/2",
	} {
		if got, ok := parseMessageLink(bad); ok {
			t.Errorf("accepted invalid %q: %+v", bad, got)
		}
	}
}

func linkVideoMessage(id int, group int64) *tg.Message {
	return &tg.Message{ID: id, Date: 100, PeerID: &tg.PeerChannel{ChannelID: 777}, GroupedID: group, Media: &tg.MessageMediaDocument{Document: &tg.Document{
		ID: int64(id + 1000), DCID: 4, AccessHash: 88, FileReference: []byte("fresh"), Size: 5, MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}, &tg.DocumentAttributeFilename{FileName: fmt.Sprintf("clip-%d.mp4", id)}},
	}}}
}

func TestMTProtoResolvesLinkedChannelsAndRejectsUnavailable(t *testing.T) {
	ctx := context.Background()
	members := map[int]*tg.Message{99: linkVideoMessage(99, 33), 100: {ID: 100, Date: 100, GroupedID: 22, Message: "共同说明", Media: &tg.MessageMediaPhoto{}}}
	for id := 101; id <= 109; id++ {
		members[id] = linkVideoMessage(id, 22)
	}
	newAPI := func(mode string) *tg.Client {
		calls := 0
		return tg.NewClient(mt.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
			switch req := in.(type) {
			case *tg.ContactsResolveUsernameRequest:
				if mode == "missing" {
					return &tgerr.Error{Code: 400, Type: "USERNAME_NOT_OCCUPIED", Message: "SECRET"}
				}
				*out.(*tg.ContactsResolvedPeer) = tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 777}, Chats: []tg.ChatClass{&tg.Channel{ID: 777, AccessHash: 99, Min: mode == "min"}}}
			case *tg.ChannelsGetChannelsRequest:
				out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: 777, AccessHash: 99}}}
			case *tg.ChannelsGetMessagesRequest:
				calls++
				if mode == "min" {
					if req.Channel.(*tg.InputChannel).AccessHash != 0 {
						t.Fatal("min channel kept access hash")
					}
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: []tg.MessageClass{linkVideoMessage(7, 0)}}
					return nil
				}
				if mode == "album_lost" && calls > 1 {
					return &tgerr.Error{Code: 406, Type: "CHANNEL_PRIVATE", Message: "SECRET"}
				}
				if mode == "non_video" || mode == "album_lost" || mode == "doc_changed" {
					m := linkVideoMessage(req.ID[0].(*tg.InputMessageID).ID, 0)
					if mode == "non_video" {
						m.Media = &tg.MessageMediaPhoto{}
					} else if mode == "album_lost" {
						m.GroupedID = 22
					}
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: []tg.MessageClass{m}}
					return nil
				}
				var msgs []tg.MessageClass
				for i := len(req.ID) - 1; i >= 0; i-- {
					if m := members[req.ID[i].(*tg.InputMessageID).ID]; m != nil {
						msgs = append(msgs, m, m)
					}
				}
				out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: msgs}
			}
			return nil
		}))
	}

	for _, tc := range []struct {
		mode string
		link messageLink
		want int
	}{
		{"ok", messageLink{Username: "chayinb", MessageID: 105}, 10},
		{"ok", messageLink{ChannelID: 777, MessageID: 100}, 10},
		{"min", messageLink{Username: "chayinb", MessageID: 7}, 1},
	} {
		api := newAPI(tc.mode)
		msgs, err := (&mtprotoClient{api: api}).ResolveMediaLink(ctx, tc.link)
		if err != nil || len(msgs) != tc.want {
			t.Fatalf("%s resolved=%d err=%v", tc.mode, len(msgs), err)
		}
		if tc.mode == "ok" {
			ref, err := decodeDocument(msgs[1].Video.FileID)
			must(t, err)
			ref.FileReference = []byte("expired")
			if fresh, err := (&mtprotoClient{api: api}).refreshDocument(ctx, ref); err != nil || string(fresh.FileReference) != "fresh" {
				t.Fatalf("channel refresh=%+v err=%v", fresh, err)
			}
		}
	}
	for _, mode := range []string{"missing", "non_video", "album_lost", "doc_changed"} {
		c := &mtprotoClient{api: newAPI(mode)}
		var err error
		if mode == "doc_changed" {
			_, err = c.refreshDocument(ctx, documentReference{ID: 99, MessageID: 7, ChannelID: 777, ChannelHash: 99})
		} else if msgs, e := c.ResolveMediaLink(ctx, messageLink{Username: "chayinb", MessageID: 7}); len(msgs) > 0 {
			t.Fatalf("%s returned partial album", mode)
		} else {
			err = e
		}
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("%s err=%v", mode, err)
		}
	}
}

func linkUpdate(id, sender int64) update {
	u := videoUpdate(id, sender)
	u.Message.Video, u.Message.Caption, u.Message.Text = nil, "", "https://t.me/chayinb/26307?single"
	return u
}

func TestLinkedAlbumAdmissionDedupeAndGuards(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	s.client = &fakeTransport{resolve: func(context.Context, messageLink) ([]*message, error) {
		return []*message{albumPhoto(100, "整组标题\n说明").Message, albumVideo(101, "").Message, albumVideo(102, "").Message}, nil
	}}
	for _, id := range []int64{7, 7, 8} {
		must(t, s.accept(ctx, linkUpdate(id, 42)))
	}
	if jobs := albumJobs(t, cat); len(jobs) != 2 || jobs["unique-101"].RequestedTitle != "整组标题 说明 - 1" {
		t.Fatalf("linked album jobs=%+v", jobs)
	}
	if rs, err := cat.PendingTelegramReceipts(ctx, 123); err != nil || len(rs) != 2 || len(rs[0].JobIDs) != 2 {
		t.Fatalf("linked receipts=%+v err=%v", rs, err)
	}

	for _, mode := range []string{"unauthorized", "oversized", "unavailable", "canceled"} {
		s, cat := testService(t)
		cCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		calls := 0
		s.client = &fakeTransport{resolve: func(context.Context, messageLink) ([]*message, error) {
			calls++
			if mode == "unavailable" {
				return nil, messageLinkError(&tgerr.Error{Code: 406, Type: "CHANNEL_PRIVATE", Message: "SECRET"})
			}
			if mode == "canceled" {
				cancel()
				return nil, context.Canceled
			}
			a, b := albumVideo(100, "标题"), albumVideo(101, "")
			b.Message.Video.Size = s.cfg.MaxFileSizeBytes + 1
			return []*message{a.Message, b.Message}, nil
		}}
		u := linkUpdate(7, 42)
		if mode == "unauthorized" {
			u.Message.From.ID = 99
		}
		err := s.accept(cCtx, u)
		if (mode == "canceled") != errors.Is(err, context.Canceled) {
			t.Fatalf("%s err=%v", mode, err)
		}
		if jobs, _ := cat.ListImportJobs(ctx, "telegram", "", 0, 10); len(jobs) != 0 || (mode == "unauthorized" && calls != 0) {
			t.Fatalf("%s created jobs or resolved unauthorized link", mode)
		}
		if mode == "unavailable" {
			if rs, _ := cat.PendingTelegramReceipts(ctx, 123); len(rs) != 1 || strings.Contains(renderReceiptMessage(rs[0], false, "").text, "SECRET") {
				t.Fatalf("unavailable receipt=%+v", rs)
			}
		}
	}
}
