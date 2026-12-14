package tasklimit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitPending(t *testing.T, l *Limiter, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		n := len(l.waiters)
		l.mu.Unlock()
		if n == count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("did not reach %d pending tasks", count)
}

func take(t *testing.T, ch <-chan func()) func() {
	t.Helper()
	select {
	case release := <-ch:
		return release
	case <-time.After(time.Second):
		t.Fatal("task did not acquire a slot")
		return nil
	}
}

func TestLimitResizePreservesRunningTasksAndFIFO(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := New(1)
	first, _ := l.Acquire(ctx, "")
	defer first()
	waiting := []chan func(){make(chan func(), 1), make(chan func(), 1), make(chan func(), 1)}
	for i, ch := range waiting {
		go func() {
			if release, err := l.Acquire(ctx, ""); err == nil {
				ch <- release
			}
		}()
		waitPending(t, l, i+1)
	}
	l.SetLimit(2)
	second := take(t, waiting[0])
	defer second()
	l.SetLimit(1)
	first()
	first() // Duplicate release must not admit another task.
	l.mu.Lock()
	active, pending := l.active, len(l.waiters)
	l.mu.Unlock()
	if active != 1 || pending != 2 {
		t.Fatalf("after shrink/release: active=%d pending=%d", active, pending)
	}
	second()
	take(t, waiting[1])()
	take(t, waiting[2])()
}

func TestCancellationRemovesWaiterAndDoesNotLeakRacingGrant(t *testing.T) {
	for i := range 100 {
		l := New(1)
		first, _ := l.Acquire(context.Background(), "")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			release, err := l.Acquire(ctx, "")
			if release != nil {
				release()
			}
			done <- err
		}()
		waitPending(t, l, 1)
		if i%2 == 0 {
			cancel()
			first()
		} else {
			first()
			cancel()
		}
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		l.mu.Lock()
		active, pending := l.active, len(l.waiters)
		l.mu.Unlock()
		if active != 0 || pending != 0 {
			t.Fatalf("leaked capacity: active=%d pending=%d", active, pending)
		}
	}
}

func TestAggregateConcurrency(t *testing.T) {
	l := New(3)
	var active, peak atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := l.Acquire(context.Background(), "")
			if err != nil {
				t.Error(err)
				return
			}
			n := active.Add(1)
			for p := peak.Load(); n > p; p = peak.Load() {
				if peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			active.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if peak.Load() != 3 {
		t.Fatalf("peak=%d, want 3", peak.Load())
	}
}

func TestFreeSlotGoesToTheOwnerHoldingFewest(t *testing.T) {
	ctx := context.Background()
	l := New(3)
	var local []func()
	for range 3 {
		release, err := l.Acquire(ctx, "local")
		if err != nil {
			t.Fatal(err)
		}
		local = append(local, release)
	}
	localNext, cloud := make(chan func(), 1), make(chan func(), 1)
	go func() {
		if release, err := l.Acquire(ctx, "local"); err == nil {
			localNext <- release
		}
	}()
	waitPending(t, l, 1)
	go func() {
		if release, err := l.Acquire(ctx, "cloud"); err == nil {
			cloud <- release
		}
	}()
	waitPending(t, l, 2)

	local[0]()
	releaseCloud := take(t, cloud)
	l.mu.Lock()
	pending := len(l.waiters)
	l.mu.Unlock()
	if pending != 1 {
		t.Fatalf("pending = %d, want local task still waiting", pending)
	}
	local[1]()
	take(t, localNext)()
	releaseCloud()
	local[2]()
}

func TestCooldownAndAcquireAfter(t *testing.T) {
	t.Run("pause never shortens and wait follows extension", func(t *testing.T) {
		var c Cooldown
		now := time.Now()
		long := c.Pause(now, time.Hour)
		if got := c.Pause(now, time.Minute); !got.Equal(long) {
			t.Fatalf("shorter pause ended at %s, want %s", got, long)
		}
		if until, ok := c.Until(now); !ok || !until.Equal(long) {
			t.Fatalf("Until = %s/%v, want %s/true", until, ok, long)
		}
		if _, ok := c.Until(long); ok {
			t.Fatal("cooldown still active at its end")
		}

		var w Cooldown
		start := time.Now()
		w.Pause(start, 20*time.Millisecond)
		go func() {
			time.Sleep(5 * time.Millisecond)
			w.Pause(time.Now(), 60*time.Millisecond)
		}()
		if err := w.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
			t.Fatalf("Wait returned after %s, before extended cooldown ended", elapsed)
		}
	})

	t.Run("cooling drive does not occupy shared slot", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		limiter := New(1)
		var cooling, healthy Cooldown
		cooling.Pause(time.Now(), time.Minute)
		done := make(chan error, 1)
		go func() {
			release, err := limiter.AcquireAfter(ctx, "cooling", &cooling)
			if err == nil {
				release()
			}
			done <- err
		}()
		healthyCtx, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		release, err := limiter.AcquireAfter(healthyCtx, "healthy", &healthy)
		if err != nil {
			t.Fatalf("cooling drive blocked healthy drive: %v", err)
		}
		release()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cooling acquire = %v, want context canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("cooldown wait did not cancel")
		}
	})

	t.Run("returns slot when cooldown starts while waiting", func(t *testing.T) {
		limiter := New(1)
		holder, err := limiter.Acquire(context.Background(), "holder")
		if err != nil {
			t.Fatal(err)
		}
		var c Cooldown
		acquired := make(chan func(), 1)
		go func() {
			if release, err := limiter.AcquireAfter(context.Background(), "drive", &c); err == nil {
				acquired <- release
			}
		}()
		waitPending(t, limiter, 1)
		c.Pause(time.Now(), 50*time.Millisecond)
		holder()

		other, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer stop()
		release, err := limiter.Acquire(other, "other")
		if err != nil {
			t.Fatalf("cooling task kept slot: %v", err)
		}
		release()
		take(t, acquired)()
	})
}
