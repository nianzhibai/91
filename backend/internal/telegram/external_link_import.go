package telegram

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

type externalLink struct {
	url, title string
	multiple   bool
}

func parseExternalLinkMessage(m *message) (externalLink, bool) {
	text := strings.TrimSpace(m.Text)
	explicit := strings.HasPrefix(text, "/")
	if explicit {
		cmd := strings.Fields(text)[0]
		if strings.Split(cmd, "@")[0] != "/"+commandDownload {
			return externalLink{}, false
		}
		text = strings.TrimSpace(strings.TrimPrefix(text, cmd))
	}
	urls := ytdlp.ExternalURLs(text, m.URLs)
	if len(urls) == 0 {
		return externalLink{}, explicit
	}
	link := externalLink{url: urls[0], multiple: len(urls) > 1}
	if explicit {
		// Strip longer variants first so a shared URL prefix cannot leave
		// the next link's query string in the public title.
		slices.SortFunc(urls, func(a, b string) int { return len(b) - len(a) })
		for _, raw := range urls {
			text = strings.ReplaceAll(text, raw, "")
		}
		link.title = strings.TrimSpace(text)
	}
	return link, true
}

func (s *Service) externalLinksEnabled() bool {
	return s.ytdlpEnabled != nil && s.ytdlpEnabled()
}

func (s *Service) acceptExternalLink(ctx context.Context, u update, link externalLink) error {
	m := u.Message
	receipt := catalog.TelegramReceipt{
		BotID:     s.BotID(),
		UpdateID:  u.ID,
		ChatID:    m.Chat.ID,
		MessageID: m.ID,
		SenderID:  m.From.ID,
	}
	if !s.externalLinksEnabled() {
		receipt.Response = responseLinksDisabled
		return s.cat.AcceptTelegramUpdate(ctx, receipt, nil, "", "", s.settings().MaxPendingJobs)
	}
	if link.url == "" {
		receipt.Response = "请发送 /dl 视频链接 自定义标题，标题可以省略。示例：/dl https://youtu.be/xxxx 旅行日记"
		return s.cat.AcceptTelegramUpdate(ctx, receipt, nil, "", "", s.settings().MaxPendingJobs)
	}
	// Run pure in-memory URL normalization and literal IP/local-host SSRF checks
	// so accept() never blocks the MTProto update loop on DNS or network I/O.
	normalized, sourceLabel, err := ytdlp.ValidateTargetURL(ctx, link.url, true)
	if err != nil {
		receipt.Response = err.Error()
		return s.cat.AcceptTelegramUpdate(ctx, receipt, nil, "", "", s.settings().MaxPendingJobs)
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	jobID := "ytdlp-" + hex.EncodeToString(random[:])
	source := &catalog.YTDLPSource{
		Origin:        catalog.YTDLPOriginTelegram,
		BotID:         s.BotID(),
		SenderID:      m.From.ID,
		URL:           normalized.String(),
		StorageTarget: telegramstorage.DriveID,
		GroupDate:     m.Date,
		CustomTitle:   link.title,
	}
	if link.multiple {
		receipt.Response = catalog.TelegramResponseFirstLink
	}
	if err := s.cat.AcceptTelegramExternalLink(ctx, receipt, source, jobID, sourceLabel, s.settings().MaxPendingJobs); err != nil {
		return err
	}
	s.wakeImportWorker()
	return nil
}

func extractMessageEntityURLs(text string, entities []tg.MessageEntityClass) []string {
	if len(entities) == 0 {
		return nil
	}
	var urls []string
	var units []uint16
	for _, entity := range entities {
		switch e := entity.(type) {
		case *tg.MessageEntityTextURL:
			if trimmed := strings.TrimSpace(e.URL); trimmed != "" {
				urls = append(urls, trimmed)
			}
		case *tg.MessageEntityURL:
			if units == nil {
				units = utf16.Encode([]rune(text))
			}
			if sub := sliceUTF16(units, e.Offset, e.Length); sub != "" {
				urls = append(urls, sub)
			}
		}
	}
	return urls
}

func sliceUTF16(units []uint16, offset, length int) string {
	if offset < 0 || length <= 0 || offset >= len(units) {
		return ""
	}
	end := min(offset+length, len(units))
	return strings.TrimSpace(string(utf16.Decode(units[offset:end])))
}
