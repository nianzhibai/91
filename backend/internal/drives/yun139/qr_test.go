package yun139

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Independently generated with Node crypto: AES-256-CBC envelope + hex AES-128-ECB credential.
const (
	qrWaitingFixture = "AAECAwQFBgcICQoLDA0ODx9dG6hMxPuVmOKxluFyplMyl1XP7Rv7P6cbBOqB+M49IjEMCiuga0aOn/Zsqbv2hzkgsEmekXKwvyPW+QGvXGjj1TlONAka3PmePfhyTuyL30ML/IKRUcohNyKYZnHouQ=="
	qrSuccessFixture = "AAECAwQFBgcICQoLDA0OD0sFYjzKFiap0sbGgzrqOHOV6hf41kWgHIzhs2OhZytVe+RE3tXgFdluIniao826E7yF4SqCc4XVEoxidogKtQRmMB+K5Hf8ssXTadibFX2KYpDQKKPaNAdgTUghD/h5mwWSLbZOfnIa0SunfSV4KgcB0ocRTFa6j54y8KIs158dZudzvMTvLACTM+MPOsVuCpI94ok8R/4mBHuJqK7kR5IW4ASwjnr9/KJCuT1NfS4wmzNw6pFj0LNDERQ/GEnKgf+D3CpbTA92RCYOTQWfx3lg8b3STdMhrTvB85YarbVCm3inhaDG5VFdWzR1r83BTQ=="
)

type qrRT func(*http.Request) (*http.Response, error)

func (f qrRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func qrResp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func qrTestNow() time.Time { return time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC) }

func TestQRGenerateAndEncryptedLoginFlow(t *testing.T) {
	ctx := context.Background()
	responses := []string{qrWaitingFixture, `{"success":false,"code":"200059548","data":null}`, qrSuccessFixture}
	var calls atomic.Int32
	var session QRCodeSession
	client := NewQRClient(QRConfig{Now: qrTestNow, HTTPClient: &http.Client{Transport: qrRT(func(r *http.Request) (*http.Response, error) {
		encoded, _ := io.ReadAll(r.Body)
		plain, err := decryptQREnvelope(encoded)
		if err != nil {
			return nil, err
		}
		var body struct {
			Session string `json:"dycpwd"`
			SecInfo string `json:"secinfo"`
		}
		_ = json.Unmarshal(plain, &body)
		hash := sha1.Sum([]byte("fetion.com.cn:" + session.SessionID))
		parts := strings.Split(r.Header.Get("Mcloud-Sign"), ",")
		if r.URL.String() != qrLoginURL || body.Session != session.SessionID || body.SecInfo != strings.ToUpper(hex.EncodeToString(hash[:])) || len(parts) != 3 || signature(plain, parts[0], parts[1]) != parts[2] || r.Header.Get("Authorization") != "" {
			t.Errorf("bad QR login request: body=%+v hdr=%v", body, r.Header)
		}
		return qrResp(200, responses[int(calls.Add(1))-1]), nil
	})}})

	var err error
	session, err = client.Generate(ctx)
	second, _ := client.Generate(ctx)
	parsed, _ := url.Parse(session.QRCodeURL)
	png, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(session.QRImageDataURL, "data:image/png;base64,"))
	if err != nil || session.SessionID == second.SessionID || parsed.Host != "yun.139.com" || !strings.HasPrefix(string(png), "\x89PNG\r\n\x1a\n") || calls.Load() != 0 {
		t.Fatalf("Generate invalid: %+v err=%v", session, err)
	}

	for _, state := range []string{"waiting", "scanned", "success"} {
		got, err := client.Poll(ctx, session.SessionID)
		if err != nil || got.State != state || (state != "success" && got.Authorization != "") {
			t.Fatalf("Poll = %+v, %v; want %s", got, err, state)
		}
		if state == "success" {
			if p, a, tok, _, err := parseAuthorization(got.Authorization); err != nil || p != "pc" || a != "13800000000" || tok != "one|two|three|1893456000000" {
				t.Fatalf("parsed auth = %q %q %q err=%v", p, a, tok, err)
			}
		}
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if got, err := client.Poll(ctx, session.SessionID); err != nil || got.State != "success" || got.Authorization == "" {
				t.Errorf("cached success = %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", calls.Load())
	}
}

func TestQRTerminalStatesAndSessionBounds(t *testing.T) {
	ctx := context.Background()
	for code, state := range map[string]string{"200059542": "expired", "200059549": "canceled", "200059543": "error"} {
		calls := 0
		c := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: qrRT(func(*http.Request) (*http.Response, error) { calls++; return qrResp(200, `{"code":"`+code+`"}`), nil })}})
		s, _ := c.Generate(ctx)
		for range 2 {
			if got, err := c.Poll(ctx, s.SessionID); err != nil || got.State != state || got.Authorization != "" {
				t.Fatalf("code=%s got=%+v err=%v", code, got, err)
			}
		}
		if calls != 1 {
			t.Fatalf("terminal %s polled %d times", code, calls)
		}
	}
	now := qrTestNow()
	c := NewQRClient(QRConfig{Now: func() time.Time { return now }})
	first, _ := c.Generate(ctx)
	for range maxQRSessions {
		now = now.Add(time.Second)
		_, _ = c.Generate(ctx)
	}
	if len(c.sessions) != maxQRSessions {
		t.Fatalf("sessions = %d", len(c.sessions))
	}
	if got, _ := c.Poll(ctx, first.SessionID); got.State != "expired" {
		t.Fatalf("evicted = %+v", got)
	}
	now = now.Add(qrSessionTTL)
	if _, err := c.Generate(ctx); err != nil || len(c.sessions) != 1 {
		t.Fatalf("TTL prune sessions=%d err=%v", len(c.sessions), err)
	}
}

func TestQRMalformedResponsesNeverExposeCredentials(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{`not base64`, `{"code":"0","data":{"account":"13800000000","token":"secret-bad"}}`, `{"code":"unexpected","message":"secret-token"}`} {
		c := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: qrRT(func(*http.Request) (*http.Response, error) { return qrResp(200, body), nil })}})
		s, _ := c.Generate(ctx)
		if st, err := c.Poll(ctx, s.SessionID); err == nil || st.Authorization != "" || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "13800000000") {
			t.Fatalf("body=%q st=%+v err=%v", body, st, err)
		}
	}
	c := NewQRClient(QRConfig{HTTPClient: &http.Client{Transport: qrRT(func(*http.Request) (*http.Response, error) { return qrResp(503, "secret-token"), nil })}})
	s, _ := c.Generate(ctx)
	if _, err := c.Poll(ctx, s.SessionID); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("503 = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Poll(cctx, s.SessionID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Poll = %v", err)
	}
}
