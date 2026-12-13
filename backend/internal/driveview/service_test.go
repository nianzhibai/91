package driveview

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/driveevents"
)

func waitSub(t *testing.T, sub *snapshotSubscription, r Resource) Snapshot {
	t.Helper()
	for deadline := time.After(2 * time.Second); ; {
		select {
		case <-sub.wake:
			if s, ok := sub.take()[r]; ok {
				return s
			}
		case <-deadline:
			t.Fatalf("missing %s snapshot", r)
		}
	}
}

func waitSnap(t *testing.T, out <-chan Snapshot, r Resource) Snapshot {
	t.Helper()
	for deadline := time.After(2 * time.Second); ; {
		select {
		case v := <-out:
			if v.Resource == r {
				return v
			}
		case <-deadline:
			t.Fatalf("missing %s snapshot", r)
		}
	}
}

func TestEventScopingInvalidationAndResourceErrors(t *testing.T) {
	hub := &driveevents.Hub{}
	a, b := hub.Subscribe("a"), hub.Subscribe("b")
	defer a.Close()
	defer b.Close()
	for range 50 {
		hub.Notify("a", false, driveevents.ActivityChanged)
	}
	hub.Notify("", true, driveevents.MediaChanged)
	<-a.Wake
	ch := a.Take()
	_, hasActA := ch.Kinds[driveevents.ActivityChanged]
	<-b.Wake
	_, hasActB := b.Take().Kinds[driveevents.ActivityChanged]
	if !ch.Kinds[driveevents.MediaChanged] || !hasActA || hasActB {
		t.Fatalf("scoping ch=%+v hasActA=%v hasActB=%v", ch, hasActA, hasActB)
	}

	var loads [4]atomic.Int32
	svc := New(hub, func(_ context.Context, _ string, r Resource) (any, error) {
		for i, c := range Resources {
			if c == r {
				return loads[i].Add(1), nil
			}
		}
		return nil, errors.New("unknown")
	})
	ctx := context.Background()
	for _, r := range Resources {
		_, _ = svc.Get(ctx, "a", r, false)
	}
	hub.Notify("a", false, driveevents.GenerationChanged)
	for i, r := range Resources {
		_, _ = svc.Get(ctx, "a", r, false)
		want := int32(1)
		if r == Stats {
			want = 2
		}
		if loads[i].Load() != want {
			t.Fatalf("%s loads=%d want=%d", r, loads[i].Load(), want)
		}
	}
	hub.Notify("a", true, driveevents.DriveChanged)
	for i, r := range Resources {
		before := loads[i].Load()
		if _, _ = svc.Get(ctx, "a", r, false); loads[i].Load() != before+1 {
			t.Fatalf("DriveChanged missed %s", r)
		}
	}

	errLoader := func(_ context.Context, _ string, r Resource) (any, error) {
		if r == Storage {
			return nil, errors.New("disk failed")
		}
		return 1, nil
	}
	one, two := New(&driveevents.Hub{}, errLoader), New(&driveevents.Hub{}, errLoader)
	st, _ := one.Get(ctx, "a", Storage, false)
	s1, _ := one.Get(ctx, "a", Stats, false)
	s2, _ := two.Get(ctx, "a", Stats, false)
	if st.Error == "" || s1.Error != "" || string(s1.Data) != "1" || s1.Epoch == s2.Epoch {
		t.Fatalf("st=%+v s1=%+v s2=%+v", st, s1, s2)
	}
}

func TestSingleflightCancellationAndPostWriteInvalidation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var loads atomic.Int32
	svc := New(&driveevents.Hub{}, func(ctx context.Context, _ string, _ Resource) (any, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return 7, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	first, second := make(chan error, 1), make(chan Snapshot, 1)
	go func() { _, err := svc.Get(ctx, "a", Stats, false); first <- err }()
	<-started
	go func() { v, _ := svc.Get(context.Background(), "a", Stats, false); second <- v }()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	close(release)
	if v := <-second; string(v.Data) != "7" || loads.Load() != 1 {
		t.Fatalf("shared = %s loads=%d", v.Data, loads.Load())
	}

	hub := &driveevents.Hub{}
	s2, r2 := make(chan struct{}), make(chan struct{})
	var l2 atomic.Int32
	svc2 := New(hub, func(context.Context, string, Resource) (any, error) {
		if l2.Add(1) == 1 {
			close(s2)
			<-r2
			return "old", nil
		}
		return "saved", nil
	})
	oldCh, savedCh := make(chan Snapshot, 1), make(chan Snapshot, 1)
	go func() { v, _ := svc2.Get(context.Background(), "a", Config, false); oldCh <- v }()
	<-s2
	hub.Notify("a", true, driveevents.DriveMetadataChanged)
	go func() { v, _ := svc2.Get(context.Background(), "a", Config, true); savedCh <- v }()
	close(r2)
	if prev, curr := <-oldCh, <-savedCh; string(curr.Data) != `"saved"` || string(prev.Data) != `"saved"` || curr.Revision != prev.Revision {
		t.Fatalf("old=%+v saved=%+v", prev, curr)
	}
}

func TestStreamIsolationResyncAndCoalescing(t *testing.T) {
	hub := &driveevents.Hub{}
	var progress atomic.Int32
	svc := New(hub, func(ctx context.Context, _ string, r Resource) (any, error) {
		if r == Storage {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return progress.Load(), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	out, done := make(chan Snapshot, 40), make(chan error, 1)
	go func() { done <- svc.Stream(ctx, "a", func(v Snapshot) error { out <- v; return nil }) }()
	defer func() { cancel(); <-done }()

	initial := waitSnap(t, out, Runtime)
	progress.Store(5)
	hub.Notify("a", true, driveevents.ActivityChanged)
	updated := waitSnap(t, out, Runtime)
	if updated.Revision <= initial.Revision || string(updated.Data) != "5" {
		t.Fatalf("update = %+v", updated)
	}
	oCtx, oCancel := context.WithCancel(context.Background())
	oOut, oDone := make(chan Snapshot, 20), make(chan error, 1)
	go func() { oDone <- svc.Stream(oCtx, "a", func(v Snapshot) error { oOut <- v; return nil }) }()
	if resync := waitSnap(t, oOut, Runtime); resync.Revision != updated.Revision {
		t.Fatalf("reconnect = %+v", resync)
	}
	oCancel()
	<-oDone

	ticker, timeout := time.NewTicker(10*time.Millisecond), time.NewTimer(time.Second)
	defer ticker.Stop()
	defer timeout.Stop()
	for {
		select {
		case <-ticker.C:
			progress.Add(1)
			hub.Notify("a", false, driveevents.ActivityChanged)
		case v := <-out:
			if v.Resource == Runtime && string(v.Data) != "5" {
				return
			}
		case <-timeout.C:
			t.Fatal("continuous changes starved")
		}
	}
}

func TestSharedPeriodicWatchAndSlowSubscriber(t *testing.T) {
	var loads atomic.Int32
	svc := New(&driveevents.Hub{}, func(_ context.Context, _ string, r Resource) (any, error) {
		if r == Runtime {
			return loads.Add(1), nil
		}
		return 0, nil
	})
	svc.period = func(Resource) time.Duration { return 50 * time.Millisecond }
	s1, s2 := svc.subscribe("a"), svc.subscribe("a")
	defer s1.close()
	defer s2.close()
	if i1, i2 := waitSub(t, s1, Runtime), waitSub(t, s2, Runtime); s1.watch != s2.watch || i2.Revision != i1.Revision || loads.Load() != 1 {
		t.Fatal("periodic watch not shared")
	}
	if u1, u2 := waitSub(t, s1, Runtime), waitSub(t, s2, Runtime); u1.Revision != u2.Revision || loads.Load() != 2 {
		t.Fatalf("periodic mismatch: %+v / %+v", u1, u2)
	}
	s2.close()
	s1.close()
	if len(svc.watches) != 0 {
		t.Fatal("idle watch remained")
	}

	var cfgLoads atomic.Int32
	svc2 := New(&driveevents.Hub{}, func(context.Context, string, Resource) (any, error) { return cfgLoads.Add(1), nil })
	slow, fast := svc2.subscribe("a"), svc2.subscribe("a")
	defer slow.close()
	defer fast.close()
	waitSub(t, slow, Config)
	waitSub(t, fast, Config)
	var latest Snapshot
	for range 10 {
		latest, _ = svc2.Get(context.Background(), "a", Config, true)
		if waitSub(t, fast, Config).Revision != latest.Revision {
			t.Fatal("slow blocked fast")
		}
	}
	if waitSub(t, slow, Config).Revision != latest.Revision {
		t.Fatal("slow did not coalesce to latest")
	}
}

func TestInvalidatedAndRecreatedSnapshotsBlockStaleReads(t *testing.T) {
	hub := &driveevents.Hub{}
	started, proceed := make(chan struct{}), make(chan struct{})
	rel := sync.OnceFunc(func() { close(proceed) })
	defer rel()
	var reads atomic.Int32
	svc := New(hub, func(_ context.Context, _ string, r Resource) (any, error) {
		if r == Config && reads.Add(1) == 2 {
			close(started)
			<-proceed
		}
		return "unchanged", nil
	})
	first := svc.subscribe("a")
	defer first.close()
	initSnap := waitSub(t, first, Config)
	hub.Notify("a", true, driveevents.DriveMetadataChanged)
	<-started
	second := svc.subscribe("a")
	defer second.close()
	if _, ok := second.take()[Config]; ok {
		t.Fatal("new reader received invalidated snapshot")
	}
	rel()
	if cur := waitSub(t, second, Config); cur.Revision != initSnap.Revision || string(cur.Data) != `"unchanged"` {
		t.Fatalf("revalidated = %+v", cur)
	}

	hub2 := &driveevents.Hub{}
	oldStart, oldGo, curStart, curGo := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reads2 atomic.Int32
	svc2 := New(hub2, func(_ context.Context, _ string, r Resource) (any, error) {
		if r == Config {
			if reads2.Add(1) == 1 {
				close(oldStart)
				<-oldGo
				return nil, &LoadError{Status: 404, Err: errors.New("missing")}
			}
			close(curStart)
			<-curGo
		}
		return "recreated", nil
	})
	a := svc2.subscribe("a")
	defer a.close()
	<-oldStart
	hub2.Notify("a", true, driveevents.DriveChanged)
	b := svc2.subscribe("a")
	defer b.close()
	close(oldGo)
	<-curStart
	_, staleA := a.take()[Config]
	_, staleB := b.take()[Config]
	if staleA || staleB {
		t.Fatalf("predating read leaked: a=%v b=%v", staleA, staleB)
	}
	close(curGo)
	if cur := waitSub(t, b, Config); cur.Error != "" || string(cur.Data) != `"recreated"` {
		t.Fatalf("recreated = %+v", cur)
	}
}
