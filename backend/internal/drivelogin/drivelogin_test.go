package drivelogin

import (
	"context"
	"errors"
	"testing"
	"time"
)

func fixedProvider(statuses ...Status) Provider {
	return func(context.Context) (Challenge, error) {
		i := 0
		return Challenge{
			QRImageDataURL: "data:image/png;base64,AA==",
			Interval:       1500 * time.Millisecond,
			Poll:           func(context.Context) (Status, error) { s := statuses[i]; i++; return s, nil },
		}, nil
	}
}

func TestLoginLifecycleAndRetention(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := New(map[string]Provider{
		"demo":     fixedProvider(Status{State: Scanned, Interval: 5 * time.Second}, Status{State: Success, Credentials: map[string]string{"access_token": "tok", "empty": ""}}),
		"empty":    fixedProvider(Status{State: Success, Credentials: map[string]string{"cookie": ""}}),
		"rejected": fixedProvider(Status{State: Rejected}),
	})
	m.now = func() time.Time { return now }

	s, err := m.Start(ctx, "demo")
	if err != nil || s.ID == "" || s.IntervalMs != 1500 || s.ExpiresAt.IsZero() {
		t.Fatalf("Start = %#v, %v", s, err)
	}
	if g, err := m.Poll(ctx, s.ID); err != nil || g.State != Scanned || g.IntervalMs != 5000 || g.Credentials != nil {
		t.Fatalf("scanned = %#v, %v", g, err)
	}
	if g, err := m.Poll(ctx, s.ID); err != nil || g.State != Success || len(g.Credentials) != 1 || g.Credentials["access_token"] != "tok" {
		t.Fatalf("success = %#v, %v", g, err)
	}
	// Repeat poll within retention returns cached credentials without calling provider again.
	now = now.Add(FinishedRetention - time.Second)
	if g, err := m.Poll(ctx, s.ID); err != nil || g.Credentials["access_token"] != "tok" {
		t.Fatalf("repeat = %#v, %v", g, err)
	}
	empty, _ := m.Start(ctx, "empty")
	if g, _ := m.Poll(ctx, empty.ID); g.State != Failed || g.Credentials != nil {
		t.Fatalf("empty creds = %#v", g)
	}
	rej, _ := m.Start(ctx, "rejected")
	_, _ = m.Poll(ctx, rej.ID)

	now = now.Add(FinishedRetention + 2*time.Second)
	if _, err := m.Poll(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after retention = %v", err)
	}
	_, _ = m.Start(ctx, "rejected")
	if _, kept := m.sessions[rej.ID]; kept {
		t.Fatal("finished session outlived retention")
	}
}

func TestExpiredLoginStopsWithoutCallingProvider(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := New(map[string]Provider{"demo": func(context.Context) (Challenge, error) {
		return Challenge{QRImageDataURL: "data:image/png;base64,AA==", ExpiresAt: now.Add(time.Minute), Poll: func(context.Context) (Status, error) { t.Fatal("expired polled"); return Status{}, nil }}, nil
	}})
	m.now = func() time.Time { return now }
	s, _ := m.Start(context.Background(), "demo")
	now = now.Add(2 * time.Minute)
	if g, err := m.Poll(context.Background(), s.ID); err != nil || g.State != Expired || s.IntervalMs != DefaultInterval.Milliseconds() {
		t.Fatalf("expired = %#v, %v", g, err)
	}
}

func TestCancelAndCapacity(t *testing.T) {
	ctx := context.Background()
	m := New(map[string]Provider{"wait": fixedProvider(Status{State: Waiting}), "done": fixedProvider(Status{State: Success, Credentials: map[string]string{"c": "1"}})})
	a, _ := m.Start(ctx, "wait")
	m.Cancel(a.ID)
	f, _ := m.Start(ctx, "done")
	_, _ = m.Poll(ctx, f.ID)
	m.Cancel(f.ID)
	if _, err := m.Poll(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("canceled active = %v", err)
	}
	if _, err := m.Poll(ctx, f.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("canceled finished = %v", err)
	}
	for range maxSessions + 4 {
		_, _ = m.Start(ctx, "wait")
	}
	if len(m.sessions) != maxSessions {
		t.Fatalf("sessions = %d", len(m.sessions))
	}
}

func TestUnknownKindsSessionsAndProviderErrors(t *testing.T) {
	ctx := context.Background()
	m := New(map[string]Provider{"broken": func(context.Context) (Challenge, error) { return Challenge{}, errors.New("down") }})
	if _, err := m.Start(ctx, "other"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported = %v", err)
	}
	if _, err := m.Start(ctx, "broken"); err == nil || err.Error() != "down" {
		t.Fatalf("provider err = %v", err)
	}
	if _, err := m.Poll(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}
