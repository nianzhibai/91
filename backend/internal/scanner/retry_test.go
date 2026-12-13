package scanner

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/readretry"
)

func TestScanRateLimitCooldownRetryAndCancel(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	src := &fakeSource{
		entries: map[string][]drives.Entry{
			"root":        {{ID: "limited-dir", Name: "Limited", IsDir: true}, {ID: "healthy", Name: "h.mp4", Size: 123}},
			"limited-dir": {{ID: "limited-file", Name: "l.mp4", Size: 456}},
		},
		errorSequences: map[string][]error{"limited-dir": {&drives.RateLimitError{Provider: "fake", RetryAfter: time.Second}}},
		listCalls:      map[string]int{},
	}
	sc := New(cat, src, []string{".mp4"}, nil, nil)
	var waited time.Duration
	var cooldowns []time.Time
	sc.RetryWait = func(_ context.Context, d time.Duration) error { waited = d; return nil }
	sc.OnCooldown = func(until time.Time) { cooldowns = append(cooldowns, until) }
	res, err := sc.Scan(ctx, "")
	if err != nil || waited != RateLimitCooldown || src.listCalls["limited-dir"] != 2 || sc.RateLimitBudget.UsedRetries() != 1 ||
		len(cooldowns) != 2 || cooldowns[0].IsZero() || !cooldowns[1].IsZero() || res.Stats.Added != 2 {
		t.Fatalf("rate-limit recovery = waited:%s calls:%v cd:%v added:%d err:%v", waited, src.listCalls, cooldowns, res.Stats.Added, err)
	}

	cCtx, cancel := context.WithCancel(ctx)
	cat2, _ := openTestCatalog(t)
	sc2 := New(cat2, &fakeSource{
		entries: map[string][]drives.Entry{"root": {{ID: "before", Name: "c.mp4", Size: 123}, {ID: "lim", Name: "L", IsDir: true}}},
		errors:  map[string]error{"lim": &drives.RateLimitError{Provider: "fake", RetryAfter: time.Second}},
	}, []string{".mp4"}, nil, nil)
	sc2.RetryWait = func(context.Context, time.Duration) error { cancel(); return cCtx.Err() }
	res2, err := sc2.Scan(cCtx, "")
	if !errors.Is(err, context.Canceled) || res2.Stats.Added != 0 {
		t.Fatalf("canceled rate-limit = %+v err=%v", res2, err)
	}
	if _, err := cat2.GetVideo(ctx, "fake-drive-before"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("canceled scan wrote catalog: %v", err)
	}
}

func TestScanRateLimitSharedBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	limited := &drives.RateLimitError{Provider: "fake", RetryAfter: time.Second}
	cat, _ := openTestCatalog(t)
	src := &fakeSource{
		entries:   map[string][]drives.Entry{"root": {{ID: "before", Name: "b.mp4", Size: 123}, {ID: "lim", Name: "L", IsDir: true}, {ID: "later", Name: "R", IsDir: true}}},
		errors:    map[string]error{"lim": limited},
		listCalls: map[string]int{},
	}
	sc := New(cat, src, []string{".mp4"}, nil, nil)
	waits := 0
	sc.RetryWait = func(_ context.Context, d time.Duration) error { waits++; return nil }
	res, err := sc.Scan(ctx, "")
	if !errors.Is(err, ErrRateLimitBudgetExhausted) || waits != RateLimitRetryLimit || src.listCalls["lim"] != RateLimitRetryLimit+1 || src.listCalls["later"] != 0 || res.Stats.Added != 0 {
		t.Fatalf("child exhaustion = waits:%d calls:%v res:%+v err:%v", waits, src.listCalls, res, err)
	}
	if _, err := cat.GetVideo(ctx, "fake-drive-before"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("exhausted scan reconciled catalog: %v", err)
	}

	// Shared across scanners and retained across final deferred retry pass.
	budget := NewRateLimitBudget()
	consume := func(n int) error {
		seq := make([]error, n)
		for i := range seq {
			seq[i] = limited
		}
		s := New(nil, &fakeSource{errorSequences: map[string][]error{"root": seq}}, nil, nil, nil)
		s.RateLimitBudget = budget
		s.RetryWait = func(context.Context, time.Duration) error { return nil }
		_, _, err := s.Discover(ctx, "")
		return err
	}
	must(t, consume(1))
	must(t, consume(2))
	if err := consume(1); !errors.Is(err, ErrRateLimitBudgetExhausted) || budget.UsedRetries() != RateLimitRetryLimit {
		t.Fatalf("shared budget = used:%d err=%v", budget.UsedRetries(), err)
	}
	src2 := &fakeSource{
		entries:        map[string][]drives.Entry{"root": {{ID: "broken", Name: "B", IsDir: true}, {ID: "ok", Name: "ok.mp4", Size: 123}}},
		errorSequences: map[string][]error{"broken": {limited, limited, io.EOF, io.EOF, io.EOF, limited, limited}},
		listCalls:      map[string]int{},
	}
	sc2 := New(nil, src2, []string{".mp4"}, nil, nil)
	sc2.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	if snap, stats, err := sc2.Discover(ctx, ""); !errors.Is(err, ErrRateLimitBudgetExhausted) || src2.listCalls["broken"] != 7 || stats.Scanned != 1 || len(snap.Issues) != 0 {
		t.Fatalf("final-pass rate-limit = calls:%v stats:%+v err=%v", src2.listCalls, stats, err)
	}
}

func TestDiscoveryDefersTransientDirectoryErrorsUntilAfterTraversal(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"network timeout", &url.Error{Op: "Get", URL: "https://example.test", Err: &net.DNSError{IsTimeout: true}}},
		{"deadline exceeded", context.DeadlineExceeded},
		{"connection reset", syscall.ECONNRESET},
		{"truncated EOF", io.ErrUnexpectedEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeSource{
				entries: map[string][]drives.Entry{
					"root":    {{ID: "broken", Name: "S", IsDir: true}, {ID: "broken", Name: "S", IsDir: true}, {ID: "other", Name: "S", IsDir: true}, {ID: "healthy", Name: "H", IsDir: true}},
					"broken":  {{ID: "r1", Name: "r1.mp4", Size: 123}},
					"other":   {{ID: "r2", Name: "r2.mp4", Size: 234}},
					"healthy": {{ID: "r3", Name: "r3.mp4", Size: 345}},
				},
				errorSequences: map[string][]error{"broken": {tt.err, tt.err, tt.err}, "other": {tt.err, tt.err, tt.err}},
				listCalls:      map[string]int{},
			}
			sc := New(nil, src, []string{".mp4"}, nil, nil)
			var waits []time.Duration
			sc.RetryWait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
			sc.OnProgress = func(s Stats) {
				if s.Errors != 0 {
					t.Errorf("deferred error counted as final: %d", s.Errors)
				}
			}
			snap, stats, err := sc.Discover(context.Background(), "")
			wantOrder := []string{"root", "broken", "broken", "broken", "other", "other", "other", "healthy", "broken", "other"}
			if err != nil || !snap.Complete() || !snap.PresenceAuthoritative() || stats.Scanned != 3 ||
				!reflect.DeepEqual(src.order, wantOrder) || !reflect.DeepEqual(waits, []time.Duration{0, time.Second, 0, time.Second}) {
				t.Fatalf("recovered discovery = order:%v waits:%v stats:%+v err:%v", src.order, waits, stats, err)
			}
		})
	}
}

func TestScanFinalDirectoryPassPreservesAncestryAndReconcilesOnce(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	_, err := cat.EnsureTag(ctx, "旅行", "user")
	must(t, err)
	src := &fakeSource{
		entries: map[string][]drives.Entry{
			"root":   {{ID: "parent", Name: "旅行", IsDir: true}, {ID: "healthy", Name: "h.mp4", Size: 123}},
			"parent": {{ID: "broken", Name: "Album", IsDir: true}},
			"broken": {{ID: "child", Name: "Videos", IsDir: true}, {ID: "root", IsDir: true}, {ID: "excluded", Name: "Ex", IsDir: true}},
			"child":  {{ID: "recovered", Name: "r.mp4", Size: 234}},
		},
		errorSequences: map[string][]error{"broken": {io.EOF, io.EOF, io.EOF}},
		listCalls:      map[string]int{},
	}
	src.beforeList = func(ctx context.Context, dirID string) error {
		if dirID == "broken" && src.listCalls[dirID] == 3 {
			if _, err := cat.GetVideo(ctx, "fake-drive-healthy"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("reconciled before final pass: %v", err)
			}
		}
		return nil
	}
	sc := New(cat, src, []string{".mp4"}, []string{"excluded"}, nil)
	sc.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	res, err := sc.Scan(ctx, "")
	if err != nil || len(res.Issues) != 0 || res.Stats.Added != 2 || src.listCalls["root"] != 1 || src.listCalls["excluded"] != 0 {
		t.Fatalf("scan = %+v calls=%v err=%v", res, src.listCalls, err)
	}
	v, err := cat.GetVideo(ctx, "fake-drive-recovered")
	must(t, err)
	if v.ParentID != "child" || !reflect.DeepEqual(v.AncestorDirIDs, []string{"root", "parent", "broken", "child"}) ||
		!reflect.DeepEqual(v.AncestorDirNames, []string{"", "旅行", "Album", "Videos"}) || !reflect.DeepEqual(v.Tags, []string{"旅行"}) {
		t.Fatalf("recovered video = %+v", v)
	}
	if _, excluded := res.Snapshot.ExcludedDirIDs["excluded"]; !excluded {
		t.Fatal("retry pass lost excluded dir protection")
	}
}

func TestDiscoveryDeferredRetryErrorBoundaries(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{
		entries: map[string][]drives.Entry{
			"root":   {{ID: "parent", Name: "P", IsDir: true}},
			"parent": {{ID: "child", Name: "C", IsDir: true}, {ID: "child", Name: "C", IsDir: true}, {ID: "sib", Name: "s.mp4", Size: 123}},
		},
		errorSequences: map[string][]error{"parent": {io.EOF, io.EOF, io.EOF}},
		errors:         map[string]error{"child": io.ErrUnexpectedEOF},
		listCalls:      map[string]int{},
	}
	sc := New(nil, src, []string{".mp4"}, nil, nil)
	sc.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	snap, stats, err := sc.Discover(ctx, "")
	if err != nil || src.listCalls["parent"] != 4 || src.listCalls["child"] != readretry.MaxRetries+1 ||
		stats.Errors != 1 || len(snap.Issues) != 1 || snap.Issues[0].DirID != "child" || snap.PresenceAuthoritative() {
		t.Fatalf("final pass = calls:%v stats:%+v snap:%+v err=%v", src.listCalls, stats, snap, err)
	}
	if _, failed := snap.FailedDirIDs["parent"]; failed {
		t.Fatal("recovered parent retained in FailedDirIDs")
	}
	if _, failed := snap.FailedDirIDs["child"]; !failed {
		t.Fatal("failed child not protected")
	}

	certErr := x509.UnknownAuthorityError{Cert: &x509.Certificate{}}
	for _, tt := range []struct {
		name     string
		failures []error
		wantErr  error
	}{
		{"permanent after deferral", []error{io.EOF, io.EOF, io.EOF, fs.ErrNotExist}, fs.ErrNotExist},
		{"exhausted retries", []error{io.EOF, io.EOF, io.EOF, io.EOF, io.EOF, syscall.ECONNRESET}, syscall.ECONNRESET},
		{"missing dir", []error{fs.ErrNotExist}, fs.ErrNotExist},
		{"certificate", []error{certErr}, certErr},
	} {
		s := &fakeSource{
			entries:        map[string][]drives.Entry{"root": {{ID: "broken", Name: "B", IsDir: true}, {ID: "ok", Name: "ok.mp4", Size: 123}}},
			errorSequences: map[string][]error{"broken": tt.failures},
			listCalls:      map[string]int{},
		}
		sc := New(nil, s, []string{".mp4"}, nil, nil)
		sc.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		if snap, stats, err := sc.Discover(ctx, ""); err != nil || s.listCalls["broken"] != len(tt.failures) || stats.Errors != 1 || !errors.Is(snap.Issues[0].Err, tt.wantErr) {
			t.Fatalf("%s = calls:%v stats:%+v issues:%v err:%v", tt.name, s.listCalls, stats, snap.Issues, err)
		}
	}
}

func TestDiscoveryRetriesStartingDirectoryOnceAtEnd(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		failures := []error{io.EOF, io.EOF, io.EOF}
		if !recovers {
			failures = append(failures, io.EOF, io.EOF, io.EOF)
		}
		src := &fakeSource{
			entries:        map[string][]drives.Entry{"selected": {{ID: "v", Name: "v.mp4", Size: 123}}},
			errorSequences: map[string][]error{"selected": failures},
			listCalls:      map[string]int{},
		}
		sc := New(nil, src, []string{".mp4"}, nil, nil)
		sc.RetryWait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		snap, stats, err := sc.Discover(context.Background(), "selected")
		if recovers && (err != nil || src.listCalls["selected"] != 4 || !snap.PresenceAuthoritative() || stats.Scanned != 1) {
			t.Fatalf("root recovery = calls:%v snap:%+v err=%v", src.listCalls, snap, err)
		}
		if !recovers && (!errors.Is(err, io.EOF) || src.listCalls["selected"] != 6 || snap.PresenceAuthoritative()) {
			t.Fatalf("unreadable root = calls:%v snap:%+v err=%v", src.listCalls, snap, err)
		}
	}
}

func TestScanDiscoveryCancellationDoesNotReconcile(t *testing.T) {
	for _, mode := range []string{"initial_backoff", "final_request", "final_backoff"} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cat, _ := openTestCatalog(t)
		src := &fakeSource{
			entries:   map[string][]drives.Entry{"root": {{ID: "broken", Name: "B", IsDir: true}, {ID: "healthy", Name: "h.mp4", Size: 123}}},
			errors:    map[string]error{"broken": io.ErrUnexpectedEOF},
			listCalls: map[string]int{},
		}
		src.beforeList = func(ctx context.Context, dirID string) error {
			if mode == "final_request" && dirID == "broken" && src.listCalls[dirID] == 3 {
				cancel()
			}
			return ctx.Err()
		}
		sc := New(cat, src, []string{".mp4"}, nil, nil)
		sc.RetryWait = func(ctx context.Context, delay time.Duration) error {
			if mode == "initial_backoff" && delay > 0 {
				cancel()
				return readretry.Wait(ctx, delay)
			}
			if mode == "final_backoff" && src.listCalls["broken"] == 5 && delay > 0 {
				cancel()
			}
			return ctx.Err()
		}
		res, err := sc.Scan(ctx, "")
		if !errors.Is(err, context.Canceled) || res.Stats.Added != 0 || len(res.Issues) != 0 ||
			(mode == "initial_backoff" && len(res.Snapshot.FailedDirIDs) != 0) {
			t.Fatalf("canceled (%s) = %+v err=%v", mode, res, err)
		}
		if _, err := cat.GetVideo(context.Background(), "fake-drive-healthy"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("canceled discovery reconciled catalog: %v", err)
		}
	}
}
