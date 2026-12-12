package nightly

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestNightlyPhase2RunsCrawlersConcurrentlyUpToLimit(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var completed atomic.Int32
	release := make(chan struct{})
	twoRunning := make(chan struct{}, 1)

	r := New(Config{
		Settings:           newStubSettings(),
		CrawlerConcurrency: 2,
		ListScanTargets:    func(context.Context) ([]string, error) { return nil, nil },
		ListCrawlerDrives:  func(context.Context) []string { return []string{"c1", "c2", "c3", "c4"} },
		RunCrawlerCrawl: func(ctx context.Context, id string) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				select {
				case twoRunning <- struct{}{}:
				default:
				}
			}
			defer inFlight.Add(-1)
			if id == "c1" || id == "c2" {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			completed.Add(1)
			return nil
		},
	})

	done := make(chan struct{})
	go func() {
		r.runPipeline(context.Background())
		close(done)
	}()

	select {
	case <-twoRunning:
	case <-time.After(2 * time.Second):
		t.Fatal("Phase 2 did not reach concurrency 2")
	}
	close(release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline did not finish")
	}
	if maxInFlight.Load() != 2 {
		t.Fatalf("max concurrent crawlers = %d, want 2", maxInFlight.Load())
	}
	if completed.Load() != 4 {
		t.Fatalf("completed crawlers = %d, want 4", completed.Load())
	}
}
