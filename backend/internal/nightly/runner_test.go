package nightly

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/scanjob"
)

type stubSettings struct {
	mu sync.Mutex
	kv map[string]string
}

func newStubSettings() *stubSettings { return &stubSettings{kv: make(map[string]string)} }

func (s *stubSettings) GetSetting(_ context.Context, key, def string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.kv[key]; ok {
		return v, nil
	}
	return def, nil
}

func (s *stubSettings) SetSetting(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kv[key] = value
	return nil
}

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) push(s string) {
	r.mu.Lock()
	r.calls = append(r.calls, s)
	r.mu.Unlock()
}

func (r *recorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func TestScheduleConfigAndAtomicUpdate(t *testing.T) {
	for _, hour := range []int{0, -1, 25} {
		if r := New(Config{CronHour: hour, Settings: newStubSettings()}); r.cfg.CronHour != 1 {
			t.Fatalf("CronHour(%d) fell back to %d, want 1", hour, r.cfg.CronHour)
		}
	}

	r := New(Config{CronHour: 8, StartTime: "00:15", Timezone: "Etc/UTC", Settings: newStubSettings()})
	if r.StartTime() != "00:15" || r.cfg.CronHour != 0 || r.cfg.CronMinute != 15 {
		t.Fatalf("midnight schedule = %q (%02d:%02d), want 00:15", r.StartTime(), r.cfg.CronHour, r.cfg.CronMinute)
	}

	if err := r.UpdateStartTime("23:45"); err != nil || r.StartTime() != "23:45" {
		t.Fatalf("UpdateStartTime(23:45) = %q, %v", r.StartTime(), err)
	}
	if err := r.UpdateStartTime("24:00"); err == nil || r.StartTime() != "23:45" {
		t.Fatalf("invalid UpdateStartTime mutated state: %q, %v", r.StartTime(), err)
	}

	if err := r.UpdateSchedule("02:30", "Asia/Shanghai", true); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	if start, tz := r.Schedule(); start != "02:30" || tz != "Asia/Shanghai" || !r.Disabled() {
		t.Fatalf("schedule = %s %s disabled=%v", start, tz, r.Disabled())
	}
	if err := r.UpdateSchedule("03:45", "Mars/Olympus", false); err == nil {
		t.Fatal("invalid timezone update succeeded")
	}
	if start, tz := r.Schedule(); start != "02:30" || tz != "Asia/Shanghai" || !r.Disabled() {
		t.Fatalf("rejected update partially mutated schedule: %s %s disabled=%v", start, tz, r.Disabled())
	}
}

func TestNaturalScheduleTimezoneAndDisable(t *testing.T) {
	settings := newStubSettings()
	now := time.Date(2026, 5, 26, 18, 14, 0, 0, time.UTC) // 02:14 Asia/Shanghai on 2026-05-27
	var runs atomic.Int32
	r := New(Config{
		Settings:  settings,
		StartTime: "02:15",
		Timezone:  "Asia/Shanghai",
		Now:       func() time.Time { return now },
		ListScanTargets: func(context.Context) ([]string, error) {
			runs.Add(1)
			return nil, nil
		},
	})

	// Before configured minute: does not run.
	r.tryNaturalRun(context.Background())
	if runs.Load() != 0 {
		t.Fatalf("ran before configured minute: %d", runs.Load())
	}

	// At 02:15 Asia/Shanghai: runs once and persists schedule-local calendar date 2026-05-27.
	now = now.Add(time.Minute)
	r.tryNaturalRun(context.Background())
	if runs.Load() != 1 {
		t.Fatalf("runs at configured minute = %d, want 1", runs.Load())
	}
	if got, _ := settings.GetSetting(context.Background(), settingLastRunDate, ""); got != "2026-05-27" {
		t.Fatalf("last_run_date = %q, want 2026-05-27", got)
	}
	// Repeat on same calendar date is blocked.
	r.tryNaturalRun(context.Background())
	if runs.Load() != 1 {
		t.Fatalf("ran twice on same calendar date: %d", runs.Load())
	}

	// Next day while disabled: skips natural run without consuming last_run_date,
	// still accepts manual ScanAll, and resumes natural run once re-enabled.
	now = now.Add(24 * time.Hour)
	if err := r.UpdateSchedule("02:15", "Asia/Shanghai", true); err != nil {
		t.Fatal(err)
	}
	r.tryNaturalRun(context.Background())
	if runs.Load() != 1 {
		t.Fatalf("natural run fired while disabled: %d", runs.Load())
	}
	if got, _ := settings.GetSetting(context.Background(), settingLastRunDate, ""); got != "2026-05-27" {
		t.Fatalf("disabled schedule updated last_run_date to %q", got)
	}
	if !r.TriggerScanAll() {
		t.Fatal("disabled schedule rejected manual scan-all")
	}
	r.runModeLocked(context.Background(), <-r.trigger)
	if runs.Load() != 2 {
		t.Fatalf("manual scan-all did not execute while disabled: %d", runs.Load())
	}
	if err := r.UpdateSchedule("02:15", "Asia/Shanghai", false); err != nil {
		t.Fatal(err)
	}
	r.tryNaturalRun(context.Background())
	if runs.Load() != 3 {
		t.Fatalf("re-enabled schedule did not run: %d", runs.Load())
	}
}

func TestRunModeLockedDropsOverlappingRuns(t *testing.T) {
	var started atomic.Int32
	releaseFirst := make(chan struct{})
	r := New(Config{
		Settings: newStubSettings(),
		ListScanTargets: func(context.Context) ([]string, error) {
			started.Add(1)
			<-releaseFirst
			return nil, nil
		},
		WaitGenerationIdle: func(context.Context) error { return nil },
	})

	go r.runModeLocked(context.Background(), runModeScheduled)
	for started.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	r.runModeLocked(context.Background(), runModeScheduled)
	if started.Load() != 1 {
		t.Fatalf("overlapping run should be dropped; started=%d", started.Load())
	}
	close(releaseFirst)
}

func TestTriggerScanAllConcurrencyAndStopQueued(t *testing.T) {
	r := New(Config{Settings: newStubSettings()})
	const callers = 16
	start := make(chan struct{})
	results := make(chan bool, callers)
	for range callers {
		go func() {
			<-start
			results <- r.TriggerScanAll()
		}()
	}
	close(start)

	accepted := 0
	for range callers {
		if <-results {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted triggers = %d, want 1", accepted)
	}
	if got := r.Status(); got.State != "queued" || got.Running || !got.Queued {
		t.Fatalf("status = %#v, want queued", got)
	}
	if !r.StopCurrent() {
		t.Fatal("StopCurrent should drop queued trigger")
	}
	if got := r.Status(); got.State != "idle" || got.Running || got.Queued {
		t.Fatalf("status after StopCurrent = %#v, want idle", got)
	}
	if !r.TriggerScanAll() {
		t.Fatal("TriggerScanAll should accept a new request after dropping queued trigger")
	}
}

func TestStatusTracksQueuedRunningAndFinished(t *testing.T) {
	blockScan := make(chan struct{})
	scanStarted := make(chan struct{})
	var startedOnce sync.Once
	r := New(Config{
		Settings:        newStubSettings(),
		ListScanTargets: func(context.Context) ([]string, error) { return []string{"drive"}, nil },
		RunScan: func(context.Context, string) scanjob.Result {
			startedOnce.Do(func() { close(scanStarted) })
			<-blockScan
			return scanjob.Result{State: scanjob.Succeeded}
		},
	})

	if got := r.Status(); got.State != "idle" || got.Running || got.Queued {
		t.Fatalf("initial status = %#v, want idle", got)
	}
	if !r.TriggerScanAll() {
		t.Fatal("TriggerScanAll should queue a manual run")
	}
	if got := r.Status(); got.State != "queued" || got.Running || !got.Queued {
		t.Fatalf("queued status = %#v, want queued", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	select {
	case <-scanStarted:
	case <-time.After(time.Second):
		t.Fatal("pipeline did not start")
	}
	if got := r.Status(); got.State != "running" || !got.Running || got.Queued || got.StartedAt.IsZero() {
		t.Fatalf("running status = %#v, want running", got)
	}
	if r.TriggerScanAll() {
		t.Fatal("TriggerScanAll during a run should be ignored")
	}

	close(blockScan)
	deadline := time.After(time.Second)
	for {
		if got := r.Status(); !got.Running && !got.Queued && !got.LastFinishedAt.IsZero() {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("status did not finish; got=%#v", r.Status())
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestRunPipelinePhaseOrderAndScanAllBoundaries(t *testing.T) {
	newRecorded := func(targets, crawlers []string, reconciled int, settings *stubSettings, rec *recorder) *Runner {
		return New(Config{
			Settings: settings,
			Now:      func() time.Time { return time.Date(2026, 5, 27, 1, 5, 0, 0, time.UTC) },
			ListScanTargets: func(context.Context) ([]string, error) {
				rec.push("list-scan")
				return targets, nil
			},
			RunScan: func(_ context.Context, id string) scanjob.Result {
				rec.push("scan:" + id)
				return scanjob.Result{State: scanjob.Succeeded}
			},
			WaitGenerationIdle: func(context.Context) error {
				rec.push("wait-idle")
				return nil
			},
			RunLocalAssetReconciliation: func(context.Context) (int, error) {
				rec.push("asset-reconciliation")
				return reconciled, nil
			},
			ListCrawlerDrives: func(context.Context) []string {
				rec.push("list-crawler")
				return crawlers
			},
			RunCrawlerCrawl: func(_ context.Context, id string) error {
				rec.push("crawl:" + id)
				return nil
			},
			RunDedupeAssetCleanup: func(context.Context) error {
				rec.push("dedupe-cleanup")
				return nil
			},
		})
	}

	t.Run("scheduled full pipeline", func(t *testing.T) {
		rec, settings := &recorder{}, newStubSettings()
		r := newRecorded([]string{"drive-a", "drive-b"}, []string{"sp-1"}, 2, settings, rec)
		r.runModeLocked(context.Background(), runModeScheduled)
		got := rec.snapshot()
		if len(got) >= 3 {
			slices.Sort(got[1:3])
		}
		want := []string{
			"list-scan", "scan:drive-a", "scan:drive-b", "wait-idle",
			"asset-reconciliation", "wait-idle", "list-crawler", "crawl:sp-1", "wait-idle", "dedupe-cleanup",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
		if last, _ := settings.GetSetting(context.Background(), settingLastRunDate, ""); last != "2026-05-27" {
			t.Fatalf("last_run_date = %q, want 2026-05-27", last)
		}
	})

	t.Run("scheduled without scan targets or crawlers", func(t *testing.T) {
		rec := &recorder{}
		r := newRecorded(nil, nil, 0, newStubSettings(), rec)
		r.runPipeline(context.Background())
		want := []string{"list-scan", "wait-idle", "asset-reconciliation", "list-crawler", "wait-idle", "dedupe-cleanup"}
		if got := rec.snapshot(); !slices.Equal(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
	})

	t.Run("scan-all skips crawlers and preserves last run date", func(t *testing.T) {
		rec, settings := &recorder{}, newStubSettings()
		r := newRecorded([]string{"drive-a", "drive-b"}, []string{"crawler-a"}, 1, settings, rec)
		if !r.TriggerScanAll() {
			t.Fatal("TriggerScanAll rejected")
		}
		mode := <-r.trigger
		if mode != runModeScanAll {
			t.Fatalf("queued mode = %v, want scan-all", mode)
		}
		r.runModeLocked(context.Background(), mode)
		got := rec.snapshot()
		if len(got) >= 3 {
			slices.Sort(got[1:3])
		}
		want := []string{"list-scan", "scan:drive-a", "scan:drive-b", "wait-idle", "asset-reconciliation", "wait-idle", "dedupe-cleanup"}
		if !slices.Equal(got, want) {
			t.Fatalf("calls = %v, want %v", got, want)
		}
		if last, _ := settings.GetSetting(context.Background(), settingLastRunDate, ""); last != "" {
			t.Fatalf("scan-all consumed scheduled nightly date: %q", last)
		}
	})
}
