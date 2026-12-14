package generation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/tasklimit"
)

type fakeVideo struct {
	drive    string
	order    int
	steps    catalog.GenerationSteps
	deferred time.Time
}

type fakeStore struct {
	mu      sync.Mutex
	videos  map[string]*fakeVideo
	next    int
	readErr map[string]error
	reads   map[string]int
}

func newFakeStore() *fakeStore {
	return &fakeStore{videos: map[string]*fakeVideo{}, readErr: map[string]error{}, reads: map[string]int{}}
}

func (s *fakeStore) failReads(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.readErr, id)
	} else {
		s.readErr[id] = err
	}
}

func (s *fakeStore) readCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[id]
}

func (s *fakeStore) add(drive, id string, steps catalog.GenerationSteps) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.videos[id] = &fakeVideo{drive: drive, order: s.next, steps: steps}
}

func (s *fakeStore) settle(id string, kind Kind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.videos[id].steps
	switch kind {
	case KindFingerprint:
		st.Fingerprint = false
	case KindMedia:
		st.Media = false
	case KindThumbnail:
		st.Thumbnail = false
	case KindDuration:
		st.Duration = false
	}
}

func (s *fakeStore) deferredUntil(id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.videos[id].deferred
}

func rank(st catalog.GenerationSteps) int {
	switch {
	case st.Media:
		return 0
	case st.Thumbnail:
		return 1
	default:
		return 2
	}
}

func (s *fakeStore) ListDueFingerprints(_ context.Context, driveID string, now time.Time, limit int) ([]string, error) {
	return s.listDue(driveID, now, limit, func(st catalog.GenerationSteps) bool { return st.Fingerprint }), nil
}

func (s *fakeStore) ListDueAssets(_ context.Context, driveID string, _ bool, now time.Time, limit int) ([]string, error) {
	return s.listDue(driveID, now, limit, catalog.GenerationSteps.AssetsDue), nil
}

func (s *fakeStore) listDue(driveID string, now time.Time, limit int, due func(catalog.GenerationSteps) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, v := range s.videos {
		if v.drive == driveID && due(v.steps) && !v.deferred.After(now) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := s.videos[ids[i]], s.videos[ids[j]]
		if rank(a.steps) != rank(b.steps) {
			return rank(a.steps) < rank(b.steps)
		}
		return a.order < b.order
	})
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids
}

func (s *fakeStore) GenerationWork(_ context.Context, id string, _ bool) (*catalog.Video, catalog.GenerationSteps, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[id]++
	if err := s.readErr[id]; err != nil {
		return nil, catalog.GenerationSteps{}, err
	}
	v, ok := s.videos[id]
	if !ok {
		return nil, catalog.GenerationSteps{}, sql.ErrNoRows
	}
	return &catalog.Video{ID: id, DriveID: v.drive, Title: id}, v.steps, nil
}

func (s *fakeStore) CountDueGeneration(_ context.Context, driveID string, _ bool, now time.Time) (catalog.GenerationCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c catalog.GenerationCounts
	for _, v := range s.videos {
		if v.drive != driveID || v.deferred.After(now) {
			continue
		}
		if v.steps.Fingerprint {
			c.Fingerprints++
		}
		if v.steps.Media {
			c.Media++
		}
		if v.steps.Thumbnail {
			c.Thumbnails++
		}
		if v.steps.Duration {
			c.Durations++
		}
		if v.steps.Thumbnail || v.steps.Duration {
			c.Covers++
		}
	}
	return c, nil
}

func (s *fakeStore) DeferGeneration(_ context.Context, id string, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.videos[id].deferred = until
	return nil
}

type previewSwitchStore struct {
	*fakeStore
}

func (s *previewSwitchStore) ListDueAssets(ctx context.Context, driveID string, previews bool, now time.Time, limit int) ([]string, error) {
	if !previews {
		return nil, nil
	}
	return s.fakeStore.ListDueAssets(ctx, driveID, previews, now, limit)
}

func (s *previewSwitchStore) GenerationWork(ctx context.Context, id string, previews bool) (*catalog.Video, catalog.GenerationSteps, error) {
	v, steps, err := s.fakeStore.GenerationWork(ctx, id, previews)
	if err == nil && !previews {
		steps.Media = false
	}
	return v, steps, err
}

type recorder struct {
	store *fakeStore
	mu    sync.Mutex
	calls []string
}

func (r *recorder) step(kind Kind) Step {
	return StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
		r.mu.Lock()
		r.calls = append(r.calls, v.ID+":"+string(kind))
		r.mu.Unlock()
		r.store.settle(v.ID, kind)
		return StepSettled
	})
}

func (r *recorder) steps() Steps {
	return Steps{
		Fingerprint: r.step(KindFingerprint),
		Media:       r.step(KindMedia),
		Thumbnail:   r.step(KindThumbnail),
		Duration:    r.step(KindDuration),
	}
}

func (r *recorder) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

type concurrency struct {
	mu              sync.Mutex
	active, videos  map[string]int
	peak, totalPeak int
	twice           bool
}

func (c *concurrency) enter(v *catalog.Video) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		c.active, c.videos = map[string]int{}, map[string]int{}
	}
	c.active[v.DriveID]++
	c.peak = max(c.peak, c.active[v.DriveID])
	total := 0
	for _, n := range c.active {
		total += n
	}
	c.totalPeak = max(c.totalPeak, total)
	if c.videos[v.ID]++; c.videos[v.ID] > 1 {
		c.twice = true
	}
}

func (c *concurrency) leave(v *catalog.Video) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active[v.DriveID]--
	c.videos[v.ID]--
}

func (c *concurrency) result() (perDrivePeak, totalPeak int, twice bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peak, c.totalPeak, c.twice
}

func startRunner(t *testing.T, cfg Config) *Runner {
	t.Helper()
	if cfg.Pace == 0 {
		cfg.Pace = time.Millisecond
	}
	runner := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return runner
}

func waitIdle(t *testing.T, runner *Runner) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := runner.WaitIdle(ctx); err != nil {
		t.Fatalf("runner did not become idle: %v (status %+v)", err, runner.Status())
	}
}

func callsOf(calls []string, id string) []string {
	var out []string
	for _, call := range calls {
		if strings.HasPrefix(call, id+":") {
			out = append(out, call)
		}
	}
	return out
}

func TestRunnerOrderingRereadAndPreviewToggle(t *testing.T) {
	t.Run("step_order_and_drive_scoping", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "renewal", catalog.GenerationSteps{Media: true})
		store.add("drive", "new", catalog.GenerationSteps{Fingerprint: true, Media: true, Thumbnail: true, Duration: true})
		store.add("drive", "cover", catalog.GenerationSteps{Thumbnail: true})
		store.add("other", "elsewhere", catalog.GenerationSteps{Media: true})
		rec := &recorder{store: store}
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Steps: rec.steps()})
		waitIdle(t, runner)

		calls := rec.log()
		for id, want := range map[string][]string{
			"new":       {"new:fingerprint", "new:media", "new:thumbnail", "new:duration"},
			"renewal":   {"renewal:media"},
			"cover":     {"cover:thumbnail"},
			"elsewhere": nil,
		} {
			if got := callsOf(calls, id); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s calls = %v, want %v", id, got, want)
			}
		}
		if st := runner.Status(); st.State != "idle" || st.Counts.Any() {
			t.Fatalf("status = %+v", st)
		}
	})

	t.Run("rereads_row_before_later_steps", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "dup", catalog.GenerationSteps{Fingerprint: true, Media: true, Thumbnail: true})
		var calls []Kind
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Steps: Steps{
			Fingerprint: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				calls = append(calls, KindFingerprint)
				store.mu.Lock()
				store.videos[v.ID].steps = catalog.GenerationSteps{}
				store.mu.Unlock()
				return StepSettled
			}),
			Media: StepFunc(func(context.Context, *catalog.Video) StepOutcome {
				calls = append(calls, KindMedia)
				return StepSettled
			}),
		}})
		waitIdle(t, runner)
		if !reflect.DeepEqual(calls, []Kind{KindFingerprint}) {
			t.Fatalf("calls = %v, want fingerprint only", calls)
		}
	})

	t.Run("disabling_previews_mid_video_does_not_defer", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "clip", catalog.GenerationSteps{Media: true})
		var previews atomic.Bool
		previews.Store(true)
		started, proceed := make(chan struct{}), make(chan struct{})
		runner := startRunner(t, Config{
			DriveID: "drive", Store: &previewSwitchStore{fakeStore: store},
			PreviewsEnabled: previews.Load, RetryDelay: time.Hour,
			Steps: Steps{Media: StepFunc(func(context.Context, *catalog.Video) StepOutcome {
				close(started)
				<-proceed
				return StepSettled
			})},
		})
		<-started
		previews.Store(false)
		close(proceed)
		waitIdle(t, runner)
		if until := store.deferredUntil("clip"); !until.IsZero() {
			t.Fatalf("unexpected deferral %s after disabling previews", until)
		}
	})
}

func TestFingerprintLaneConcurrencyAndWake(t *testing.T) {
	t.Run("runs_beside_assets_without_slot", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "clip", catalog.GenerationSteps{Media: true})
		store.add("drive", "new", catalog.GenerationSteps{Fingerprint: true})
		mediaStarted, fingerprinted := make(chan struct{}), make(chan struct{})
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Limiter: tasklimit.New(1), Steps: Steps{
			Media: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				close(mediaStarted)
				select {
				case <-fingerprinted:
				case <-time.After(time.Second):
					t.Error("fingerprint waited for media slot")
				}
				store.settle(v.ID, KindMedia)
				return StepSettled
			}),
			Fingerprint: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				<-mediaStarted
				store.settle(v.ID, KindFingerprint)
				close(fingerprinted)
				return StepSettled
			}),
		}})
		waitIdle(t, runner)
		if runner.Status().Counts.Any() {
			t.Fatalf("counts = %+v", runner.Status().Counts)
		}
	})

	t.Run("settled_fingerprint_wakes_asset_lane", func(t *testing.T) {
		store := newFakeStore()
		rec := &recorder{store: store}
		steps := rec.steps()
		origFP := steps.Fingerprint
		steps.Fingerprint = StepFunc(func(ctx context.Context, v *catalog.Video) StepOutcome {
			time.Sleep(20 * time.Millisecond)
			return origFP.Run(ctx, v)
		})
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Steps: steps, PollInterval: time.Hour})
		waitIdle(t, runner)
		store.add("drive", "new", catalog.GenerationSteps{Fingerprint: true, Media: true})
		runner.Wake()
		waitIdle(t, runner)
		if got := rec.log(); !reflect.DeepEqual(got, []string{"new:fingerprint", "new:media"}) {
			t.Fatalf("calls = %v", got)
		}
	})
}

func TestRunnerUnsettledStopsLaterStepsAndDefers(t *testing.T) {
	store := newFakeStore()
	store.add("drive", "broken", catalog.GenerationSteps{Media: true, Thumbnail: true, Duration: true})
	var calls []Kind
	runner := startRunner(t, Config{DriveID: "drive", Store: store, RetryDelay: time.Hour, Steps: Steps{
		Media: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
			calls = append(calls, KindMedia)
			store.settle(v.ID, KindMedia)
			return StepUnsettled
		}),
		Thumbnail: StepFunc(func(context.Context, *catalog.Video) StepOutcome {
			calls = append(calls, KindThumbnail)
			return StepSettled
		}),
		Duration: StepFunc(func(context.Context, *catalog.Video) StepOutcome {
			calls = append(calls, KindDuration)
			return StepSettled
		}),
	}})
	waitIdle(t, runner)
	runner.Wake()
	waitIdle(t, runner)
	if !reflect.DeepEqual(calls, []Kind{KindMedia}) || time.Until(store.deferredUntil("broken")) < 50*time.Minute {
		t.Fatalf("calls=%v deferred=%s", calls, store.deferredUntil("broken"))
	}
}

func TestRunnerCooldownPacingAndUnreadableRows(t *testing.T) {
	t.Run("cooling_drive_releases_slot", func(t *testing.T) {
		store := newFakeStore()
		store.add("cooling", "throttled", catalog.GenerationSteps{Media: true})
		store.add("cooling", "waiting", catalog.GenerationSteps{Media: true})
		store.add("healthy", "clip", catalog.GenerationSteps{Media: true})
		limiter := tasklimit.New(1)
		cooldown := &tasklimit.Cooldown{}
		var mu sync.Mutex
		var calls []string
		cooling := startRunner(t, Config{DriveID: "cooling", Store: store, Limiter: limiter, Cooldown: cooldown, Steps: Steps{
			Media: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				mu.Lock()
				calls = append(calls, v.ID)
				mu.Unlock()
				cooldown.Pause(time.Now(), time.Hour)
				return StepPaused
			}),
		}})
		rec := &recorder{store: store}
		healthy := startRunner(t, Config{DriveID: "healthy", Store: store, Limiter: limiter, Steps: rec.steps()})
		waitIdle(t, healthy)
		if !reflect.DeepEqual(rec.log(), []string{"clip:media"}) {
			t.Fatalf("healthy calls = %v", rec.log())
		}
		deadline := time.Now().Add(time.Second)
		for cooling.Status().State != "cooling" && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		st := cooling.Status()
		mu.Lock()
		defer mu.Unlock()
		if st.State != "cooling" || !cooling.Busy() || st.Counts.Media != 2 || !reflect.DeepEqual(calls, []string{"throttled"}) || !store.deferredUntil("throttled").IsZero() {
			t.Fatalf("cooling status=%+v calls=%v deferred=%v", st, calls, store.deferredUntil("throttled"))
		}
	})

	t.Run("skips_pacing_for_missing_rows", func(t *testing.T) {
		store := newFakeStore()
		for _, id := range []string{"gone-1", "gone-2"} {
			store.add("drive", id, catalog.GenerationSteps{Media: true})
			store.failReads(id, sql.ErrNoRows)
		}
		store.add("drive", "clip", catalog.GenerationSteps{Media: true})
		rec := &recorder{store: store}
		startRunner(t, Config{DriveID: "drive", Store: store, Steps: rec.steps(), Pace: time.Hour})
		deadline := time.Now().Add(2 * time.Second)
		for len(rec.log()) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !reflect.DeepEqual(rec.log(), []string{"clip:media"}) {
			t.Fatalf("calls = %v", rec.log())
		}
	})

	t.Run("waits_for_wake_after_db_read_error", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "clip", catalog.GenerationSteps{Media: true})
		store.failReads("clip", errors.New("database is locked"))
		rec := &recorder{store: store}
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Steps: rec.steps(), PollInterval: time.Hour})
		deadline := time.Now().Add(time.Second)
		for store.readCount("clip") == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(25 * time.Millisecond)
		if store.readCount("clip") != 1 || !runner.Busy() {
			t.Fatalf("reads=%d busy=%v", store.readCount("clip"), runner.Busy())
		}
		store.failReads("clip", nil)
		runner.Wake()
		waitIdle(t, runner)
		if !reflect.DeepEqual(rec.log(), []string{"clip:media"}) {
			t.Fatalf("calls = %v", rec.log())
		}
	})
}

func TestRunnerConcurrencyDeduplicationAndParallelism(t *testing.T) {
	t.Run("cloud_drives_share_slots_one_video_each", func(t *testing.T) {
		store := newFakeStore()
		for _, drive := range []string{"a", "b", "c"} {
			for i := range 3 {
				store.add(drive, fmt.Sprintf("%s-%d", drive, i), catalog.GenerationSteps{Media: true})
			}
		}
		limiter := tasklimit.New(2)
		var c concurrency
		step := StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
			c.enter(v)
			time.Sleep(5 * time.Millisecond)
			c.leave(v)
			store.settle(v.ID, KindMedia)
			return StepSettled
		})
		var runners []*Runner
		for _, drive := range []string{"a", "b", "c"} {
			runners = append(runners, startRunner(t, Config{DriveID: drive, Store: store, Limiter: limiter, Parallelism: 1, Steps: Steps{Media: step}}))
		}
		for _, r := range runners {
			waitIdle(t, r)
		}
		if perDrive, total, _ := c.result(); total != 2 || perDrive != 1 {
			t.Fatalf("total=%d perDrive=%d, want 2/1", total, perDrive)
		}
	})

	t.Run("local_takes_every_slot_and_deduplicates_inflight_video", func(t *testing.T) {
		store := newFakeStore()
		for i := range 9 {
			store.add("local", fmt.Sprintf("clip-%d", i), catalog.GenerationSteps{Fingerprint: true, Media: true})
		}
		var assets, fps concurrency
		runner := startRunner(t, Config{DriveID: "local", Store: store, Limiter: tasklimit.New(3), PollInterval: time.Millisecond, Steps: Steps{
			Fingerprint: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				fps.enter(v)
				time.Sleep(time.Millisecond)
				fps.leave(v)
				store.settle(v.ID, KindFingerprint)
				return StepSettled
			}),
			Media: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				assets.enter(v)
				time.Sleep(10 * time.Millisecond)
				assets.leave(v)
				store.settle(v.ID, KindMedia)
				return StepSettled
			}),
		}})
		for range 5 {
			runner.Wake()
			time.Sleep(3 * time.Millisecond)
		}
		waitIdle(t, runner)
		if peak, _, twice := assets.result(); peak != 3 || twice {
			t.Fatalf("assets peak=%d twice=%v", peak, twice)
		}
		if peak, _, _ := fps.result(); peak != 1 {
			t.Fatalf("fingerprints peak=%d", peak)
		}
	})

	t.Run("dynamic_set_parallelism", func(t *testing.T) {
		store := newFakeStore()
		for i := range 6 {
			store.add("drive", fmt.Sprintf("clip-%d", i), catalog.GenerationSteps{Media: true})
		}
		var c concurrency
		first, gate := make(chan struct{}), make(chan struct{})
		var once sync.Once
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Limiter: tasklimit.New(5), Parallelism: 1, Steps: Steps{
			Media: StepFunc(func(_ context.Context, v *catalog.Video) StepOutcome {
				c.enter(v)
				once.Do(func() { close(first) })
				<-gate
				time.Sleep(10 * time.Millisecond)
				c.leave(v)
				store.settle(v.ID, KindMedia)
				return StepSettled
			}),
		}})
		<-first
		time.Sleep(10 * time.Millisecond)
		if peak, _, _ := c.result(); peak != 1 {
			t.Fatalf("peak before = %d, want 1", peak)
		}
		runner.SetParallelism(2)
		time.Sleep(10 * time.Millisecond)
		close(gate)
		waitIdle(t, runner)
		if peak, _, _ := c.result(); peak != 2 {
			t.Fatalf("peak after = %d, want 2", peak)
		}
	})
}

func TestRunnerPauseStopWakeAndAdmission(t *testing.T) {
	t.Run("admission_denied_leaves_work_due", func(t *testing.T) {
		store := newFakeStore()
		store.add("drive", "clip", catalog.GenerationSteps{Media: true})
		rec := &recorder{store: store}
		runner := startRunner(t, Config{DriveID: "drive", Store: store, Steps: rec.steps(), Admit: func() func() { return nil }})
		time.Sleep(20 * time.Millisecond)
		if len(rec.log()) != 0 || runner.Busy() || runner.Status().Counts.Media != 1 {
			t.Fatalf("calls=%v busy=%v status=%+v", rec.log(), runner.Busy(), runner.Status())
		}
	})

	t.Run("paused_stop_interrupts_all_and_wake_resumes", func(t *testing.T) {
		store := newFakeStore()
		for i := range 3 {
			store.add("local", fmt.Sprintf("clip-%d", i), catalog.GenerationSteps{Media: true})
		}
		var started sync.WaitGroup
		started.Add(3)
		var interrupt atomic.Bool
		interrupt.Store(true)
		runner := startRunner(t, Config{DriveID: "local", Store: store, Limiter: tasklimit.New(3), Paused: true, Steps: Steps{
			Media: StepFunc(func(ctx context.Context, v *catalog.Video) StepOutcome {
				if interrupt.Load() {
					started.Done()
					<-ctx.Done()
					return StepPaused
				}
				store.settle(v.ID, KindMedia)
				return StepSettled
			}),
		}})
		time.Sleep(15 * time.Millisecond)
		if runner.Busy() {
			t.Fatal("paused runner started early")
		}
		runner.Wake()
		started.Wait()
		if len(runner.Status().Active) != 3 || !runner.Stop() {
			t.Fatalf("active=%+v, stop failed", runner.Status().Active)
		}
		waitIdle(t, runner)
		if st := runner.Status(); !st.Paused || len(st.Active) != 0 || st.Counts.Media != 3 {
			t.Fatalf("stopped status = %+v", st)
		}
		interrupt.Store(false)
		runner.Wake()
		waitIdle(t, runner)
		if runner.Status().Counts.Any() {
			t.Fatalf("counts after resume = %+v", runner.Status().Counts)
		}
	})
}
