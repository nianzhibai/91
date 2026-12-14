package readretry

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
	"time"
)

func TestTransientClassification(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"success", nil, false},
		{"wrapped timeout", &url.Error{Op: "Get", URL: "https://example.test", Err: &net.DNSError{IsTimeout: true}}, true},
		{"request deadline", context.DeadlineExceeded, true},
		{"connection reset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"broken pipe", syscall.EPIPE, true},
		{"EOF", io.EOF, true},
		{"truncated response", io.ErrUnexpectedEOF, true},
		{"canceled", context.Canceled, false},
		{"certificate", x509.UnknownAuthorityError{}, false},
		{"authentication", errors.New("invalid credentials"), false},
		{"timeout text only", errors.New("TLS handshake timeout"), false},
	} {
		if got := Transient(tt.err); got != tt.want {
			t.Errorf("%s: Transient(%v) = %v, want %v", tt.name, tt.err, got, tt.want)
		}
	}
}

func TestDoRetryBudgetAndStopConditions(t *testing.T) {
	for _, failures := range []int{0, 1, 2, 3} {
		t.Run(fmt.Sprintf("failures=%d", failures), func(t *testing.T) {
			calls, waits := 0, 0
			value, err := Do(context.Background(), func() (string, error) {
				calls++
				if calls <= failures {
					return "", io.ErrUnexpectedEOF
				}
				return "value", nil
			}, Options{Wait: func(ctx context.Context, delay time.Duration) error {
				waits++
				wantDelay := []time.Duration{0, time.Second}[waits-1]
				if delay != wantDelay {
					t.Fatalf("retry %d delay = %s, want %s", waits, delay, wantDelay)
				}
				return ctx.Err()
			}})
			wantCalls := min(failures+1, 3)
			if calls != wantCalls || waits != wantCalls-1 {
				t.Fatalf("calls/waits = %d/%d, want %d/%d", calls, waits, wantCalls, wantCalls-1)
			}
			if failures < 3 && (err != nil || value != "value") {
				t.Fatalf("result = %q, %v", value, err)
			}
			if failures == 3 && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("final error = %v", err)
			}
		})
	}

	permanent := errors.New("access denied")
	for _, tc := range []struct {
		mode      string
		wantCalls int
		wantErr   error
	}{
		{"permanent", 1, permanent},
		{"already canceled", 0, context.Canceled},
		{"during request", 1, context.Canceled},
		{"before immediate retry", 1, context.Canceled},
		{"during backoff", 2, context.Canceled},
		{"deadline", 2, context.DeadlineExceeded},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.mode == "already canceled" {
				cancel()
			}
			if tc.mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 20*time.Millisecond)
				defer stop()
			}
			calls := 0
			_, err := Do(ctx, func() (int, error) {
				calls++
				if tc.mode == "permanent" {
					return 0, permanent
				}
				if tc.mode == "during request" {
					cancel()
				}
				return 0, io.EOF
			}, Options{OnRetry: func(_ int, delay time.Duration, _ error) {
				if tc.mode == "before immediate retry" || (tc.mode == "during backoff" && delay > 0) {
					cancel()
				}
			}})
			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) {
				t.Fatalf("calls=%d error=%v, want %d / %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
}
