package telegram

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	mt "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func recoveryFixture(t *testing.T) (*updateRecovery, *runtimeState) {
	t.Helper()
	state, err := openRuntimeState(filepath.Join(t.TempDir(), "state.json"), func() {})
	must(t, err)
	must(t, state.SetState(context.Background(), 123, updates.State{Pts: 1, Date: 1, Seq: 1}))
	r := newUpdateRecovery(state)
	r.connection(true)
	return r, state
}

func waitForRecovery(t *testing.T, r *updateRecovery) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if r.Synced() {
			return
		}
	}
	t.Fatal("update recovery did not finish")
}

func TestRecoveryReconnectsWithoutAnUpdateGap(t *testing.T) {
	r, state := recoveryFixture(t)
	var requests atomic.Int32
	r.API = tg.NewClient(mt.InvokeFunc(func(_ context.Context, _ bin.Encoder, out bin.Decoder) error {
		requests.Add(1)
		out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifferenceEmpty{Date: 1, Seq: 1}
		return nil
	}))
	mgr := updates.New(updates.Config{Storage: r, AccessHasher: state, UserAccessHasher: state,
		Handler: mt.UpdateHandlerFunc(func(context.Context, tg.UpdatesClass) error { return nil })})
	ctx, cancel := context.WithCancel(context.Background())
	started, done, recDone := make(chan struct{}), make(chan error, 1), make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx, r, 123, updates.AuthOptions{IsBot: true, OnStart: func(context.Context) { close(started) }})
	}()
	<-started
	go func() { recDone <- r.run(ctx, mgr.Handle) }()
	defer func() { cancel(); <-done; <-recDone }()
	waitForRecovery(t, r)
	for range 2 {
		r.connection(false)
		if r.Synced() {
			t.Fatal("disconnected session synced")
		}
		r.connection(true)
		r.request()
		waitForRecovery(t, r)
	}
	if requests.Load() != 3 {
		t.Fatalf("recovery requests = %d, want 3", requests.Load())
	}
}

func TestRecoveryRequiresFinalDurableCursor(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"slice", "full", "empty", "storage failure", "disconnect"} {
		r, state := recoveryFixture(t)
		r.API = tg.NewClient(mt.InvokeFunc(func(_ context.Context, _ bin.Encoder, out bin.Decoder) error {
			var diff tg.UpdatesDifferenceClass = &tg.UpdatesDifference{State: tg.UpdatesState{Pts: 5, Qts: 2, Seq: 3, Date: 4}}
			if kind == "empty" {
				diff = &tg.UpdatesDifferenceEmpty{Seq: 3, Date: 4}
			} else if kind == "slice" {
				diff = &tg.UpdatesDifferenceSlice{IntermediateState: tg.UpdatesState{Pts: 5, Qts: 2, Seq: 3, Date: 4}}
			}
			out.(*tg.UpdatesDifferenceBox).Difference = diff
			return nil
		}))
		_, err := r.UpdatesGetDifference(ctx, &tg.UpdatesGetDifferenceRequest{})
		must(t, err)
		if r.Synced() || r.SetState(ctx, 123, updates.State{Pts: 2}) != nil || r.Synced() {
			t.Fatalf("%s: prematurely released albums", kind)
		}
		if kind == "storage failure" {
			state.path = filepath.Join(state.path, "missing")
		} else if kind == "disconnect" {
			r.connection(false)
			r.connection(true)
		}
		if kind == "empty" {
			err = r.SetDateSeq(ctx, 123, 4, 3)
		} else {
			err = r.SetState(ctx, 123, updates.State{Pts: 5, Qts: 2, Seq: 3, Date: 4})
		}
		if (err != nil) != (kind == "storage failure") || r.Synced() != (kind == "full" || kind == "empty") {
			t.Fatalf("kind=%s err=%v synced=%v", kind, err, r.Synced())
		}
	}
}

func TestRecoveryRejectsStaleConnectionAndRespectsFloodWait(t *testing.T) {
	ctx := context.Background()
	r, _ := recoveryFixture(t)
	r.API = tg.NewClient(mt.InvokeFunc(func(_ context.Context, _ bin.Encoder, out bin.Decoder) error {
		r.connection(false)
		r.connection(true)
		out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifferenceEmpty{Date: 2, Seq: 2}
		return nil
	}))
	_, err := r.UpdatesGetDifference(ctx, &tg.UpdatesGetDifferenceRequest{})
	must(t, err)
	if err := r.SetDateSeq(ctx, 123, 2, 2); err != nil || r.Synced() {
		t.Fatalf("stale RPC reopened admission: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.run(canceled, func(context.Context, tg.UpdatesClass) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("recovery loop did not stop: %v", err)
	}

	// Flood-wait pauses subsequent getDifference calls.
	r2, _ := recoveryFixture(t)
	var calls int
	r2.API = tg.NewClient(mt.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		calls++
		return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 60}
	}))
	if _, err := r2.UpdatesGetDifference(ctx, &tg.UpdatesGetDifferenceRequest{}); err == nil {
		t.Fatal("expected flood wait")
	}
	tCtx, tCancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer tCancel()
	if _, err := r2.UpdatesGetDifference(tCtx, &tg.UpdatesGetDifferenceRequest{}); !errors.Is(err, context.DeadlineExceeded) || calls != 1 || r2.Synced() {
		t.Fatalf("flood wait ignored: calls=%d err=%v", calls, err)
	}
}

func TestRecoveryWaitsForBacklogHandlerBeforeReleasingAlbums(t *testing.T) {
	r, state := recoveryFixture(t)
	var calls int
	r.API = tg.NewClient(mt.InvokeFunc(func(_ context.Context, _ bin.Encoder, out bin.Decoder) error {
		calls++
		msgs := []tg.MessageClass{&tg.Message{ID: calls, PeerID: &tg.PeerUser{UserID: 42}}}
		if calls == 1 {
			out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifferenceSlice{NewMessages: msgs, IntermediateState: tg.UpdatesState{Pts: 2, Date: 2, Seq: 2}}
		} else {
			out.(*tg.UpdatesDifferenceBox).Difference = &tg.UpdatesDifference{NewMessages: msgs, State: tg.UpdatesState{Pts: 3, Date: 3, Seq: 3}}
		}
		return nil
	}))
	handling, release := make(chan struct{}), make(chan struct{})
	mgr := updates.New(updates.Config{Storage: r, AccessHasher: state, UserAccessHasher: state,
		Handler: mt.UpdateHandlerFunc(func(ctx context.Context, _ tg.UpdatesClass) error {
			if r.Synced() {
				t.Error("albums released during backlog processing")
			}
			if calls == 2 {
				close(handling)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
			}
			return nil
		})})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx, r, 123, updates.AuthOptions{IsBot: true}) }()
	defer func() { cancel(); <-done }()
	<-handling
	if r.Synced() {
		t.Fatal("albums released before handler completed")
	}
	close(release)
	waitForRecovery(t, r)
	if stored, _, err := state.GetState(ctx, 123); err != nil || stored.Pts != 3 {
		t.Fatalf("durable cursor = %+v err=%v", stored, err)
	}
}

func TestRuntimeStatePersistenceAndWriteFailureStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "updates.json")
	s, err := openRuntimeState(path, cancel)
	must(t, err)
	must(t, s.SetState(ctx, 123, updates.State{Pts: 7, Qts: 2, Seq: 3, Date: 100}))
	must(t, s.SetPts(ctx, 123, 9))
	must(t, s.SetUserAccessHash(ctx, 123, 42, 987))
	must(t, s.SetChannelAccessHash(ctx, 123, 12, 345))
	must(t, s.SetChannelPts(ctx, 123, 12, 88))

	reopened, err := openRuntimeState(path, cancel)
	must(t, err)
	if st, ok, err := reopened.GetState(ctx, 123); err != nil || !ok || st.Pts != 9 || st.Seq != 3 {
		t.Fatalf("state = %+v ok=%v err=%v", st, ok, err)
	}
	if hash, ok, err := reopened.GetUserAccessHash(ctx, 123, 42); err != nil || !ok || hash != 987 {
		t.Fatal("lost user access hash")
	}
	must(t, reopened.ForEachChannels(ctx, 123, func(ctx context.Context, id int64, pts int) error {
		if id != 12 || pts != 88 {
			t.Fatalf("channel = %d/%d", id, pts)
		}
		_, _, err := reopened.GetChannelAccessHash(ctx, 123, id)
		return err
	}))
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state perms = %v err=%v", info, err)
	}
	s.path = filepath.Join(path, "missing", "updates.json")
	if err := s.SetPts(ctx, 123, 10); err == nil || ctx.Err() == nil {
		t.Fatal("write failure did not cancel receiver")
	}
	reopened, err = openRuntimeState(path, func() {})
	must(t, err)
	if st, _, _ := reopened.GetState(context.Background(), 123); st.Pts != 9 || s.SetPts(context.Background(), 123, 11) == nil {
		t.Fatalf("cursor advanced or failed store resumed: %+v", st)
	}
}

func TestAtomicSessionDoesNotOverwriteOnCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	s, ctx := &atomicSession{path: path}, context.Background()
	if _, err := s.LoadSession(ctx); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("initial load = %v", err)
	}
	must(t, s.StoreSession(ctx, []byte("PRIVATE_KEY")))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if s.StoreSession(canceled, []byte("partial")) == nil {
		t.Fatal("canceled write succeeded")
	}
	if data, err := s.LoadSession(ctx); err != nil || string(data) != "PRIVATE_KEY" {
		t.Fatalf("session = %q err=%v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session perms = %v err=%v", info, err)
	}
}
