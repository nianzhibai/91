package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/proxy"
)

func TestDriveCredentialLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("preserves skip dirs and blocks stale remounted lease", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		if err := cat.UpsertDrive(ctx, &catalog.Drive{
			ID: "pikpak-main", Kind: "pikpak", Name: "PikPak", RootID: "root", SkipDirIDs: []string{"old-dir"},
			Credentials: map[string]string{"access_token": "old-a", "refresh_token": "old-r"}, Status: "ok",
		}); err != nil {
			t.Fatal(err)
		}
		if err := cat.SetDriveSkipDirIDs(ctx, "pikpak-main", []string{"latest-dir"}); err != nil {
			t.Fatal(err)
		}
		app := &App{cat: cat}
		staleLease := app.beginDriveCredentialLease("pikpak-main")
		activeLease := app.beginDriveCredentialLease("pikpak-main")
		app.persistDriveCredentials(activeLease, map[string]string{"access_token": "active-a", "refresh_token": "active-r"})
		app.persistDriveCredentials(staleLease, map[string]string{"access_token": "stale-a", "refresh_token": "stale-r"})

		got, err := cat.GetDrive(ctx, "pikpak-main")
		if err != nil || len(got.SkipDirIDs) != 1 || got.SkipDirIDs[0] != "latest-dir" ||
			got.Credentials["access_token"] != "active-a" || got.Credentials["refresh_token"] != "active-r" {
			t.Fatalf("drive = %+v err=%v", got, err)
		}
	})

	t.Run("rejects late refresh after admin credential replacement", func(t *testing.T) {
		for _, tc := range []struct {
			kind, key, initial, refreshed, adminVal, late string
		}{
			{"onedrive", "refresh_token", "old-refresh", "refreshed-token", "admin-refresh", "late-refresh"},
			{"yun139", "authorization", "initial", "refreshed", "administrator", "late-refresh"},
		} {
			cat, _ := openTestCatalog(t)
			drv := &catalog.Drive{ID: tc.kind, Kind: tc.kind, Name: tc.kind, RootID: "root", Credentials: map[string]string{tc.key: tc.initial}}
			if err := cat.UpsertDrive(ctx, drv); err != nil {
				t.Fatal(err)
			}
			app := &App{cat: cat}
			lease := app.beginDriveCredentialLease(drv.ID)
			configureDriveCredentialLease(lease, drv)
			app.persistDriveCredentials(lease, map[string]string{tc.key: tc.refreshed})
			if got, err := cat.GetDrive(ctx, drv.ID); err != nil || got.Credentials[tc.key] != tc.refreshed {
				t.Fatalf("%s refresh not persisted: %+v err=%v", tc.kind, got, err)
			}
			if err := cat.PatchDriveCredentials(ctx, drv.ID, map[string]string{tc.key: tc.adminVal}); err != nil {
				t.Fatal(err)
			}
			app.persistDriveCredentials(lease, map[string]string{tc.key: tc.late})
			if got, err := cat.GetDrive(ctx, drv.ID); err != nil || got.Credentials[tc.key] != tc.adminVal {
				t.Fatalf("%s late refresh overwrote admin: %+v err=%v", tc.kind, got, err)
			}
		}
	})
}

func TestListDriveDirChildrenStatusAndAttachErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	const attachErr = "pikpak error_code=4126 error=invalid_grant"
	for _, d := range []*catalog.Drive{
		{ID: "attached", Kind: "fake", Name: "Fake", RootID: "root", Status: "ok"},
		{ID: "attach-failed", Kind: "pikpak", Name: "PikPak", Status: "error", LastError: attachErr},
		{ID: "detached", Kind: "pikpak", Name: "Detached", Status: "disconnected"},
	} {
		if err := cat.UpsertDrive(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	drv := &serverListResultDrive{err: errors.New("token expired")}
	reg := proxy.NewRegistry()
	reg.Set("attached", drv)
	app := &App{cat: cat, registry: reg}

	if _, err := app.listDriveDirChildren(ctx, "attached", ""); err == nil {
		t.Fatal("expected provider error")
	}
	if got, err := cat.GetDrive(ctx, "attached"); err != nil || got.Status != "error" || !strings.Contains(got.LastError, "token expired") {
		t.Fatalf("after error: %+v err=%v", got, err)
	}
	drv.err = nil
	drv.entries = []drives.Entry{{ID: "folder-id", Name: "Movies", IsDir: true}, {ID: "file-id", Name: "clip.mp4"}}
	children, err := app.listDriveDirChildren(ctx, "attached", "")
	if err != nil || len(children) != 1 || children[0].ID != "folder-id" {
		t.Fatalf("recovered children = %+v err=%v", children, err)
	}
	if got, err := cat.GetDrive(ctx, "attached"); err != nil || got.Status != "ok" || got.LastError != "" {
		t.Fatalf("after recovery: %+v err=%v", got, err)
	}

	if _, err := app.listDriveDirChildren(ctx, "attach-failed", ""); err == nil || !strings.Contains(err.Error(), attachErr) {
		t.Fatalf("attach-failed err = %v", err)
	}
	if got, _ := cat.GetDrive(ctx, "attach-failed"); got.Status != "error" || got.LastError != attachErr {
		t.Fatalf("original attach error overwritten: %+v", got)
	}
	if _, err := app.listDriveDirChildren(ctx, "detached", ""); err == nil {
		t.Fatal("detached drive succeeded")
	}
	if got, _ := cat.GetDrive(ctx, "detached"); got.Status != "error" || !strings.Contains(got.LastError, "not attached") {
		t.Fatalf("detached error not recorded: %+v", got)
	}
}

type directoryRetryDrive struct {
	serverFakeDrive
	read func(context.Context, string) ([]drives.Entry, error)
}

func (d *directoryRetryDrive) List(ctx context.Context, parent string) ([]drives.Entry, error) {
	return d.read(ctx, parent)
}

type directoryRetryFastDrive struct{ *directoryRetryDrive }

func (d *directoryRetryFastDrive) List(context.Context, string) ([]drives.Entry, error) {
	return nil, errors.New("directory browser must use fast path")
}
func (d *directoryRetryFastDrive) ListDirsOnly(ctx context.Context, parent string) ([]drives.Entry, error) {
	return d.read(ctx, parent)
}

func TestDirectoryBrowserRetriesReads(t *testing.T) {
	t.Parallel()
	for _, fast := range []bool{false, true} {
		for _, outcome := range []string{"recovery", "exhausted", "permanent", "canceled"} {
			name := map[bool]string{false: "list/", true: "fast/"}[fast] + outcome
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cat, _ := openTestCatalog(t)
				if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "drive-id", Kind: "fake", Name: "Test", Status: "ok"}); err != nil {
					t.Fatal(err)
				}
				calls := 0
				var times []time.Time
				permanent := errors.New("access denied")
				drv := &directoryRetryDrive{read: func(ctx context.Context, parent string) ([]drives.Entry, error) {
					calls++
					times = append(times, time.Now())
					if parent != "folder" {
						t.Errorf("parent = %s", parent)
					}
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 45*time.Second {
						t.Error("missing bounded browse deadline")
					}
					switch outcome {
					case "permanent":
						return nil, permanent
					case "canceled":
						cancel()
					}
					if calls == 1 || outcome == "exhausted" {
						return nil, io.ErrUnexpectedEOF
					}
					return []drives.Entry{{ID: "child", Name: "Child", IsDir: true}, {ID: "file", Name: "clip.mp4"}}, nil
				}}
				reg := proxy.NewRegistry()
				if fast {
					reg.Set("drive-id", &directoryRetryFastDrive{drv})
				} else {
					reg.Set("drive-id", drv)
				}
				children, err := (&App{cat: cat, registry: reg}).listDriveDirChildren(ctx, "drive-id", "folder")
				wantCalls := 1
				switch outcome {
				case "recovery":
					wantCalls = 2
					if err != nil || len(children) != 1 || children[0].ID != "child" {
						t.Fatalf("children=%v err=%v", children, err)
					}
				case "exhausted":
					wantCalls = 3
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("err=%v", err)
					}
				case "permanent":
					if !errors.Is(err, permanent) {
						t.Fatalf("err=%v", err)
					}
				case "canceled":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("err=%v", err)
					}
				}
				if calls != wantCalls {
					t.Fatalf("calls=%d want %d", calls, wantCalls)
				}
				if len(times) > 1 && times[1].Sub(times[0]) >= time.Second {
					t.Errorf("first retry not immediate: %s", times[1].Sub(times[0]))
				}
				if len(times) > 2 && times[2].Sub(times[1]) < time.Second {
					t.Errorf("last retry waited %s, want >= 1s", times[2].Sub(times[1]))
				}
				if stored, _ := cat.GetDrive(context.Background(), "drive-id"); (outcome == "recovery" || outcome == "canceled") && stored.Status != "ok" {
					t.Fatalf("drive status = %s", stored.Status)
				}
			})
		}
	}
}

func TestDeferredDriveConfigGateAndTaskSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("defers runtime and scan scopes coalesces callbacks and preserves task snapshot", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		if err := cat.UpsertDrive(ctx, &catalog.Drive{
			ID: "drive-id", Kind: "onedrive", Name: "Drive", RootID: "old-root",
			Credentials: map[string]string{"refresh_token": "old-token"},
		}); err != nil {
			t.Fatal(err)
		}
		app := &App{cat: cat}
		taskCtx, taskDone, admitted := app.registerDriveTaskContext(ctx, "drive-id", 0)
		if !admitted {
			t.Fatal("idle drive rejected task")
		}

		// First runtime update is deferred and later superseded by a second update.
		var first, latest atomic.Int32
		lease, reason := app.beginDriveConfigUpdate("drive-id")
		if lease == nil || reason != "" || lease.Authorize(api.DriveConfigUpdateRuntime) != "" {
			t.Fatalf("begin/auth failed: %v %q", lease, reason)
		}
		if second, r := app.beginDriveConfigUpdate("drive-id"); second != nil || r == "" {
			t.Fatal("concurrent config writer allowed")
		}
		if err := cat.UpsertDrive(ctx, &catalog.Drive{
			ID: "drive-id", Kind: "onedrive", Name: "Drive", RootID: "new-root",
			Credentials: map[string]string{"refresh_token": "new-token"},
		}); err != nil {
			t.Fatal(err)
		}
		if deferred, err := lease.Commit(api.DriveConfigUpdateRuntime, func() error { first.Add(1); return nil }); err != nil || !deferred {
			t.Fatalf("first commit = %v/%v", deferred, err)
		}
		lease.Release()

		lease, _ = app.beginDriveConfigUpdate("drive-id")
		_ = lease.Authorize(api.DriveConfigUpdateRuntime)
		if deferred, err := lease.Commit(api.DriveConfigUpdateRuntime, func() error { latest.Add(1); return nil }); err != nil || !deferred {
			t.Fatalf("second commit = %v/%v", deferred, err)
		}
		lease.Release()

		// While task is active: new admissions are blocked, active snapshot stays old, cancel does not apply early.
		if _, _, ok := app.registerDriveTaskContext(ctx, "drive-id", 0); ok {
			t.Fatal("new task admitted while config pending")
		}
		if active, err := app.activeDriveConfig(taskCtx, "drive-id"); err != nil || active.RootID != "old-root" || active.Credentials["refresh_token"] != "old-token" {
			t.Fatalf("active snapshot mutated: %+v err=%v", active, err)
		}
		if app.cancelDriveTaskContexts("drive-id") != 1 || taskCtx.Err() == nil {
			t.Fatal("active task not canceled")
		}
		if first.Load() != 0 || latest.Load() != 0 {
			t.Fatal("config applied before task cleanup")
		}

		taskDone()
		waitUntil(t, 2*time.Second, "deferred config apply", func() bool {
			return latest.Load() == 1 && !app.driveConfigPending("drive-id")
		})
		if first.Load() != 0 {
			t.Fatalf("superseded callback ran %d times", first.Load())
		}
		if active, err := app.activeDriveConfig(ctx, "drive-id"); err != nil || active.RootID != "new-root" || active.Credentials["refresh_token"] != "new-token" {
			t.Fatalf("applied snapshot = %+v err=%v", active, err)
		}

		// Scan scope also defers while active, and aborted lease (Release without Commit) unblocks admissions.
		_, scanDone, ok := app.registerDriveTaskContext(ctx, "drive-id", 0)
		if !ok {
			t.Fatal("admission did not recover")
		}
		abortLease, _ := app.beginDriveConfigUpdate("drive-id")
		if abortLease.Authorize(api.DriveConfigUpdateScan) != "" {
			t.Fatal("scan update rejected")
		}
		abortLease.Release()
		if app.driveConfigPending("drive-id") {
			t.Fatal("aborted lease left gate pending")
		}
		scanDone()

		// New drive without active snapshot commits immediately.
		newLease, _ := app.beginDriveConfigUpdate("brand-new")
		if newLease.Authorize(api.DriveConfigUpdateRuntime) != "" {
			t.Fatal("new drive rejected")
		}
		if deferred, err := newLease.Commit(api.DriveConfigUpdateRuntime, nil); err != nil || deferred {
			t.Fatalf("new drive commit = %v/%v", deferred, err)
		}
		newLease.Release()
	})
}

func TestDriveDeleteGateTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("drains tasks supersedes pending config and retires gate", func(t *testing.T) {
		app := &App{}
		oldGate := app.driveOperationGate("drive-id")
		taskCtx, taskDone, admitted := app.registerDriveTaskContext(ctx, "drive-id", 0)
		if !admitted {
			t.Fatal("task rejected")
		}
		cfgLease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = cfgLease.Authorize(api.DriveConfigUpdateRuntime)
		applied := make(chan struct{}, 1)
		if deferred, err := cfgLease.Commit(api.DriveConfigUpdateRuntime, func() error { applied <- struct{}{}; return nil }); err != nil || !deferred {
			t.Fatalf("config commit = %v/%v", deferred, err)
		}
		cfgLease.Release()

		delLease, reason := app.beginDriveConfigUpdate("drive-id")
		if delLease == nil || reason != "" || delLease.Authorize(api.DriveConfigUpdateDestructive) != "" {
			t.Fatalf("begin/auth delete failed: %v %q", delLease, reason)
		}
		if _, _, ok := app.registerDriveTaskContext(ctx, "drive-id", 0); ok {
			t.Fatal("new task admitted during delete")
		}
		exited := make(chan struct{})
		go func() { <-taskCtx.Done(); taskDone(); close(exited) }()
		if !app.stopDriveTasks(ctx, "drive-id") {
			t.Fatal("stopDriveTasks returned false")
		}
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := app.waitDriveTasksStopped(waitCtx, "drive-id"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-exited:
		default:
			t.Fatal("drain returned before task exit")
		}
		if deferred, err := delLease.Commit(api.DriveConfigUpdateDestructive, nil); err != nil || deferred {
			t.Fatalf("delete commit = %v/%v", deferred, err)
		}
		delLease.Release()
		select {
		case <-applied:
			t.Fatal("superseded pending config ran after delete")
		case <-time.After(60 * time.Millisecond):
		}
		if app.driveOperationGate("drive-id") == oldGate {
			t.Fatal("deleted drive kept retired gate")
		}
	})

	t.Run("canceled delete keeps admissions blocked until old task exits", func(t *testing.T) {
		app := &App{}
		_, taskDone, _ := app.registerDriveTaskContext(ctx, "drive-id", 0)
		delLease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = delLease.Authorize(api.DriveConfigUpdateDestructive)
		delLease.Release()
		if _, _, ok := app.registerDriveTaskContext(ctx, "drive-id", 0); ok {
			t.Fatal("new task admitted while canceled task still running")
		}
		taskDone()
		waitUntil(t, 2*time.Second, "admissions recover", func() bool {
			_, done, ok := app.registerDriveTaskContext(ctx, "drive-id", 0)
			if ok {
				done()
			}
			return ok
		})
	})

	t.Run("failed delete resumes pending config", func(t *testing.T) {
		app := &App{}
		_, taskDone, _ := app.registerDriveTaskContext(ctx, "drive-id", 0)
		cfgLease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = cfgLease.Authorize(api.DriveConfigUpdateRuntime)
		applied := make(chan struct{}, 1)
		_, _ = cfgLease.Commit(api.DriveConfigUpdateRuntime, func() error { applied <- struct{}{}; return nil })
		cfgLease.Release()

		delLease, _ := app.beginDriveConfigUpdate("drive-id")
		_ = delLease.Authorize(api.DriveConfigUpdateDestructive)
		taskDone()
		delLease.Release()
		select {
		case <-applied:
		case <-time.After(2 * time.Second):
			t.Fatal("pending config did not resume after delete failure")
		}
	})
}

func TestDirectoryRevisionEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, deferred := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			name := map[bool]string{false: "immediate", true: "deferred"}[deferred] + map[bool]string{false: "", true: "/fail"}[fail]
			t.Run(name, func(t *testing.T) {
				cat, _ := openTestCatalog(t)
				if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: "drive", Kind: "quark", RootID: "0"}); err != nil {
					t.Fatal(err)
				}
				app := &App{cat: cat}
				sub := cat.DriveEvents().Subscribe("drive")
				defer sub.Close()
				version := func() uint64 { return cat.DriveEvents().Version("drive", driveevents.DriveRuntimeChanged) }
				done := func() {}
				if deferred {
					var ok bool
					_, done, ok = app.registerDriveTaskContext(ctx, "drive", 0)
					if !ok {
						t.Fatal("task rejected")
					}
					defer done()
				}
				lease, _ := app.beginDriveConfigUpdate("drive")
				defer lease.Release()
				if reason := lease.Authorize(api.DriveConfigUpdateRuntime); reason != "" {
					t.Fatal(reason)
				}
				attachErr := errors.New("invalid credentials")
				wasDeferred, err := lease.Commit(api.DriveConfigUpdateRuntime, func() error {
					if version() != 0 {
						t.Error("revision published before apply finished")
					}
					if fail {
						return attachErr
					}
					return nil
				})
				var wantErr error
				if fail && !deferred {
					wantErr = attachErr
				}
				if wasDeferred != deferred || !errors.Is(err, wantErr) || version() != 0 {
					t.Fatalf("commit=(%v,%v) version=%d", wasDeferred, err, version())
				}
				lease.Release()
				if deferred && version() != 0 {
					t.Fatal("pending update invalidated directory before task exit")
				}
				done()
				select {
				case <-sub.Wake:
				case <-time.After(2 * time.Second):
					t.Fatal("missing directory invalidation event")
				}
				if !sub.Take().Kinds[driveevents.DriveRuntimeChanged] || version() == 0 {
					t.Fatal("expected DriveRuntimeChanged")
				}
				if _, rel, ok := app.registerDriveTaskContext(ctx, "drive", 0); !ok {
					t.Fatal("invalidation published before reads reopened")
				} else {
					rel()
				}
			})
		}
	}

	t.Run("ignores scan policy updates", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		app := &App{cat: cat}
		lease, _ := app.beginDriveConfigUpdate("drive")
		defer lease.Release()
		if reason := lease.Authorize(api.DriveConfigUpdateScan); reason != "" {
			t.Fatal(reason)
		}
		if _, err := lease.Commit(api.DriveConfigUpdateScan, nil); err != nil {
			t.Fatal(err)
		}
		lease.Release()
		if cat.DriveEvents().Version("drive", driveevents.DriveRuntimeChanged) != 0 {
			t.Fatal("scan policy update invalidated directory reads")
		}
	})
}
