package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/crawljob"
	"github.com/nianzhibai/91/backend/internal/driveevents"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/googledrive"
	"github.com/nianzhibai/91/backend/internal/drives/guangyapan"
	"github.com/nianzhibai/91/backend/internal/drives/localstorage"
	"github.com/nianzhibai/91/backend/internal/drives/localupload"
	"github.com/nianzhibai/91/backend/internal/drives/onedrive"
	"github.com/nianzhibai/91/backend/internal/drives/p115"
	"github.com/nianzhibai/91/backend/internal/drives/p123"
	"github.com/nianzhibai/91/backend/internal/drives/pikpak"
	"github.com/nianzhibai/91/backend/internal/drives/quark"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/drives/telegramstorage"
	"github.com/nianzhibai/91/backend/internal/drives/webdav"
	"github.com/nianzhibai/91/backend/internal/drives/wopan"
	"github.com/nianzhibai/91/backend/internal/drives/yun139"
	"github.com/nianzhibai/91/backend/internal/readretry"
)

// guangYaPanLegacyRootPath keeps existing path-based mounts working until the
// user saves a directory ID through the unified root directory field.
func guangYaPanLegacyRootPath(rootID string, credentials map[string]string) string {
	if strings.TrimSpace(rootID) != "" {
		return ""
	}
	return strings.TrimSpace(credentials["root_path"])
}

func (a *App) attachDrive(ctx context.Context, d *catalog.Drive) error {
	a.driveAttachMu.Lock()
	defer a.driveAttachMu.Unlock()
	if d != nil && a.driveConfigPending(d.ID) {
		active, err := a.activeDriveConfig(ctx, d.ID)
		if err != nil {
			return err
		}
		return a.attachDriveSnapshotUnlocked(ctx, active)
	}
	return a.attachDriveUnlocked(ctx, d)
}

// reloadDriveRuntime applies a persisted Driver configuration change. Pure
// metadata saves never call this method. Remounting is deliberately not a
// crawler-upload trigger: uploads start only through their explicit action,
// successful crawl completion, or the nightly pipeline.
func (a *App) reloadDriveRuntime(ctx context.Context, driveID string) error {
	// Serialize the complete registry transition. The per-drive update lease
	// prevents conflicting tasks/config writes; this lock also orders the shared
	// registry and runtime replacement against lazy/startup attachment.
	a.driveAttachMu.Lock()
	defer a.driveAttachMu.Unlock()

	d, err := a.cat.GetDrive(ctx, driveID)
	if err != nil {
		return err
	}

	// The API holds this drive's exclusive runtime-update lease. Reaching this
	// point therefore means every tracked task and generation queue is idle;
	// configuration saves must never stop work implicitly.
	return a.attachDriveUnlocked(ctx, d)
}

func (a *App) ensureDriveAttached(ctx context.Context, driveID string) error {
	if _, ok := a.registry.Get(driveID); ok {
		return nil
	}
	a.driveAttachMu.Lock()
	defer a.driveAttachMu.Unlock()
	if _, ok := a.registry.Get(driveID); ok {
		return nil
	}
	d, err := a.activeDriveConfig(ctx, driveID)
	if err != nil {
		return err
	}
	return a.attachDriveSnapshotUnlocked(ctx, d)
}

func (a *App) attachExistingDrives(ctx context.Context) {
	existing, err := a.cat.ListDrives(ctx)
	if err != nil {
		applog.Error(ctx, "list existing drives failed", err, "component", applog.ComponentDrive)
		return
	}
	applog.Info(ctx, "attaching configured drives in background", "component", applog.ComponentDrive, "count", len(existing))
	for _, d := range existing {
		if err := ctx.Err(); err != nil {
			applog.Warn(ctx, "background drive attach stopped", err, "component", applog.ComponentDrive)
			return
		}
		if err := a.attachDrive(ctx, d); err != nil {
			applog.Error(ctx, "drive attach failed", err, "component", applog.ComponentDrive, "driveId", d.ID)
		}
	}
	applog.Info(ctx, "background drive attach complete", "component", applog.ComponentDrive)
}

func (a *App) recordPlaybackDriveStatus(driveID, status, lastError string) {
	a.recordDriveRuntimeStatus(driveID, status, lastError)
}

func (a *App) recordDriveRuntimeStatus(driveID, status, lastError string) {
	if a == nil || a.cat == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.cat.SetDriveRuntimeStatus(ctx, driveID, status, lastError); err != nil {
		applog.Warn(ctx, "persist drive runtime status failed", err, "component", applog.ComponentDrive, "driveId", driveID, "status", status)
	}
}

type driveTaskScope uint8

const (
	driveTaskScopeScan driveTaskScope = 1 << iota
	driveTaskScopePreview
)

type driveTaskAdmission struct {
	gate       *driveOperationGate
	generation uint64
}

type driveTaskAdmissionContextKey struct{ gate *driveOperationGate }

type driveOperationGate struct {
	// configMu serializes HTTP/config writers. It is deliberately not held while
	// waiting for an old task generation to drain, so subsequent edits can be
	// accepted and coalesced into the same pending transition.
	configMu  sync.Mutex
	controlMu sync.Mutex

	mu         sync.Mutex
	generation uint64
	active     int
	blocked    bool
	ready      chan struct{}
	pending    bool
	applying   bool
	deleting   bool
	retired    bool

	applyScheduled bool
	pendingScopes  api.DriveConfigUpdateScope
	runtimeApply   func() error
	scanApply      func() error
	activeConfig   *catalog.Drive
}

func newDriveOperationGate() *driveOperationGate {
	return &driveOperationGate{generation: 1}
}

func (a *App) driveOperationGate(driveID string) *driveOperationGate {
	driveID = strings.TrimSpace(driveID)
	a.driveOperationGatesMu.Lock()
	defer a.driveOperationGatesMu.Unlock()
	if a.driveOperationGates == nil {
		a.driveOperationGates = make(map[string]*driveOperationGate)
	}
	gate := a.driveOperationGates[driveID]
	if gate == nil {
		gate = newDriveOperationGate()
		a.driveOperationGates[driveID] = gate
	}
	return gate
}

func (a *App) removeDriveOperationGate(driveID string, expected *driveOperationGate) {
	if a == nil || expected == nil {
		return
	}
	driveID = strings.TrimSpace(driveID)
	a.driveOperationGatesMu.Lock()
	if a.driveOperationGates[driveID] == expected {
		delete(a.driveOperationGates, driveID)
	}
	a.driveOperationGatesMu.Unlock()
}

func driveTaskAdmissionFromContext(ctx context.Context, gate *driveOperationGate) (uint64, bool) {
	if ctx == nil || gate == nil {
		return 0, false
	}
	admission, ok := ctx.Value(driveTaskAdmissionContextKey{gate}).(driveTaskAdmission)
	return admission.generation, ok && admission.gate == gate
}

func withDriveTaskAdmission(ctx context.Context, gate *driveOperationGate, generation uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, driveTaskAdmissionContextKey{gate}, driveTaskAdmission{
		gate:       gate,
		generation: generation,
	})
}

func (g *driveOperationGate) currentGeneration() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.generation
}

func (g *driveOperationGate) beginBlockedLocked() {
	if g.blocked {
		return
	}
	g.blocked = true
	g.ready = make(chan struct{})
}

func (g *driveOperationGate) endBlockedLocked() {
	if !g.blocked {
		return
	}
	g.blocked = false
	if g.ready != nil {
		close(g.ready)
		g.ready = nil
	}
}

// retireLocked permanently rejects work through this gate and wakes callers
// that were waiting for a configuration transition. A later drive created with
// the same ID receives a fresh gate after this one is removed from the map.
func (g *driveOperationGate) retireLocked() {
	g.retired = true
	g.deleting = false
	g.applying = false
	g.pending = false
	g.pendingScopes = 0
	g.runtimeApply = nil
	g.scanApply = nil
	g.applyScheduled = false
	g.blocked = true
	if g.ready != nil {
		close(g.ready)
		g.ready = nil
	}
}

func (g *driveOperationGate) admitLocked(generation uint64, inherited bool) (func(), uint64, bool) {
	if g == nil || g.applying || g.retired {
		return nil, 0, false
	}
	if inherited && generation != g.generation {
		return nil, 0, false
	}
	if g.blocked && !inherited {
		return nil, 0, false
	}
	g.active++
	admittedGeneration := g.generation
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.active > 0 {
				g.active--
			}
			g.mu.Unlock()
		})
	}, admittedGeneration, true
}

func (g *driveOperationGate) tryBeginTask(ctx context.Context, _ driveTaskScope) (func(), uint64, bool) {
	generation, inherited := driveTaskAdmissionFromContext(ctx, g)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.admitLocked(generation, inherited)
}

// tryBeginTaskGeneration is used by the drive's generation runner. A runner
// belongs to the runtime generation that created it: it may finish the due
// work while a change is pending, but it can never run after a runtime
// remount has advanced the generation.
func (g *driveOperationGate) tryBeginTaskGeneration(generation uint64) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	release, _, ok := g.admitLocked(generation, true)
	return release, ok
}

// beginTask waits for a pending configuration transition only for internal
// producers that must not lose work. Calls nested under an already admitted
// task inherit its generation and may finish the current task pipeline.
func (g *driveOperationGate) beginTask(ctx context.Context, scope driveTaskScope) (func(), uint64, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	generation, inherited := driveTaskAdmissionFromContext(ctx, g)
	if inherited {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.admitLocked(generation, true)
	}
	for {
		g.mu.Lock()
		if g.retired {
			g.mu.Unlock()
			return nil, 0, false
		}
		if !g.blocked && !g.applying {
			release, admittedGeneration, ok := g.admitLocked(0, false)
			g.mu.Unlock()
			return release, admittedGeneration, ok
		}
		ready := g.ready
		g.mu.Unlock()
		if ready == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil, 0, false
		case <-ready:
		}
	}
}

type driveConfigUpdateLease struct {
	app     *App
	driveID string
	gate    *driveOperationGate

	authorizedScope      api.DriveConfigUpdateScope
	committedScope       api.DriveConfigUpdateScope
	deferred             bool
	createdPending       bool
	immediate            bool
	runtimeAdvanced      bool
	destructive          bool
	destructiveCommitted bool
	releaseOnce          sync.Once
}

func (a *App) beginDriveConfigUpdate(driveID string) (api.DriveConfigUpdateLease, string) {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return nil, "缺少网盘 ID"
	}
	gate := a.driveOperationGate(driveID)
	if !gate.configMu.TryLock() {
		return nil, "当前网盘已有配置更新正在进行，请稍后重试"
	}
	return &driveConfigUpdateLease{app: a, driveID: driveID, gate: gate}, ""
}

func (lease *driveConfigUpdateLease) Authorize(scope api.DriveConfigUpdateScope) string {
	if lease == nil || lease.gate == nil || lease.app == nil {
		return "网盘配置更新协调器不可用"
	}
	lease.authorizedScope = scope
	if scope == 0 {
		return ""
	}

	if scope&api.DriveConfigUpdateDestructive != 0 {
		lease.gate.mu.Lock()
		defer lease.gate.mu.Unlock()
		if lease.gate.retired {
			return "网盘已删除"
		}
		if lease.gate.deleting {
			return "网盘正在停止任务并删除，请稍后"
		}
		// Deletion supersedes a pending configuration transition. Keep its
		// callbacks intact until deletion succeeds so a failed delete can resume
		// applying the saved configuration. While deleting, reject all new and
		// inherited task admissions and let the API stop/drain the old generation.
		lease.gate.beginBlockedLocked()
		lease.gate.deleting = true
		lease.gate.applying = true
		lease.gate.generation++
		lease.destructive = true
		lease.runtimeAdvanced = true
		lease.immediate = true
		return ""
	}

	// Capture the old task-visible row before the API persists its desired
	// configuration. Existing tasks continue reading this immutable snapshot.
	if err := lease.app.ensureActiveDriveConfigSnapshot(lease.driveID); err != nil {
		return "读取当前网盘运行配置失败：" + err.Error()
	}
	busy := lease.app.driveHasActiveWork(lease.driveID)

	lease.gate.mu.Lock()
	defer lease.gate.mu.Unlock()
	if lease.gate.blocked {
		if !lease.gate.pending || lease.gate.applying {
			return "当前网盘配置正在生效，请稍后重试"
		}
		lease.deferred = true
		return ""
	}

	lease.gate.beginBlockedLocked()
	if lease.gate.active > 0 || busy {
		lease.gate.pending = true
		lease.deferred = true
		lease.createdPending = true
		return ""
	}
	lease.gate.applying = true
	lease.immediate = true
	return ""
}

func (lease *driveConfigUpdateLease) Commit(scope api.DriveConfigUpdateScope, apply func() error) (bool, error) {
	if lease == nil || lease.gate == nil || lease.app == nil {
		return false, errors.New("网盘配置更新协调器不可用")
	}
	if scope == 0 {
		if apply == nil {
			return false, nil
		}
		return false, apply()
	}
	allowed := lease.authorizedScope
	if allowed&api.DriveConfigUpdateRuntime != 0 {
		allowed |= api.DriveConfigUpdateScan
	}
	if scope&allowed != scope {
		return false, fmt.Errorf("configuration scope %d was not authorized", scope)
	}
	if scope&api.DriveConfigUpdateDestructive != 0 {
		if scope != api.DriveConfigUpdateDestructive || !lease.destructive {
			return false, fmt.Errorf("invalid destructive configuration scope %d", scope)
		}
		lease.gate.mu.Lock()
		lease.gate.retireLocked()
		lease.gate.mu.Unlock()
		lease.app.removeDriveOperationGate(lease.driveID, lease.gate)
		lease.destructiveCommitted = true
		lease.committedScope |= scope
		return false, nil
	}

	if lease.deferred {
		lease.gate.mu.Lock()
		lease.gate.pendingScopes |= scope
		if scope&api.DriveConfigUpdateRuntime != 0 {
			lease.gate.runtimeApply = apply
			apply = nil
		}
		if scope&api.DriveConfigUpdateScan != 0 {
			lease.gate.scanApply = apply
		}
		lease.gate.mu.Unlock()
		lease.committedScope |= scope
		return true, nil
	}

	lease.gate.controlMu.Lock()
	defer lease.gate.controlMu.Unlock()
	if scope&api.DriveConfigUpdateRuntime != 0 && !lease.runtimeAdvanced {
		lease.gate.mu.Lock()
		lease.gate.generation++
		lease.gate.mu.Unlock()
		lease.runtimeAdvanced = true
	}
	var err error
	if apply != nil {
		err = apply()
	}
	lease.app.refreshActiveDriveConfigAfterApply(lease.driveID)
	lease.committedScope |= scope
	return false, err
}

func (lease *driveConfigUpdateLease) Release() {
	if lease == nil || lease.gate == nil {
		return
	}
	lease.releaseOnce.Do(func() {
		startApply := false
		resumeAfterDrain := false
		restoreAfterAbortedUpdate := false
		runtimeChanged := false
		lease.gate.mu.Lock()
		switch {
		case lease.destructive:
			if !lease.destructiveCommitted {
				// The delete failed or its request was canceled. Resume a saved
				// pending configuration, or keep the stop barrier until canceled
				// tasks have actually returned.
				if lease.gate.pending && lease.gate.pendingScopes != 0 {
					lease.gate.deleting = false
					lease.gate.applying = false
					if !lease.gate.applyScheduled {
						lease.gate.applyScheduled = true
						startApply = true
					}
				} else {
					// Cancellation may have interrupted the HTTP request before the
					// stopped task actually returned. Keep admissions blocked until its
					// gate count and observable queues are both idle.
					resumeAfterDrain = true
				}
			}
		case lease.deferred && lease.committedScope != 0:
			if !lease.gate.applyScheduled {
				lease.gate.applyScheduled = true
				startApply = true
			}
		case lease.createdPending && lease.gate.pendingScopes == 0:
			// Persistence failed before Commit. Let the old generation continue.
			restoreAfterAbortedUpdate = true
		case lease.immediate:
			lease.gate.applying = false
			lease.gate.endBlockedLocked()
			runtimeChanged = lease.committedScope&api.DriveConfigUpdateRuntime != 0
		}
		lease.gate.mu.Unlock()
		if restoreAfterAbortedUpdate {
			lease.gate.controlMu.Lock()
			lease.gate.mu.Lock()
			if lease.gate.pending && lease.gate.pendingScopes == 0 &&
				!lease.gate.deleting && !lease.gate.retired {
				lease.gate.pending = false
				lease.gate.applying = false
				lease.gate.endBlockedLocked()
			}
			lease.gate.mu.Unlock()
			lease.gate.controlMu.Unlock()
		}
		if runtimeChanged {
			lease.app.notifyDriveRuntimeChanged(lease.driveID)
		}
		lease.gate.configMu.Unlock()
		if startApply {
			go lease.app.waitAndApplyPendingDriveConfig(lease.driveID, lease.gate)
		}
		if resumeAfterDrain {
			go lease.app.waitAndReleaseAbortedDriveDelete(lease.driveID, lease.gate)
		}
	})
}

func (a *App) waitAndApplyPendingDriveConfig(driveID string, gate *driveOperationGate) {
	if a == nil || gate == nil {
		return
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		gate.mu.Lock()
		if gate.retired || !gate.pending || gate.pendingScopes == 0 {
			gate.applyScheduled = false
			gate.mu.Unlock()
			return
		}
		active := gate.active
		blockedByDelete := gate.deleting
		gate.mu.Unlock()
		if active == 0 && !blockedByDelete && !a.driveHasActiveWork(driveID) && gate.configMu.TryLock() {
			gate.controlMu.Lock()
			// configMu is reserved before publishing applying=true. This prevents a
			// delete/config writer from acquiring the writer slot while the pending
			// worker merely waits to enter it.
			stillIdle := !a.driveHasActiveWork(driveID)
			gate.mu.Lock()
			applyNow := stillIdle && gate.pending && gate.pendingScopes != 0 &&
				gate.active == 0 && !gate.applying && !gate.deleting && !gate.retired
			if applyNow {
				gate.applying = true
				if gate.pendingScopes&api.DriveConfigUpdateRuntime != 0 {
					gate.generation++
				}
			}
			gate.mu.Unlock()
			if applyNow {
				a.applyPendingDriveConfigLocked(driveID, gate)
			}
			gate.controlMu.Unlock()
			gate.configMu.Unlock()
			if applyNow {
				return
			}
		}
		<-ticker.C
	}
}

func (a *App) waitAndReleaseAbortedDriveDelete(driveID string, gate *driveOperationGate) {
	if a == nil || gate == nil {
		return
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		gate.mu.Lock()
		active := gate.active
		waiting := gate.deleting && !gate.retired && !gate.pending
		gate.mu.Unlock()
		if !waiting {
			return
		}
		if active == 0 && !a.driveHasActiveWork(driveID) {
			gate.mu.Lock()
			if gate.deleting && !gate.retired && !gate.pending && gate.active == 0 {
				gate.deleting = false
				gate.applying = false
				gate.endBlockedLocked()
			}
			gate.mu.Unlock()
			return
		}
		<-ticker.C
	}
}

// applyPendingDriveConfigLocked runs with configMu and controlMu held.
func (a *App) applyPendingDriveConfigLocked(driveID string, gate *driveOperationGate) {
	gate.mu.Lock()
	scopes := gate.pendingScopes
	runtimeApply := gate.runtimeApply
	scanApply := gate.scanApply
	gate.mu.Unlock()

	if scopes&api.DriveConfigUpdateRuntime != 0 {
		if err := safelyApplyDriveConfig(runtimeApply); err != nil {
			applog.Error(context.Background(), "apply deferred runtime configuration failed", err, "component", applog.ComponentDrive, "driveId", driveID)
		}
	}
	// At this point the old task generation is fully drained. Publish the latest
	// persisted snapshot before notifying scope-specific consumers. A runtime
	// remount has already replaced the drive's generation runner.
	a.refreshActiveDriveConfigAfterApply(driveID)
	if scopes&api.DriveConfigUpdateScan != 0 {
		if err := safelyApplyDriveConfig(scanApply); err != nil {
			applog.Error(context.Background(), "apply deferred scan configuration failed", err, "component", applog.ComponentDrive, "driveId", driveID)
		}
	}

	gate.mu.Lock()
	gate.pendingScopes = 0
	gate.runtimeApply = nil
	gate.scanApply = nil
	gate.pending = false
	gate.applying = false
	gate.applyScheduled = false
	gate.endBlockedLocked()
	gate.mu.Unlock()
	if scopes&api.DriveConfigUpdateRuntime != 0 {
		a.notifyDriveRuntimeChanged(driveID)
	}
	applog.Info(context.Background(), "deferred drive configuration is now active", "component", applog.ComponentDrive, "driveId", driveID)
}

func (a *App) notifyDriveRuntimeChanged(driveID string) {
	if a.cat != nil {
		// Publish after reopening task admission. A directory reload triggered
		// while the configuration gate is still blocked would immediately fail.
		a.cat.DriveEvents().Notify(driveID, true, driveevents.DriveRuntimeChanged)
	}
}

func safelyApplyDriveConfig(apply func() error) (err error) {
	if apply == nil {
		return nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic while applying configuration: %v", recovered)
		}
	}()
	return apply()
}

func (a *App) driveConfigPending(driveID string) bool {
	if a == nil {
		return false
	}
	gate := a.driveOperationGate(driveID)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.pending
}

func cloneDriveConfig(d *catalog.Drive) *catalog.Drive {
	if d == nil {
		return nil
	}
	cloned := *d
	cloned.Credentials = make(map[string]string, len(d.Credentials))
	for key, value := range d.Credentials {
		cloned.Credentials[key] = value
	}
	cloned.SkipDirIDs = append([]string(nil), d.SkipDirIDs...)
	return &cloned
}

func (a *App) ensureActiveDriveConfigSnapshot(driveID string) error {
	if a == nil || a.cat == nil {
		return nil
	}
	gate := a.driveOperationGate(driveID)
	gate.mu.Lock()
	if gate.pending {
		hasSnapshot := gate.activeConfig != nil
		gate.mu.Unlock()
		if hasSnapshot {
			return nil
		}
		return errors.New("active configuration snapshot is unavailable")
	}
	gate.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d, err := a.cat.GetDrive(ctx, driveID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	gate.mu.Lock()
	if !gate.pending {
		gate.activeConfig = cloneDriveConfig(d)
	}
	gate.mu.Unlock()
	return nil
}

// activeDriveConfig returns the immutable configuration snapshot visible to
// the currently admitted task generation. The catalog may already contain a
// newer desired configuration while this snapshot intentionally stays old.
func (a *App) activeDriveConfig(ctx context.Context, driveID string) (*catalog.Drive, error) {
	if a == nil || a.cat == nil {
		return nil, errors.New("drive catalog unavailable")
	}
	gate := a.driveOperationGate(driveID)
	gate.mu.Lock()
	if gate.pending {
		if gate.activeConfig != nil {
			d := cloneDriveConfig(gate.activeConfig)
			gate.mu.Unlock()
			return d, nil
		}
		gate.mu.Unlock()
		return nil, errors.New("active drive configuration unavailable during pending update")
	}
	gate.mu.Unlock()

	// Without a pending transition the catalog is the active configuration.
	d, err := a.cat.GetDrive(ctx, driveID)
	if err != nil {
		return nil, err
	}
	gate.mu.Lock()
	if !gate.pending {
		gate.activeConfig = cloneDriveConfig(d)
	} else if gate.activeConfig != nil {
		d = cloneDriveConfig(gate.activeConfig)
	}
	gate.mu.Unlock()
	return d, nil
}

func (a *App) setActiveDriveConfig(d *catalog.Drive) {
	if a == nil || d == nil {
		return
	}
	gate := a.driveOperationGate(d.ID)
	gate.mu.Lock()
	gate.activeConfig = cloneDriveConfig(d)
	gate.mu.Unlock()
}

// refreshActiveDriveConfigAfterApply is the forced publication path owned by
// a configuration writer after it has drained the old task generation.
func (a *App) refreshActiveDriveConfigAfterApply(driveID string) {
	if a == nil || a.cat == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d, err := a.cat.GetDrive(ctx, driveID)
	if err != nil {
		applog.Warn(ctx, "refresh active drive configuration snapshot failed", err, "component", applog.ComponentDrive, "driveId", driveID)
		return
	}
	a.setActiveDriveConfig(d)
}

type driveCredentialState struct {
	mu          sync.Mutex
	generation  uint64
	kind        string
	anchorKey   string
	anchorValue string
}

type driveCredentialLease struct {
	driveID    string
	generation uint64
	state      *driveCredentialState
}

func (a *App) driveCredentialState(driveID string) *driveCredentialState {
	a.driveCredentialStatesMu.Lock()
	defer a.driveCredentialStatesMu.Unlock()
	if a.driveCredentialStates == nil {
		a.driveCredentialStates = make(map[string]*driveCredentialState)
	}
	state := a.driveCredentialStates[driveID]
	if state == nil {
		state = &driveCredentialState{}
		a.driveCredentialStates[driveID] = state
	}
	return state
}

// beginDriveCredentialLease invalidates every callback issued to an older
// instance of the same drive. The state lock also orders the transition after
// any credential write that already started, so the caller can safely reload
// the latest row before constructing the replacement driver.
func (a *App) beginDriveCredentialLease(driveID string) driveCredentialLease {
	state := a.driveCredentialState(driveID)
	state.mu.Lock()
	state.generation++
	state.kind = ""
	state.anchorKey = ""
	state.anchorValue = ""
	lease := driveCredentialLease{driveID: driveID, generation: state.generation, state: state}
	state.mu.Unlock()
	return lease
}

func configureDriveCredentialLease(lease driveCredentialLease, d *catalog.Drive) {
	if lease.state == nil || d == nil {
		return
	}
	anchorKey := ""
	switch d.Kind {
	case "quark":
		anchorKey = "cookie"
	case p123.Kind:
		anchorKey = "access_token"
	case yun139.Kind:
		anchorKey = "authorization"
	case "pikpak", "wopan", guangyapan.Kind, "onedrive", googledrive.Kind:
		anchorKey = "refresh_token"
	}
	lease.state.mu.Lock()
	defer lease.state.mu.Unlock()
	if lease.generation != lease.state.generation {
		return
	}
	lease.state.kind = d.Kind
	lease.state.anchorKey = anchorKey
	lease.state.anchorValue = d.Credentials[anchorKey]
}

// persistDriveCredentials applies only the credential keys produced by the
// active runtime instance. Besides avoiding whole-row lost updates, the lease
// prevents a superseded driver from rolling back credentials after a remount.
// The credential anchor closes the smaller save-before-remount race: if an
// administrator has already replaced the refresh token/cookie, a callback
// derived from its predecessor is rejected atomically by SQLite.
func (a *App) persistDriveCredentials(lease driveCredentialLease, updates map[string]string) {
	if a == nil || a.cat == nil || lease.state == nil || len(updates) == 0 {
		return
	}
	lease.state.mu.Lock()
	defer lease.state.mu.Unlock()
	if lease.generation != lease.state.generation {
		return
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	applied := true
	var err error
	if lease.state.anchorKey == "" {
		err = a.cat.PatchDriveCredentials(persistCtx, lease.driveID, updates)
	} else {
		applied, err = a.cat.PatchDriveCredentialsIfMatch(
			persistCtx,
			lease.driveID,
			lease.state.kind,
			lease.state.anchorKey,
			lease.state.anchorValue,
			updates,
		)
	}

	// Stream links may snapshot an Authorization header or a rotated cookie.
	// Invalidate even on a persistence error so the proxy cannot keep serving a
	// credential the active provider session has already rejected.
	if a.proxy != nil {
		a.proxy.InvalidateDriveLinks(lease.driveID)
	}
	if err != nil {
		applog.Warn(persistCtx, "persist refreshed drive credentials failed", err, "component", applog.ComponentDrive, "driveId", lease.driveID)
		return
	}
	if !applied {
		applog.Warn(persistCtx, "discarded refreshed drive credentials because persisted anchor changed", nil, "component", applog.ComponentDrive, "driveId", lease.driveID, "anchorKey", lease.state.anchorKey)
		return
	}
	if value, ok := updates[lease.state.anchorKey]; ok {
		lease.state.anchorValue = value
	}
}

func (a *App) attachDriveUnlocked(ctx context.Context, d *catalog.Drive) error {
	return a.attachDriveConfigUnlocked(ctx, d, true)
}

func (a *App) attachDriveSnapshotUnlocked(ctx context.Context, d *catalog.Drive) error {
	return a.attachDriveConfigUnlocked(ctx, d, false)
}

func (a *App) attachDriveConfigUnlocked(ctx context.Context, d *catalog.Drive, reloadLatest bool) error {
	if d == nil {
		return errors.New("nil drive")
	}
	credentialLease := a.beginDriveCredentialLease(d.ID)
	if reloadLatest {
		// A refresh callback may have completed after the caller loaded d but
		// before this remount acquired its lease. Reload under the new generation
		// so the replacement never starts from that stale snapshot.
		latest, err := a.cat.GetDrive(ctx, d.ID)
		if err != nil {
			return err
		}
		d = latest
	} else {
		// A task admitted before a deferred save must lazily mount exactly the
		// snapshot it was admitted against, not the newer desired catalog row.
		d = cloneDriveConfig(d)
	}
	a.setActiveDriveConfig(d)
	configureDriveCredentialLease(credentialLease, d)
	// A configured drive has exactly one runtime owner. Remove the superseded
	// instance before initialization so a failed remount cannot silently keep
	// serving or scanning with credentials the user just replaced.
	a.retireDriveRuntime(d.ID)
	if d.Kind == scriptcrawler.Kind && !scriptcrawler.IsConfigured(d.Credentials) {
		return nil
	}

	var drv drives.Drive
	switch d.Kind {
	case "quark":
		drv = quark.New(quark.Config{
			ID:            d.ID,
			Cookie:        d.Credentials["cookie"],
			RootID:        d.RootID,
			UploadTempDir: a.uploadWorkDir("quark"),
			OnCookieUpdate: func(cookie string) {
				a.persistDriveCredentials(credentialLease, map[string]string{"cookie": cookie})
			},
		})
	case "p115":
		drv = p115.New(p115.Config{
			ID:            d.ID,
			Cookie:        d.Credentials["cookie"],
			RootID:        d.RootID,
			UploadTempDir: a.uploadWorkDir("p115"),
		})
	case p123.Kind:
		drv = p123.New(p123.Config{
			ID:            d.ID,
			Username:      d.Credentials["username"],
			Password:      d.Credentials["password"],
			AccessToken:   d.Credentials["access_token"],
			Platform:      d.Credentials["platform"],
			RootID:        d.RootID,
			UploadTempDir: a.uploadWorkDir(p123.Kind),
			OnTokenUpdate: func(access string) {
				a.persistDriveCredentials(credentialLease, map[string]string{"access_token": access})
			},
		})
	case "pikpak":
		drv = pikpak.New(pikpak.Config{
			ID:               d.ID,
			Username:         d.Credentials["username"],
			Password:         d.Credentials["password"],
			Platform:         d.Credentials["platform"],
			RefreshToken:     d.Credentials["refresh_token"],
			AccessToken:      d.Credentials["access_token"],
			CaptchaToken:     d.Credentials["captcha_token"],
			DeviceID:         d.Credentials["device_id"],
			RootID:           d.RootID,
			DisableMediaLink: pikpak.ParseBoolDefault(d.Credentials["disable_media_link"], true),
			UploadTempDir:    a.uploadWorkDir("pikpak"),
			OnTokenUpdate: func(access, refresh, captcha, deviceID string) {
				a.persistDriveCredentials(credentialLease, map[string]string{
					"access_token":  access,
					"refresh_token": refresh,
					"captcha_token": captcha,
					"device_id":     deviceID,
				})
			},
		})
	case yun139.Kind:
		drv = yun139.New(yun139.Config{
			ID: d.ID, RootID: d.RootID,
			Authorization: d.Credentials["authorization"],
			UploadTempDir: a.uploadWorkDir(yun139.Kind),
			OnAuthorizationUpdate: func(authorization string) {
				a.persistDriveCredentials(credentialLease, map[string]string{"authorization": authorization})
			},
		})
	case "wopan":
		drv = wopan.New(wopan.Config{
			ID:            d.ID,
			AccessToken:   d.Credentials["access_token"],
			RefreshToken:  d.Credentials["refresh_token"],
			FamilyID:      d.Credentials["family_id"],
			RootID:        d.RootID,
			UploadTempDir: a.uploadWorkDir("wopan"),
			OnTokenUpdate: func(access, refresh string) {
				a.persistDriveCredentials(credentialLease, map[string]string{
					"access_token":  access,
					"refresh_token": refresh,
				})
			},
		})
	case guangyapan.Kind:
		drv = guangyapan.New(guangyapan.Config{
			ID:             d.ID,
			RootID:         d.RootID,
			RootPath:       guangYaPanLegacyRootPath(d.RootID, d.Credentials),
			PhoneNumber:    d.Credentials["phone_number"],
			CaptchaToken:   d.Credentials["captcha_token"],
			SendCode:       parseBoolDefault(strings.TrimSpace(d.Credentials["send_code"]), false),
			VerifyCode:     d.Credentials["verify_code"],
			VerificationID: d.Credentials["verification_id"],
			AccessToken:    d.Credentials["access_token"],
			RefreshToken:   d.Credentials["refresh_token"],
			ClientID:       d.Credentials["client_id"],
			DeviceID:       d.Credentials["device_id"],
			PageSize:       parseIntDefault(strings.TrimSpace(d.Credentials["page_size"]), 100),
			OrderBy:        parseIntDefault(strings.TrimSpace(d.Credentials["order_by"]), 3),
			SortType:       parseIntDefault(strings.TrimSpace(d.Credentials["sort_type"]), 1),
			AccountBaseURL: d.Credentials["account_base_url"],
			APIBaseURL:     d.Credentials["api_base_url"],
			UploadTempDir:  a.uploadWorkDir(guangyapan.Kind),
			OnCredentialsUpdate: func(updated map[string]string) {
				a.persistDriveCredentials(credentialLease, updated)
			},
		})
	case "onedrive":
		drv = onedrive.New(onedrive.Config{
			ID:           d.ID,
			RootID:       d.RootID,
			Region:       d.Credentials["region"],
			AccessToken:  d.Credentials["access_token"],
			RefreshToken: d.Credentials["refresh_token"],
			AuthMode:     d.Credentials["auth_mode"],
			ClientID:     d.Credentials["client_id"],
			ClientSecret: d.Credentials["client_secret"],
			IsSharePoint: parseBoolDefault(d.Credentials["is_sharepoint"], false),
			SiteID:       d.Credentials["site_id"],
			RenewAPIURL:  d.Credentials["api_url_address"],
			OnTokenUpdate: func(access, refresh string) {
				a.persistDriveCredentials(credentialLease, map[string]string{
					"access_token":  access,
					"refresh_token": refresh,
				})
			},
		})
	case googledrive.Kind:
		drv = googledrive.New(googledrive.Config{
			ID:               d.ID,
			RootID:           d.RootID,
			AccessToken:      d.Credentials["access_token"],
			RefreshToken:     d.Credentials["refresh_token"],
			ClientID:         d.Credentials["client_id"],
			ClientSecret:     d.Credentials["client_secret"],
			PlaybackCookie:   d.Credentials["playback_cookie"],
			PlaybackAuthUser: d.Credentials["playback_auth_user"],
			OAuthURL:         d.Credentials["oauth_url"],
			APIBaseURL:       d.Credentials["api_base_url"],
			OnTokenUpdate: func(access, refresh string) {
				a.persistDriveCredentials(credentialLease, map[string]string{
					"access_token":  access,
					"refresh_token": refresh,
				})
			},
		})
	case webdav.Kind:
		drv = webdav.New(webdav.Config{
			ID:       d.ID,
			BaseURL:  d.Credentials["base_url"],
			Username: d.Credentials["username"],
			Password: d.Credentials["password"],
			RootID:   d.RootID,
		})
	case localstorage.Kind:
		drv = localstorage.New(localstorage.Config{
			ID:       d.ID,
			RootPath: d.Credentials["path"],
		})
	case scriptcrawler.Kind:
		drv = scriptcrawler.New(scriptcrawler.Config{
			ID:      d.ID,
			RootDir: a.scriptCrawlerDriveDir(d.ID),
		})
	default:
		return fmt.Errorf("unknown drive kind: %s", d.Kind)
	}

	if err := drv.Init(ctx); err != nil {
		if a.proxy != nil {
			a.proxy.InvalidateDrive(d.ID)
			a.proxy.SetDriveInitError(d.ID, d.Kind, err)
		}
		d.Status = "error"
		d.LastError = err.Error()
		if persistErr := a.cat.SetDriveRuntimeStatus(ctx, d.ID, d.Status, d.LastError); persistErr != nil {
			applog.Warn(ctx, "persist drive attach failure status failed", persistErr, "component", applog.ComponentDrive, "driveId", d.ID)
		}
		return err
	}

	d.Status = "ok"
	d.LastError = ""
	if err := a.cat.SetDriveRuntimeStatus(ctx, d.ID, d.Status, d.LastError); err != nil {
		applog.Warn(ctx, "persist drive attach success status failed", err, "component", applog.ComponentDrive, "driveId", d.ID)
	}
	if a.proxy != nil {
		a.proxy.InvalidateDrive(d.ID)
	}

	a.registry.Set(d.ID, drv)

	a.startDriveGeneration(ctx, d.ID, drv, true)

	if sd, ok := drv.(*scriptcrawler.Driver); ok {
		a.attachScriptCrawler(d, sd)
	}

	return nil
}

func (a *App) attachLocalUpload(ctx context.Context) error {
	drv := localupload.New(a.localUploadDir())
	if err := drv.Init(ctx); err != nil {
		return err
	}
	a.registry.Set(drv.ID(), drv)

	a.startDriveGeneration(ctx, drv.ID(), drv, true)
	tg := telegramstorage.New(a.cat, func() string { return a.configManager.TelegramSettings().LocalFilesRoot })
	a.registry.Set(tg.ID(), tg)
	a.startDriveGeneration(ctx, tg.ID(), tg, true)
	return nil
}

func (a *App) localUploadDir() string {
	return filepath.Join(filepath.Dir(a.cfg.Storage.LocalPreviewDir), "uploads")
}

func (a *App) uploadWorkDir(kind string) string {
	if a == nil || a.cfg == nil || strings.TrimSpace(a.cfg.Storage.LocalPreviewDir) == "" {
		return ""
	}
	kind = strings.Trim(strings.ToLower(strings.TrimSpace(kind)), string(filepath.Separator))
	if kind == "" {
		kind = "generic"
	}
	return filepath.Join(filepath.Dir(a.cfg.Storage.LocalPreviewDir), "upload-tmp", kind)
}

// scriptCrawlerRootDir 是所有通用脚本爬虫 drive 共享的根目录。
func (a *App) scriptCrawlerRootDir() string {
	return filepath.Join(filepath.Dir(a.cfg.Storage.LocalPreviewDir), "scriptcrawlers")
}

// scriptCrawlerDriveDir 是单个 scriptcrawler drive 的存储目录：<root>/<driveID>。
func (a *App) scriptCrawlerDriveDir(driveID string) string {
	return filepath.Join(a.scriptCrawlerRootDir(), driveID)
}

// commonThumbsDir 是所有 drive 共享的封面目录，/p/thumb/{videoID} 路由命中这里。
func (a *App) commonThumbsDir() string {
	return filepath.Join(a.cfg.Storage.LocalPreviewDir, "thumbs")
}

// attachScriptCrawler 创建通用脚本爬虫 runner，并注册到 a.scriptCrawlers。
func (a *App) attachScriptCrawler(d *catalog.Drive, drv *scriptcrawler.Driver) {
	pythonPath := strings.TrimSpace(d.Credentials["python_path"])
	if pythonPath == "" {
		pythonPath = "python3"
	}
	scriptPath, err := scriptcrawler.ScriptPath(d.Credentials, filepath.Join(filepath.Dir(a.cfg.Storage.LocalPreviewDir), "crawler-scripts"))
	if err != nil {
		applog.Error(context.Background(), "invalid scriptcrawler script reference", err, "component", applog.ComponentCrawler, "driveId", d.ID)
		return
	}
	proxyURL := strings.TrimSpace(d.Credentials["proxy"])
	configJSON := strings.TrimSpace(d.Credentials["config_json"])
	workDir := ""
	if scriptPath != "" {
		workDir = filepath.Dir(scriptPath)
	}

	driveID := d.ID
	stallTimeout := time.Duration(a.cfg.RemoteUpload.IdleTimeoutSeconds) * time.Second
	c := scriptcrawler.NewCrawler(scriptcrawler.CrawlerConfig{
		Driver:               drv,
		Catalog:              a.cat,
		CrawlerName:          d.Name,
		PythonPath:           pythonPath,
		FFmpegPath:           a.cfg.Preview.FFmpegPath,
		FFprobePath:          a.cfg.Preview.FFprobePath,
		FFmpegThreads:        a.cfg.Preview.FFmpegThreads,
		ScriptPath:           scriptPath,
		WorkDir:              workDir,
		CommonThumbDir:       a.commonThumbsDir(),
		ProxyURL:             proxyURL,
		ConfigJSON:           configJSON,
		FeedID:               d.Credentials["feed_id"],
		DownloadStallTimeout: stallTimeout,
		DownloadConcurrency:  scriptcrawler.DefaultDownloadConcurrency,
		ProgressSaveInterval: 1500 * time.Millisecond,
		OnProgress: func(progress crawljob.Result) {
			a.updateDriveScanProgress(driveID, progress.Checked, progress.NewVideos)
		},
		OnVideoImported: func(string) {
			a.wakeDriveGeneration(driveID)
		},
	})

	a.mu.Lock()
	a.scriptCrawlers[driveID] = c
	a.mu.Unlock()

	a.ensureScriptCrawlerNameTag(driveID, d.Name)
}

func (a *App) ensureScriptCrawlerNameTag(driveID, crawlerName string) {
	tagName := strings.TrimSpace(crawlerName)
	if tagName == "" {
		tagName = strings.TrimSpace(driveID)
	}
	if tagName == "" {
		return
	}
	bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	go func() {
		defer cancel()
		prefix := scriptcrawler.BuildVideoID(driveID, "")
		if _, err := a.cat.EnsureCrawlerTagForVideoIDPrefix(bgCtx, prefix, tagName); err != nil {
			applog.Warn(bgCtx, "ensure crawler name tag failed", err, "component", applog.ComponentCrawler, "driveId", driveID, "tag", tagName)
		}
	}()
}

func (a *App) registerDriveTaskContext(
	ctx context.Context,
	driveID string,
	scope driveTaskScope,
) (context.Context, func(), bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	gate := a.driveOperationGate(driveID)
	gateRelease, generation, ok := gate.tryBeginTask(ctx, scope)
	if !ok {
		return ctx, func() {}, false
	}
	taskCtx, done := a.registerDriveTaskContextWithGate(ctx, driveID, gate, generation, gateRelease)
	return taskCtx, done, true
}

func (a *App) registerDriveTaskContextWaiting(
	ctx context.Context,
	driveID string,
	scope driveTaskScope,
) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	gate := a.driveOperationGate(driveID)
	gateRelease, generation, ok := gate.beginTask(ctx, scope)
	if !ok {
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		return canceledCtx, func() {}
	}
	return a.registerDriveTaskContextWithGate(ctx, driveID, gate, generation, gateRelease)
}

func (a *App) registerDriveTaskContextWithGate(
	ctx context.Context,
	driveID string,
	gate *driveOperationGate,
	generation uint64,
	gateRelease func(),
) (context.Context, func()) {
	ctx = withDriveTaskAdmission(ctx, gate, generation)
	taskCtx, cancel := context.WithCancel(ctx)

	a.taskCancelMu.Lock()
	if a.driveTaskCancels == nil {
		a.driveTaskCancels = make(map[string]map[uint64]context.CancelFunc)
	}
	a.driveTaskCancelSeq++
	token := a.driveTaskCancelSeq
	if a.driveTaskCancels[driveID] == nil {
		a.driveTaskCancels[driveID] = make(map[uint64]context.CancelFunc)
	}
	a.driveTaskCancels[driveID][token] = cancel
	a.taskCancelMu.Unlock()

	var doneOnce sync.Once
	done := func() {
		doneOnce.Do(func() {
			cancel()
			a.taskCancelMu.Lock()
			if cancels := a.driveTaskCancels[driveID]; cancels != nil {
				delete(cancels, token)
				if len(cancels) == 0 {
					delete(a.driveTaskCancels, driveID)
				}
			}
			a.taskCancelMu.Unlock()
			gateRelease()
		})
	}
	return taskCtx, done
}

func (a *App) cancelDriveTaskContexts(driveID string) int {
	a.taskCancelMu.Lock()
	cancelsByToken := a.driveTaskCancels[driveID]
	delete(a.driveTaskCancels, driveID)
	a.taskCancelMu.Unlock()

	for _, cancel := range cancelsByToken {
		if cancel != nil {
			cancel()
		}
	}
	return len(cancelsByToken)
}

func (a *App) clearQueuedDriveTask(driveID string) bool {
	a.scanQueueMu.Lock()
	queued := a.scanQueued[driveID]
	delete(a.scanQueued, driveID)
	delete(a.scanProgress, driveID)
	a.scanQueueMu.Unlock()
	return queued
}

func (a *App) beginDriveScanOrCrawl(driveID string) bool {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return false
	}
	a.scanQueueMu.Lock()
	defer func() { a.scanQueueMu.Unlock(); a.notifyDriveRuntime(driveID, true) }()
	if a.scanQueued == nil {
		a.scanQueued = make(map[string]bool)
	}
	if a.scanQueued[driveID] {
		return false
	}
	a.scanQueued[driveID] = true
	if a.scanProgress == nil {
		a.scanProgress = make(map[string]driveScanProgress)
	}
	a.scanProgress[driveID] = driveScanProgress{}
	return true
}

func (a *App) endDriveScanOrCrawl(driveID string) {
	a.scanQueueMu.Lock()
	delete(a.scanQueued, driveID)
	delete(a.scanProgress, driveID)
	a.scanQueueMu.Unlock()
	if a.cat != nil {
		a.cat.DriveEvents().Notify(driveID, true, driveevents.ActivityChanged, driveevents.MediaChanged)
	}
}

func (a *App) updateDriveScanProgress(driveID string, scanned, added int) {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return
	}
	a.scanQueueMu.Lock()
	if a.scanQueued[driveID] {
		if a.scanProgress == nil {
			a.scanProgress = make(map[string]driveScanProgress)
		}
		progress := a.scanProgress[driveID]
		progress.Scanned = scanned
		progress.Added = added
		a.scanProgress[driveID] = progress
	}
	a.scanQueueMu.Unlock()
	a.notifyDriveRuntime(driveID, false)
}

func (a *App) updateDriveScanCooldown(driveID string, until time.Time) {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return
	}
	a.scanQueueMu.Lock()
	if a.scanQueued[driveID] {
		if a.scanProgress == nil {
			a.scanProgress = make(map[string]driveScanProgress)
		}
		progress := a.scanProgress[driveID]
		progress.CooldownUntil = until
		a.scanProgress[driveID] = progress
	}
	a.scanQueueMu.Unlock()
	a.notifyDriveRuntime(driveID, true)
}

func (a *App) driveHasActiveWork(driveID string) bool {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return true
	}

	a.scanQueueMu.Lock()
	scanning := a.scanQueued[driveID]
	a.scanQueueMu.Unlock()
	if scanning {
		return true
	}

	a.taskCancelMu.Lock()
	taskContexts := len(a.driveTaskCancels[driveID])
	a.taskCancelMu.Unlock()
	if taskContexts > 0 {
		return true
	}

	a.uploadProgressMu.Lock()
	uploading := a.uploadProgress[driveID].State != ""
	a.uploadProgressMu.Unlock()
	if uploading {
		return true
	}

	a.crawlerUploadMu.Lock()
	crawlerUploading := a.crawlerUploadRunning[driveID]
	a.crawlerUploadMu.Unlock()
	if crawlerUploading {
		return true
	}

	runner := a.generationRunner(driveID)
	return runner != nil && runner.Busy()
}

// waitDriveTasksStopped waits for cooperative cancellation to reach every
// tracked task and generation queue. The destructive lease has already blocked
// admissions, so once both counters are idle no new work can appear.
func (a *App) waitDriveTasksStopped(ctx context.Context, driveID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return errors.New("missing drive ID")
	}
	gate := a.driveOperationGate(driveID)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		gate.mu.Lock()
		active := gate.active
		retired := gate.retired
		gate.mu.Unlock()
		if retired || (active == 0 && !a.driveHasActiveWork(driveID)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *App) stopDriveTasks(ctx context.Context, driveID string) bool {
	driveID = strings.TrimSpace(driveID)
	a.mu.Lock()
	crawler := a.scriptCrawlers[driveID]
	a.mu.Unlock()
	if crawler != nil && crawler.StopTasks() {
		// Keep task leases, generation and uploads alive until all completed
		// videos finish. Repeated pauses remain graceful as well.
		return true
	}
	return a.cancelDriveTasks(ctx, driveID)
}

// cancelDriveTasks forcefully stops all work, including crawler completion.
// Use it for deletion and the explicit application-wide stop operation.
func (a *App) cancelDriveTasks(ctx context.Context, driveID string) bool {
	driveID = strings.TrimSpace(driveID)
	if driveID == "" {
		return false
	}

	// Cancellation must remain available while a configuration change is
	// waiting for these very tasks to drain. Taking ordinary task admission here
	// would make "stop" wait behind the pending change and create a deadlock.
	gate := a.driveOperationGate(driveID)
	gate.controlMu.Lock()
	defer gate.controlMu.Unlock()
	canceled := a.cancelDriveTaskContexts(driveID)
	queued := a.clearQueuedDriveTask(driveID)
	uploading := a.clearCrawlerUploadProgress(driveID)
	generating := false
	if runner := a.generationRunner(driveID); runner != nil {
		generating = runner.Stop()
	}
	stopped := canceled > 0 || queued || uploading || generating
	applog.Info(ctx, "stopped drive tasks",
		"component", applog.ComponentDrive,
		"stage", "tasks",
		"driveId", driveID,
		"stopped", stopped,
		"canceledTasks", canceled,
		"queued", queued,
		"uploading", uploading,
		"generating", generating,
	)
	return stopped
}

func (a *App) stopAllDriveTasks(ctx context.Context) int {
	if a.nightlyRunner != nil && a.nightlyRunner.StopCurrent() {
		applog.Info(ctx, "requested nightly pipeline stop", "component", applog.ComponentDrive, "stage", "tasks")
	}
	stopped := 0
	for _, driveID := range a.driveTaskIDs() {
		if a.cancelDriveTasks(ctx, driveID) {
			stopped++
		}
	}
	applog.Info(ctx, "stopped all drive tasks", "component", applog.ComponentDrive, "stage", "tasks", "drives", stopped)
	return stopped
}

func (a *App) driveTaskIDs() []string {
	ids := make(map[string]struct{})
	if a.registry != nil {
		for _, drv := range a.registry.All() {
			if drv != nil {
				ids[drv.ID()] = struct{}{}
			}
		}
	}
	a.taskCancelMu.Lock()
	for id := range a.driveTaskCancels {
		ids[id] = struct{}{}
	}
	a.taskCancelMu.Unlock()
	a.scanQueueMu.Lock()
	for id := range a.scanQueued {
		ids[id] = struct{}{}
	}
	a.scanQueueMu.Unlock()
	a.uploadProgressMu.Lock()
	for id := range a.uploadProgress {
		ids[id] = struct{}{}
	}
	a.uploadProgressMu.Unlock()
	a.mu.Lock()
	for id := range a.runners {
		ids[id] = struct{}{}
	}
	a.mu.Unlock()

	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (a *App) detachDrive(id string) {
	// Order deletion after any startup/lazy attach already constructing this
	// runtime. Without the shared attach lock, a slow Init could publish its
	// driver after deletion had removed the previously mounted instance.
	a.driveAttachMu.Lock()
	defer a.driveAttachMu.Unlock()

	// Revoke the active driver's persistence lease before removing it from the
	// registry. In-flight provider calls may still invoke their callbacks.
	a.beginDriveCredentialLease(id)
	a.cancelDriveTaskContexts(id)
	a.clearQueuedDriveTask(id)
	a.retireDriveRuntime(id)
}

func (a *App) retireDriveRuntime(id string) {
	if a.registry != nil {
		a.registry.Remove(id)
	}
	if a.proxy != nil {
		a.proxy.InvalidateDrive(id)
	}
	a.mu.Lock()
	if cancel, ok := a.cancels[id]; ok {
		cancel()
		delete(a.cancels, id)
	}
	delete(a.runners, id)
	delete(a.scriptCrawlers, id)
	a.mu.Unlock()
}

// listDriveDirChildren 实现 AdminServer.ListDriveDirChildren：
// 列指定 drive 在 parentID 下的直接子目录，仅返回目录条目（IsDir=true），文件忽略。
//
// parentID 为空时使用 drive 实例的 RootID()。用户在"设置跳过目录"弹窗里
// 浏览的是整个网盘逻辑根，方便从根目录起逐层挑跳过点。
//
// 性能优化：p115 的 Driver.List 走 SDK 的 ListWithLimit，会把目录里全部文件 +
// 目录分页拉完才返回；某些 115 根目录累积了几万个视频，单次列目录可能卡几十
// 秒（叠加 driver 的 2s 间隔限频）。所以 p115 走 ListDirsOnly 快路径：单页
// (1150)、按 file_type 排序，扫一遍只挑目录条目，1 次 API 调用搞定。其它网盘
// 走标准 List + IsDir 过滤 —— 它们的根目录通常不会有几万个文件。
//
// drive 未挂载（如凭证错误未通过 Init）时返回 error；前端展示 5xx 给用户。
type driveNotAttachedError struct {
	driveID   string
	lastError string
}

func (e *driveNotAttachedError) Error() string {
	message := fmt.Sprintf("drive %s not attached", e.driveID)
	if e.lastError != "" {
		message += ": " + e.lastError
	}
	return message
}

func (a *App) currentDriveNotAttachedError(ctx context.Context, driveID string) error {
	err := &driveNotAttachedError{driveID: driveID}
	if a != nil && a.cat != nil {
		if d, getErr := a.cat.GetDrive(ctx, driveID); getErr == nil && d != nil {
			err.lastError = strings.TrimSpace(d.LastError)
		}
	}
	return err
}

func (a *App) listDriveDirChildren(ctx context.Context, driveID, parentID string) (children []api.DriveDirEntry, resultErr error) {
	taskCtx, done, admitted := a.registerDriveTaskContext(ctx, driveID, 0)
	if !admitted {
		return nil, fmt.Errorf("drive %s configuration is waiting to take effect", driveID)
	}
	defer done()
	ctx = taskCtx
	defer func() {
		// Closing the directory picker (or navigating away) cancels its request;
		// that says nothing about the provider's connection state.
		if errors.Is(resultErr, context.Canceled) {
			return
		}
		var notAttached *driveNotAttachedError
		if errors.As(resultErr, &notAttached) && notAttached.lastError != "" {
			// The attach path already persisted the provider's root cause. A
			// directory picker cannot add new information while no driver exists,
			// so do not replace that cause with a generic secondary error.
			return
		}
		if resultErr != nil {
			a.recordDriveRuntimeStatus(driveID, "error", resultErr.Error())
			return
		}
		a.recordDriveRuntimeStatus(driveID, "ok", "")
	}()

	drv, ok := a.registry.Get(driveID)
	if !ok {
		return nil, a.currentDriveNotAttachedError(ctx, driveID)
	}
	if parentID == "" {
		parentID = drv.RootID()
	}
	// This interactive operation owns its transport retries. The scanner owns
	// retries for background discovery; adding them to Driver.List would stack
	// both policies. Keep one deadline across requests and backoff waits.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	entries, err := readretry.Do(ctx, func() ([]drives.Entry, error) {
		// p115 fast path avoids fetching pages of files just to show directories.
		if fast, ok := drv.(interface {
			ListDirsOnly(context.Context, string) ([]drives.Entry, error)
		}); ok {
			return fast.ListDirsOnly(ctx, parentID)
		}
		return drv.List(ctx, parentID)
	}, readretry.Options{OnRetry: func(retry int, delay time.Duration, err error) {
		applog.Warn(ctx, "directory listing read failed; retrying", err,
			"component", applog.ComponentDrive,
			"stage", "dirtree",
			"driveId", driveID,
			"directoryId", parentID,
			"retry", retry,
			"maxRetries", readretry.MaxRetries,
			"delay", delay,
		)
	}})
	if err != nil {
		return nil, fmt.Errorf("list drive %s parent %s: %w", driveID, parentID, err)
	}
	out := make([]api.DriveDirEntry, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		out = append(out, api.DriveDirEntry{ID: e.ID, Name: e.Name})
	}
	return out, nil
}
