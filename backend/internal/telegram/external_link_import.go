package telegram

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/ytdlp"
)

const commandDownload = "dl"

func parseExternalLinkMessage(m *message) (rawURL, customTitle string, explicitCommand, ok bool) {
	if m == nil {
		return "", "", false, false
	}
	trimmed := strings.TrimSpace(m.Text)
	if trimmed == "" && len(m.URLs) == 0 {
		return "", "", false, false
	}
	if fields := strings.Fields(trimmed); len(fields) > 0 && strings.HasPrefix(fields[0], "/") {
		cmd := strings.Split(fields[0], "@")[0]
		if cmd != "/"+commandDownload {
			return "", "", false, false
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
		extracted, found := ytdlp.ExtractExternalURL(rest, m.URLs)
		if !found {
			return "", "", true, false
		}
		title := strings.TrimSpace(strings.Replace(rest, extracted, "", 1))
		return extracted, title, true, true
	}
	extracted, found := ytdlp.ExtractExternalURL(trimmed, m.URLs)
	if !found {
		return "", "", false, false
	}
	return extracted, "", false, true
}

func (s *Service) externalLinksEnabled() bool {
	if !s.settings().AllowsExternalLinks() {
		return false
	}
	return s.ytdlpEnabled != nil && s.ytdlpEnabled()
}

func (s *Service) acceptExternalLink(ctx context.Context, u update, rawURL, customTitle string) error {
	m := u.Message
	receipt := catalog.TelegramReceipt{
		BotID:     s.BotID(),
		UpdateID:  u.ID,
		ChatID:    m.Chat.ID,
		MessageID: m.ID,
		SenderID:  m.From.ID,
	}
	if !s.externalLinksEnabled() {
		receipt.Response = "外部视频链接解析未启用，请在网站后台配置中开启 ytdlp.enabled"
		return s.cat.AcceptTelegramUpdate(ctx, receipt, nil, "", "", s.settings().MaxPendingJobs)
	}
	if strings.TrimSpace(rawURL) == "" {
		receipt.Response = "请在 /dl 后附上有效的视频链接，例如：/dl https://youtu.be/xxxx"
		return s.cat.AcceptTelegramUpdate(ctx, receipt, nil, "", "", s.settings().MaxPendingJobs)
	}
	// Run pure in-memory URL normalization and literal IP/local-host SSRF checks
	// so accept() never blocks the MTProto update loop on DNS or network I/O.
	normalized, sourceLabel, err := ytdlp.ValidateTargetURL(ctx, rawURL, true)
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
		CustomTitle:   strings.TrimSpace(customTitle),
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
