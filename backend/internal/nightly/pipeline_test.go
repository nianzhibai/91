package nightly

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/scanjob"
)

func TestMaintenanceScansDrivesConcurrentlyBeforeLaterPhases(t *testing.T) {
	for _, mode := range []runMode{runModeScheduled, runModeScanAll} {
		name := "scheduled"
		if mode == runModeScanAll {
			name = "scan-all"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ids := []string{"drive-a", "drive-b", "drive-c"}
			releases := make(map[string]chan struct{}, len(ids))
			for _, id := range ids {
				releases[id] = make(chan struct{})
			}
			started := make(chan string, len(ids))
			waitStarted := make(chan struct{}, 2)
			generationDone := make(chan struct{})
			var completed atomic.Int32
			rec := &recorder{}
			r := New(Config{
				Settings:        newStubSettings(),
				ListScanTargets: func(context.Context) ([]string, error) { return ids, nil },
				RunScan: func(ctx context.Context, id string) scanjob.Result {
					started <- id
					result := scanjob.Result{DriveID: id, State: scanjob.Succeeded, ScannedCount: 7}
					select {
					case <-releases[id]:
						if id == "drive-b" {
							result.State = scanjob.Failed
							result.ErrorCount = 1
							result.Issues = []scanjob.Issue{{Stage: "scan", Message: "provider unavailable"}}
						}
					case <-ctx.Done():
						result.State = scanjob.Canceled
					}
					completed.Add(1)
					return result
				},
				WaitGenerationIdle: func(ctx context.Context) error {
					if got := completed.Load(); got != int32(len(ids)) {
						t.Errorf("queue wait started after %d scans, want %d", got, len(ids))
					}
					waitStarted <- struct{}{}
					select {
					case <-generationDone:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
				RunLocalAssetReconciliation: func(context.Context) (int, error) { rec.push("reconcile"); return 0, nil },
				ListCrawlerDrives:           func(context.Context) []string { return []string{"crawler"} },
				RunCrawlerCrawl:             func(context.Context, string) error { rec.push("crawl"); return nil },
				RunDedupeAssetCleanup:       func(context.Context) error { rec.push("dedupe"); return nil },
			})
			if mode == runModeScanAll {
				if !r.TriggerScanAll() {
					t.Fatal("manual scan was not accepted")
				}
				<-r.trigger
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.runModeLocked(ctx, mode)
			}()
			t.Cleanup(func() { cancel(); <-done })

			seen := make(map[string]bool)
			for range ids {
				select {
				case id := <-started:
					if seen[id] {
						t.Fatalf("duplicate scan for %s", id)
					}
					seen[id] = true
				case <-ctx.Done():
					t.Fatalf("drives did not start concurrently: %v", seen)
				}
			}

			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for i, id := range []string{"drive-b", "drive-c", "drive-a"} {
				close(releases[id])
				for len(r.Status().ScanResults) < i+1 {
					select {
					case <-ticker.C:
					case <-ctx.Done():
						t.Fatalf("completed scan %s was not reported", id)
					}
				}
				status := r.Status()
				result := status.ScanResults[i]
				if !status.Running || result.DriveID != id || result.ScannedCount != 7 {
					t.Fatalf("unexpected progress after %s: %+v", id, status)
				}
				if id == "drive-b" {
					if result.State != scanjob.Failed || result.ErrorCount != 1 || len(result.Issues) != 1 {
						t.Fatalf("failed scan details lost: %+v", result)
					}
				} else if result.State != scanjob.Succeeded {
					t.Fatalf("another drive's failure interrupted %s: %+v", id, result)
				}
			}

			select {
			case <-waitStarted:
			case <-ctx.Done():
				t.Fatal("generation wait did not start after all scans finished")
			}
			if calls := rec.snapshot(); len(calls) != 0 {
				t.Fatalf("later phases ran before generation completed: %v", calls)
			}
			close(generationDone)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("pipeline did not finish")
			}
			status := r.Status()
			if status.Running || status.Outcome != scanjob.Partial || len(status.ScanResults) != len(ids) {
				t.Fatalf("final status = %+v", status)
			}
			want := []string{"reconcile", "dedupe"}
			if mode == runModeScheduled {
				want = []string{"reconcile", "crawl", "dedupe"}
			}
			if calls := rec.snapshot(); !slices.Equal(calls, want) {
				t.Fatalf("later phases = %v, want %v", calls, want)
			}
		})
	}
}

func TestStopMaintenanceWaitsForEveryScanToExit(t *testing.T) {
	for _, mode := range []runMode{runModeScheduled, runModeScanAll} {
		name := "scheduled"
		if mode == runModeScanAll {
			name = "scan-all"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ids := []string{"drive-a", "drive-b", "drive-c"}
			started := make(chan struct{}, len(ids))
			canceled := make(chan struct{}, len(ids))
			releaseCleanup := make(chan struct{})
			rec := &recorder{}
			r := New(Config{
				Settings:        newStubSettings(),
				ListScanTargets: func(context.Context) ([]string, error) { return ids, nil },
				RunScan: func(ctx context.Context, id string) scanjob.Result {
					started <- struct{}{}
					<-ctx.Done()
					canceled <- struct{}{}
					<-releaseCleanup
					return scanjob.Result{DriveID: id, State: scanjob.Canceled}
				},
				WaitGenerationIdle:          func(context.Context) error { rec.push("wait"); return nil },
				RunLocalAssetReconciliation: func(context.Context) (int, error) { rec.push("reconcile"); return 0, nil },
				ListCrawlerDrives:           func(context.Context) []string { rec.push("crawlers"); return nil },
				RunDedupeAssetCleanup:       func(context.Context) error { rec.push("dedupe"); return nil },
			})
			if mode == runModeScanAll {
				if !r.TriggerScanAll() {
					t.Fatal("manual scan was not accepted")
				}
				<-r.trigger
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.runModeLocked(ctx, mode)
			}()
			t.Cleanup(func() { cancel(); <-done })
			var released bool
			t.Cleanup(func() {
				if !released {
					close(releaseCleanup)
				}
			})
			for range ids {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("not all scans started")
				}
			}
			if !r.StopCurrent() {
				t.Fatal("running pipeline was not stopped")
			}
			for range ids {
				select {
				case <-canceled:
				case <-ctx.Done():
					t.Fatal("stop did not cancel every scan")
				}
			}
			if !r.Status().Running || r.TriggerScanAll() {
				t.Fatal("pipeline ownership was released before scans finished cleanup")
			}
			close(releaseCleanup)
			released = true
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("pipeline did not finish after canceled scans exited")
			}
			status := r.Status()
			if status.Running || status.Outcome != scanjob.Canceled || len(status.ScanResults) != len(ids) {
				t.Fatalf("canceled results lost: %+v", status)
			}
			if calls := rec.snapshot(); len(calls) != 0 {
				t.Fatalf("later phases ran after cancellation: %v", calls)
			}
		})
	}
}

func TestNightlyPhase2RunsCrawlersConcurrentlyUpToLimit(t *testing.T) {
	var inFlight, maxInFlight, completed atomic.Int32
	release := make(chan struct{})
	twoRunning := make(chan struct{}, 1)

	r := New(Config{
		Settings:           newStubSettings(),
		CrawlerConcurrency: 2,
		ListScanTargets:    func(context.Context) ([]string, error) { return nil, nil },
		ListCrawlerDrives:  func(context.Context) []string { return []string{"c1", "c2", "c3", "c4"} },
		RunCrawlerCrawl: func(ctx context.Context, id string) error {
			cur := inFlight.Add(1)
			for prev := maxInFlight.Load(); cur > prev; prev = maxInFlight.Load() {
				if maxInFlight.CompareAndSwap(prev, cur) {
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
	go func() { r.runPipeline(context.Background()); close(done) }()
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
	if maxInFlight.Load() != 2 || completed.Load() != 4 {
		t.Fatalf("max=%d completed=%d, want 2 and 4", maxInFlight.Load(), completed.Load())
	}
}

func TestTelegramUploadCoordination(t *testing.T) {
	t.Run("runs without crawlers, waits for generation before dedupe, skipped on scan-all", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		uploads := 0
		waiting, completed, deduped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		r := New(Config{
			Settings: newStubSettings(),
			RunTelegramUpload: func(context.Context) error {
				uploads++
				return nil
			},
			WaitGenerationIdle: func(ctx context.Context) error {
				if uploads == 0 {
					return nil
				}
				select {
				case <-waiting:
					return nil
				default:
					close(waiting)
				}
				select {
				case <-completed:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			RunDedupeAssetCleanup: func(context.Context) error {
				select {
				case <-deduped:
				default:
					close(deduped)
				}
				return nil
			},
		})
		done := make(chan struct{})
		go func() { defer close(done); r.runPipeline(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatal("uploaded resource completion was not awaited")
		}
		select {
		case <-deduped:
			t.Fatal("dedupe ran before uploaded resources completed")
		default:
		}
		close(completed)
		<-done
		select {
		case <-deduped:
		default:
			t.Fatal("dedupe did not run after resource completion")
		}
		if uploads != 1 {
			t.Fatalf("uploads = %d, want 1", uploads)
		}
		r.runScanAllPipeline(context.Background())
		if uploads != 1 {
			t.Fatal("scan-all triggered a TG upload")
		}
	})

	t.Run("failure is reported while cleanup continues and cancel skips upload", func(t *testing.T) {
		cleaned := false
		r := New(Config{
			Settings:              newStubSettings(),
			RunTelegramUpload:     func(context.Context) error { return errors.New("upload failed") },
			RunDedupeAssetCleanup: func(context.Context) error { cleaned = true; return nil },
		})
		r.runPipeline(context.Background())
		if !cleaned || len(r.issues) != 1 || r.issues[0].Stage != "telegram_upload" {
			t.Fatalf("failure handling: cleaned=%v issues=%v", cleaned, r.issues)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r2 := New(Config{
			Settings:          newStubSettings(),
			RunTelegramUpload: func(context.Context) error { t.Fatal("uploaded after cancel"); return nil },
		})
		r2.runPipeline(ctx)
	})
}

func TestScanAllOutcomesAndPhaseErrors(t *testing.T) {
	t.Run("aggregates drive outcomes", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			states []scanjob.State
			want   scanjob.State
		}{
			{"success", []scanjob.State{scanjob.Succeeded}, scanjob.Succeeded},
			{"failure", []scanjob.State{scanjob.Failed}, scanjob.Failed},
			{"partial", []scanjob.State{scanjob.Partial}, scanjob.Partial},
			{"failed+succeeded", []scanjob.State{scanjob.Failed, scanjob.Succeeded}, scanjob.Partial},
			{"canceled", []scanjob.State{scanjob.Canceled}, scanjob.Canceled},
			{"skipped", []scanjob.State{scanjob.Skipped}, scanjob.Skipped},
			{"skipped+succeeded", []scanjob.State{scanjob.Skipped, scanjob.Succeeded}, scanjob.Partial},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ids := make([]string, len(tc.states))
				states := make(map[string]scanjob.State, len(tc.states))
				for i, st := range tc.states {
					id := string(rune('a' + i))
					ids[i] = id
					states[id] = st
				}
				r := New(Config{
					Settings:        newStubSettings(),
					ListScanTargets: func(context.Context) ([]string, error) { return ids, nil },
					RunScan: func(_ context.Context, id string) scanjob.Result {
						return scanjob.Result{DriveID: id, State: states[id], ScannedCount: 7}
					},
				})
				r.TriggerScanAll()
				<-r.trigger
				r.runModeLocked(context.Background(), runModeScanAll)
				status := r.Status()
				if status.Running || status.Queued || status.Outcome != tc.want || len(status.ScanResults) != len(tc.states) {
					t.Fatalf("status = %+v, want outcome %s", status, tc.want)
				}
			})
		}
	})

	t.Run("surfaces phase errors", func(t *testing.T) {
		for _, stage := range []string{"list", "wait", "reconcile", "crawl", "dedupe"} {
			t.Run(stage, func(t *testing.T) {
				boom := errors.New("phase failure")
				r := New(Config{
					Settings: newStubSettings(),
					ListScanTargets: func(context.Context) ([]string, error) {
						if stage == "list" {
							return nil, boom
						}
						return []string{"drive"}, nil
					},
					RunScan: func(context.Context, string) scanjob.Result { return scanjob.Result{State: scanjob.Succeeded} },
					WaitGenerationIdle: func(context.Context) error {
						if stage == "wait" {
							return boom
						}
						return nil
					},
					RunLocalAssetReconciliation: func(context.Context) (int, error) {
						if stage == "reconcile" {
							return 0, boom
						}
						return 0, nil
					},
					ListCrawlerDrives: func(context.Context) []string { return []string{"crawler"} },
					RunCrawlerCrawl: func(context.Context, string) error {
						if stage == "crawl" {
							return boom
						}
						return nil
					},
					RunDedupeAssetCleanup: func(context.Context) error {
						if stage == "dedupe" {
							return boom
						}
						return nil
					},
				})
				mode := runModeScanAll
				if stage == "crawl" {
					mode = runModeScheduled
				} else {
					r.TriggerScanAll()
					<-r.trigger
				}
				r.runModeLocked(context.Background(), mode)
				status := r.Status()
				if status.Outcome != scanjob.Failed && status.Outcome != scanjob.Partial {
					t.Fatalf("error masked: %+v", status)
				}
				if len(status.Issues) != 1 || !strings.Contains(status.Issues[0].Message, boom.Error()) {
					t.Fatalf("issues = %+v", status.Issues)
				}
			})
		}
	})
}

func TestScanAllCancellationResetsOutcomeOnNextRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &recorder{}
	r := New(Config{
		Settings:        newStubSettings(),
		ListScanTargets: func(context.Context) ([]string, error) { return []string{"drive"}, nil },
		RunScan: func(context.Context, string) scanjob.Result {
			cancel()
			return scanjob.Result{DriveID: "drive", State: scanjob.Canceled}
		},
		WaitGenerationIdle:          func(context.Context) error { rec.push("wait"); return nil },
		RunLocalAssetReconciliation: func(context.Context) (int, error) { rec.push("reconcile"); return 0, nil },
		RunDedupeAssetCleanup:       func(context.Context) error { rec.push("dedupe"); return nil },
	})
	r.TriggerScanAll()
	<-r.trigger
	r.runModeLocked(ctx, runModeScanAll)
	if r.Status().Outcome != scanjob.Canceled || len(rec.snapshot()) != 0 {
		t.Fatalf("canceled run status=%+v calls=%v", r.Status(), rec.snapshot())
	}

	r.cfg.RunScan = func(context.Context, string) scanjob.Result {
		return scanjob.Result{DriveID: "drive", State: scanjob.Succeeded}
	}
	r.TriggerScanAll()
	<-r.trigger
	r.runModeLocked(context.Background(), runModeScanAll)
	if status := r.Status(); status.Outcome != scanjob.Succeeded || len(status.ScanResults) != 1 {
		t.Fatalf("stale outcome retained: %+v", status)
	}
}
