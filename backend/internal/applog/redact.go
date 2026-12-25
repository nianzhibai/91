package applog

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	redacted    = "[REDACTED]"
	urlRedacted = "REDACTED"
)

var (
	// Unambiguous credential stems may appear inside compound identifiers
	// (e.g., bot_token, clientSecret, X-Amz-Signature).
	compoundSecretKeys = []string{
		"password", "passwd", "secret", "token", "credential",
		"api_key", "apikey", "access_key", "accesskey",
		"cookie", "devicecode", "device_code", "loginuuid", "login_uuid",
		"signature", "auth_key", "authkey", "session_id", "sessionid",
	}
	// Short stems require a non-alphanumeric boundary so ordinary words like
	// "design=dark" or "assign=1" are not corrupted.
	boundedSecretKeys = []string{
		"sign", "authorization",
	}
	fastPathSecretNeedles = append(append([]string{"bearer", "basic", "/bot"}, compoundSecretKeys...), boundedSecretKeys...)

	logURL          = regexp.MustCompile(`https?://[^\s<>"']+`)
	telegramBotPath = regexp.MustCompile(`(?i)(/bot)\d+:[a-z0-9_-]+(/|$)`)
	authHeader      = regexp.MustCompile(`(?im)(\b(?:authorization|proxy-authorization|cookie|set-cookie)\s*:\s*)[^\r\n]+`)
	authValue       = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[a-z0-9._~+/=-]+`)
	secretValue     = regexp.MustCompile(
		`(?i)((?:[a-z0-9_.-]*(?:` + strings.Join(compoundSecretKeys, "|") + `)|(?:^|[^a-z0-9])(?:` + strings.Join(boundedSecretKeys, "|") + `))["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|[^\s,;&}]+)`,
	)
)

func sensitiveKey(key string) bool {
	key = strings.ToLower(strings.NewReplacer("_", "", "-", "", ".", "").Replace(key))
	return strings.Contains(key, "token") || strings.Contains(key, "password") || strings.Contains(key, "secret") ||
		strings.Contains(key, "credential") || strings.Contains(key, "cookie") ||
		strings.Contains(key, "signature") || strings.Contains(key, "accesskey") ||
		key == "passwd" || key == "authorization" || key == "apikey" || key == "key" ||
		key == "authkey" || key == "auth" || key == "sessionid" || key == "session" ||
		key == "sign" || key == "devicecode" || key == "loginuuid" || key == "code"
}

func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL]"
	}
	u.User = nil
	u.Fragment = ""
	if strings.Contains(strings.ToLower(u.Path), "/bot") {
		u.Path = telegramBotPath.ReplaceAllString(u.Path, "${1}"+urlRedacted+"${2}")
		u.RawPath = ""
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		u.RawQuery = "redacted=invalid-query"
		return u.String()
	}
	changed := false
	for key := range values {
		if sensitiveKey(key) {
			values.Set(key, redacted)
			changed = true
		}
	}
	if changed {
		u.RawQuery = values.Encode()
	}
	return u.String()
}

func Redact(text string) string {
	if text == "" {
		return text
	}
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(trimmed)) {
		var value any
		decoder := json.NewDecoder(strings.NewReader(trimmed))
		decoder.UseNumber()
		if decoder.Decode(&value) == nil {
			encoded, err := json.Marshal(redactJSON(value))
			if err == nil {
				return string(encoded)
			}
		}
	}
	if strings.Contains(text, "://") {
		text = logURL.ReplaceAllStringFunc(text, func(raw string) string {
			urlPart := strings.TrimRight(raw, "),;.")
			return RedactURL(urlPart) + strings.TrimPrefix(raw, urlPart)
		})
	}
	if !mayContainLogSecret(text) {
		return text
	}
	text = telegramBotPath.ReplaceAllString(text, "${1}"+urlRedacted+"${2}")
	text = authHeader.ReplaceAllString(text, "${1}"+redacted)
	text = authValue.ReplaceAllString(text, "${1} "+redacted)
	return secretValue.ReplaceAllString(text, "${1}"+redacted)
}

type secretNeedleBucket struct {
	minLen     int
	secondMask [2]uint64 // bitmask over lowercased ASCII second bytes (0..127)
	needles    []string
}

var (
	secretFirstByteIdx [128]uint8
	secretNeedleGroups []secretNeedleBucket
	minSecretNeedleLen int
)

func init() {
	lower := make([]string, 0, len(fastPathSecretNeedles))
	for _, needle := range fastPathSecretNeedles {
		if len(needle) >= 2 {
			lower = append(lower, strings.ToLower(needle))
		}
	}
	// Drop needles that already contain another shorter needle as a substring
	// (e.g. "signature" is always matched by "sign").
	compact := make([]string, 0, len(lower))
	for i, candidate := range lower {
		redundant := false
		for j, other := range lower {
			if i != j && len(other) < len(candidate) && strings.Contains(candidate, other) {
				redundant = true
				break
			}
		}
		if !redundant {
			compact = append(compact, candidate)
		}
	}
	// Index 0 is unused so secretFirstByteIdx[b] == 0 means no needle starts with b.
	secretNeedleGroups = make([]secretNeedleBucket, 1)
	for _, needle := range compact {
		if minSecretNeedleLen == 0 || len(needle) < minSecretNeedleLen {
			minSecretNeedleLen = len(needle)
		}
		b0, b1 := needle[0], needle[1]
		idx := secretFirstByteIdx[b0]
		if idx == 0 {
			idx = uint8(len(secretNeedleGroups))
			secretNeedleGroups = append(secretNeedleGroups, secretNeedleBucket{})
			secretFirstByteIdx[b0] = idx
			if b0 >= 'a' && b0 <= 'z' {
				secretFirstByteIdx[b0-('a'-'A')] = idx
			}
		}
		bucket := &secretNeedleGroups[idx]
		if bucket.minLen == 0 || len(needle) < bucket.minLen {
			bucket.minLen = len(needle)
		}
		if b1 < 128 {
			bucket.secondMask[b1>>6] |= 1 << (b1 & 63)
		}
		bucket.needles = append(bucket.needles, needle)
	}
}

func mayContainLogSecret(text string) bool {
	if len(text) < minSecretNeedleLen {
		return false
	}
	// Fast zero-allocation ASCII-case-insensitive scan. Only fall back to full
	// Unicode simple-fold lowering if a non-ASCII rune actually folds to ASCII
	// (such as U+212A Kelvin sign 'K' or U+017F long s 'ſ').
	for i := 0; i < len(text); {
		b := text[i]
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(text[i:])
			if foldsToASCII(r) {
				return mayContainLogSecretUnicode(text)
			}
			i += size
			continue
		}
		if idx := secretFirstByteIdx[b]; idx != 0 {
			bucket := &secretNeedleGroups[idx]
			if len(text)-i >= bucket.minLen {
				b2 := text[i+1]
				if b2 >= 'A' && b2 <= 'Z' {
					b2 += 'a' - 'A'
				}
				if b2 < 128 && (bucket.secondMask[b2>>6]&(1<<(b2&63))) != 0 {
					rem := text[i:]
					for _, needle := range bucket.needles {
						if hasPrefixFoldASCII(rem, needle) {
							return true
						}
					}
				}
			}
		}
		i++
	}
	return false
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 1; i < len(lowerPrefix); i++ {
		b := s[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func foldsToASCII(r rune) bool {
	for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
		if folded <= unicode.MaxASCII {
			return true
		}
	}
	return false
}

func mayContainLogSecretUnicode(text string) bool {
	// Match regexp's ASCII-key case folding without scanning ordinary text with regexps.
	lower := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
				if folded <= unicode.MaxASCII {
					return unicode.ToLower(folded)
				}
			}
		}
		return unicode.ToLower(r)
	}, text)
	for _, needle := range fastPathSecretNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func redactJSON(value any) any {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if sensitiveKey(key) {
				// Numeric provider error codes are diagnostic, not OAuth codes.
				if strings.EqualFold(key, "code") {
					if _, ok := child.(json.Number); ok {
						continue
					}
				}
				value[key] = redacted
			} else {
				value[key] = redactJSON(child)
			}
		}
	case []any:
		for i, child := range value {
			value[i] = redactJSON(child)
		}
	case string:
		return Redact(value)
	}
	return value
}

func redactAttrValue(key string, value any) any {
	if sensitiveKey(key) {
		if strings.EqualFold(key, "code") {
			switch value.(type) {
			case int, int64, uint64, float64, json.Number:
				return value
			}
		}
		return redacted
	}
	switch v := value.(type) {
	case string:
		return Redact(v)
	case map[string]any:
		cp := make(map[string]any, len(v))
		for k, child := range v {
			cp[k] = redactAttrValue(k, child)
		}
		return cp
	case []any:
		cp := make([]any, len(v))
		for i, child := range v {
			cp[i] = redactAttrValue("", child)
		}
		return cp
	default:
		return value
	}
}

func redactRecord(rec *Record) {
	rec.Message = Redact(rec.Message)
	rec.Error = Redact(rec.Error)
	rec.Stack = Redact(rec.Stack)
	rec.Component = Redact(rec.Component)
	rec.RequestID = Redact(rec.RequestID)
	rec.TaskID = Redact(rec.TaskID)
	rec.DriveID = Redact(rec.DriveID)
	rec.VideoID = Redact(rec.VideoID)
	rec.FileID = Redact(rec.FileID)
	rec.Stage = Redact(rec.Stage)
	if rec.HTTP != nil && rec.HTTP.Path != "" {
		rec.HTTP.Path = RedactURL(rec.HTTP.Path)
	}
	if len(rec.Attrs) > 0 {
		for k, v := range rec.Attrs {
			rec.Attrs[k] = redactAttrValue(k, v)
		}
	}
}
