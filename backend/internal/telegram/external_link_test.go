package telegram

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/tg"

	"github.com/nianzhibai/91/backend/internal/catalog"
)

func TestTelegramExternalLinkRoutingAndRendering(t *testing.T) {
	ctx := context.Background()
	s, cat := testService(t)
	enabled := false
	s.ytdlpEnabled = func() bool { return enabled }

	// Disabled: plain URLs and /dl both explain that external imports are unavailable.
	u1 := videoUpdate(100, 42)
	u1.Message.Video = nil
	u1.Message.Text = "https://youtu.be/dQw4w9WgXcQ"
	if err := s.accept(ctx, u1); err != nil {
		t.Fatal(err)
	}
	u2 := videoUpdate(101, 42)
	u2.Message.Video = nil
	u2.Message.Text = "/dl https://youtu.be/dQw4w9WgXcQ"
	if err := s.accept(ctx, u2); err != nil {
		t.Fatal(err)
	}
	jobs, err := cat.ListImportJobs(ctx, catalog.ImportSourceYTDLP, "", 0, 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("disabled ytdlp queued jobs: %+v err=%v", jobs, err)
	}
	receipts, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("unexpected receipts: %+v err=%v", receipts, err)
	}
	if receipts[0].Response != responseLinksDisabled || receipts[1].Response != responseLinksDisabled {
		t.Fatalf("unexpected disabled responses: %+v", receipts)
	}

	// Enabled: share copy with fxtwitter URL + /dl with custom title both queue yt-dlp jobs.
	enabled = true
	woke := 0
	s.SetWake(func() { woke++ })

	u3 := videoUpdate(102, 42)
	u3.Message.Video = nil
	u3.Message.Text = "快看这个视频 https://fxtwitter.com/user/status/42】"
	if err := s.accept(ctx, u3); err != nil {
		t.Fatal(err)
	}

	u4 := videoUpdate(103, 42)
	u4.Message.Video = nil
	u4.Message.Text = "/dl https://cn.pornhub.com/view_video.php?viewkey=ph42 自定义标题"
	if err := s.accept(ctx, u4); err != nil {
		t.Fatal(err)
	}

	if woke != 2 {
		t.Fatalf("wake count=%d want 2", woke)
	}
	jobs, err = cat.ListImportJobs(ctx, catalog.ImportSourceYTDLP, "", 0, 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("queued yt-dlp jobs=%+v err=%v", jobs, err)
	}
	// Latest first: u4 then u3.
	if jobs[0].SourceLabel != "Pornhub" || jobs[0].RequestedTitle != "自定义标题" {
		t.Fatalf("unexpected /dl job: %+v", jobs[0])
	}
	src3, err := catalog.DecodeYTDLPSource(jobs[1])
	if err != nil || src3.URL != "https://x.com/user/status/42" || jobs[1].SourceLabel != "X" {
		t.Fatalf("fxtwitter link not normalized: job=%+v src=%+v err=%v", jobs[1], src3, err)
	}

	// Verify yt-dlp stage rendering & speed wiring.
	s.externalSpeed = func(string, time.Time) int64 { return 2 << 20 }
	for _, tc := range []struct {
		state, stage, want string
	}{
		{catalog.RemoteUploadQueued, "ytdlp_queued", "已加入解析队列"},
		{catalog.RemoteUploadDownloading, "ytdlp_extracting", "正在解析视频链接"},
		{catalog.RemoteUploadDownloading, "ytdlp_downloading", "正在下载外部视频"},
		{catalog.RemoteUploadDownloading, "ytdlp_remuxing", "正在处理视频"},
	} {
		j := &catalog.RemoteUploadJob{
			ID: "ytdlp-x", SourceKind: catalog.ImportSourceYTDLP, SourceLabel: "YouTube",
			State: tc.state, Stage: tc.stage, BytesDownloaded: 5 << 20, TotalBytes: 10 << 20,
		}
		msg := renderImportMessage(j, "https://example.com", s.jobSpeed(j, time.Now()))
		plain := assertValidMessage(t, msg.text)
		if !strings.Contains(plain, tc.want) {
			t.Fatalf("stage %s missing %q: %s", tc.stage, tc.want, plain)
		}
	}
}

func TestExtractMessageEntityURLsWithUTF16Offsets(t *testing.T) {
	// Prefix contains non-BMP emoji (2 UTF-16 code units) + CJK characters.
	prefix := "🎬精彩视频 "
	link := "https://www.youtube.com/watch?v=abc"
	text := prefix + link + " 结束"
	offset := len(utf16.Encode([]rune(prefix)))
	length := len(utf16.Encode([]rune(link)))
	urls := extractMessageEntityURLs(text, []tg.MessageEntityClass{
		&tg.MessageEntityURL{Offset: offset, Length: length},
		&tg.MessageEntityTextURL{Offset: 0, Length: 2, URL: "https://x.com/u/status/1"},
	})
	if len(urls) != 2 || urls[0] != link || urls[1] != "https://x.com/u/status/1" {
		t.Fatalf("UTF-16 URL extraction mismatch: %v", urls)
	}
}

func TestMultipleLinksNotifyWithoutImportingOrEchoingTheRest(t *testing.T) {
	s, cat := testService(t)
	ctx := context.Background()
	s.ytdlpEnabled = func() bool { return true }
	u := videoUpdate(11, 42)
	u.Message.Video = nil
	u.Message.Text = "/dl https://example.com/one https://example.com/one?token=SECRET 标题"
	if err := s.accept(ctx, u); err != nil {
		t.Fatal(err)
	}
	jobs, err := cat.ListTelegramTasks(ctx, 123, 42, 0, 10)
	if err != nil || len(jobs) != 1 || jobs[0].RequestedTitle != "标题" {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	src, err := catalog.DecodeYTDLPSource(jobs[0])
	if err != nil || src.URL != "https://example.com/one" {
		t.Fatal("unexpected external source", err)
	}
	rs, err := cat.PendingTelegramReceipts(ctx, 123)
	if err != nil || len(rs) != 1 || rs[0].Response != catalog.TelegramResponseFirstLink {
		t.Fatalf("missing first-link notice: %v %v", rs, err)
	}
}
