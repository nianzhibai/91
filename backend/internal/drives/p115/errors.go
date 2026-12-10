package p115

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	sdk "github.com/SheltonZhu/115driver/pkg/driver"
)

const (
	p115ErrCodeFileNotExist     = 20018  // webapi.115.com/files/get_info: 文件不存在或已删除
	p115ErrCodePickCodeNotFound = 50003  // pickcode does not exist
	p115ErrCodePickCodeDeleted  = 50015  // pickcode is not exist or has deleted
	p115ErrCodeDownloadDeleted1 = 70005  // target file does not exist or has deleted
	p115ErrCodeDownloadDeleted2 = 231011 // target file does not exist or has deleted
)

type p115JSONInt int

func (v *p115JSONInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		*v = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			*v = p115JSONInt(n)
		}
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*v = p115JSONInt(n)
	return nil
}

// p115StatusPayload mirrors 115's JSON status envelope across endpoints that
// report business errors using errno, errNo, or code alongside error/message/msg.
type p115StatusPayload struct {
	State   *bool       `json:"state"`
	Errno   p115JSONInt `json:"errno"`
	ErrNo   p115JSONInt `json:"errNo"`
	Code    p115JSONInt `json:"code"`
	Error   string      `json:"error"`
	Message string      `json:"message"`
	Msg     string      `json:"msg"`
}

func (p p115StatusPayload) codes() [3]int {
	return [3]int{int(p.Errno), int(p.ErrNo), int(p.Code)}
}

func (p p115StatusPayload) errorCode() int {
	for _, code := range p.codes() {
		if code != 0 {
			return code
		}
	}
	return 0
}

func (p p115StatusPayload) hasCode(targets ...int) bool {
	for _, code := range p.codes() {
		if code == 0 {
			continue
		}
		for _, target := range targets {
			if code == target {
				return true
			}
		}
	}
	return false
}

func (p p115StatusPayload) hasNotFoundCode() bool {
	for _, code := range p.codes() {
		if is115NotFoundCode(code) {
			return true
		}
	}
	return false
}

func (p p115StatusPayload) reason() string {
	parts := make([]string, 0, 3)
	for _, raw := range []string{p.Error, p.Message, p.Msg} {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		duplicate := false
		for _, existing := range parts {
			if existing == trimmed {
				duplicate = true
				break
			}
		}
		if !duplicate {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, " ")
}

func is115NotFoundCode(code int) bool {
	switch code {
	case p115ErrCodeFileNotExist,
		p115ErrCodePickCodeNotFound,
		p115ErrCodePickCodeDeleted,
		p115ErrCodeDownloadDeleted1,
		p115ErrCodeDownloadDeleted2:
		return true
	default:
		return false
	}
}

func parse115StatusFromError(err error) (p115StatusPayload, bool) {
	if err == nil {
		return p115StatusPayload{}, false
	}
	text := err.Error()
	for offset := 0; offset < len(text); {
		idx := strings.IndexByte(text[offset:], '{')
		if idx < 0 {
			return p115StatusPayload{}, false
		}
		start := offset + idx
		var payload p115StatusPayload
		if decodeErr := json.NewDecoder(strings.NewReader(text[start:])).Decode(&payload); decodeErr == nil && payload.State != nil && !*payload.State {
			return payload, true
		}
		offset = start + 1
	}
	return p115StatusPayload{}, false
}

func is115PickCodeNotExistError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sdk.ErrPickCodeNotExist) {
		return true
	}
	if payload, ok := parse115StatusFromError(err); ok {
		return payload.hasCode(p115ErrCodePickCodeNotFound)
	}
	return false
}

func is115NotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, sdk.ErrNotExist) ||
		errors.Is(err, sdk.ErrDownloadFileNotExistOrHasDeleted) ||
		errors.Is(err, sdk.ErrPickCodeNotExist) ||
		errors.Is(err, sdk.ErrPickCodeIsNotExistOrHasDeleted) {
		return true
	}
	if payload, ok := parse115StatusFromError(err); ok {
		return payload.hasNotFoundCode()
	}
	return false
}

func wrap115StreamError(op string, err error) error {
	if is115NotFoundError(err) {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s: %w", op, err)
		}
		return fmt.Errorf("%s: %w: %w", op, os.ErrNotExist, err)
	}
	return wrap115StreamTransientError(op, err)
}
