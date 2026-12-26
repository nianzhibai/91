package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/scanjob"
	"github.com/nianzhibai/91/backend/internal/scanner"
)

func scanResultTestApp(t *testing.T) (*App, *serverTreeScanDrive) {
	t.Helper()
	cat, _ := openTestCatalog(t)
	const id = "scan-result-drive"
	if err := cat.UpsertDrive(context.Background(), &catalog.Drive{ID: id, Kind: "fake", Name: "Scan test", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	drv := &serverTreeScanDrive{id: id, entries: map[string][]drives.Entry{"root": {}}}
	reg := proxy.NewRegistry()
	reg.Set(id, drv)
	return &App{cat: cat, registry: reg, cfg: &config.Config{
		Scanner: config.Scanner{VideoExtensions: []string{".mp4"}},
		Storage: config.Storage{LocalPreviewDir: t.TempDir()},
	}}, drv
}

func TestScanReplacementSurvivesFirstScanAndRetainsLiveDeduplication(t *testing.T) {
	t.Parallel()
	for _, hash := range []string{"same-hash", ""} {
		t.Run("hash="+hash, func(t *testing.T) {
			app, drv := scanResultTestApp(t)
			ctx := context.Background()
			now := time.Now()
			oldName := "clip.mp4"
			if hash != "" {
				oldName = "original.mp4"
			}
			if err := app.cat.UpsertVideo(ctx, &catalog.Video{
				ID: "old-row", DriveID: drv.ID(), FileID: "old-file", FileName: oldName,
				ContentHash: hash, Size: 123, ParentID: "root", AncestorDirIDs: []string{"root"},
				Title: "Clip", CreatedAt: now, PublishedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			drv.entries["root"] = []drives.Entry{
				{ID: "replacement", Name: "clip.mp4", Hash: hash, Size: 123},
				{ID: "another-copy", Name: "clip.mp4", Hash: hash, Size: 123},
			}
			wantAdded, wantDup := 1, 1
			if hash == "" {
				wantAdded, wantDup = 2, 0
			}
			if res := app.runScan(ctx, drv.ID()); res.State != scanjob.Succeeded || res.AddedCount != wantAdded || res.DuplicateCount != wantDup {
				t.Fatalf("result = %+v", res)
			}
			items, err := app.cat.ListVideosByDrive(ctx, drv.ID())
			if err != nil || len(items) != wantAdded || !slices.ContainsFunc(items, func(v *catalog.Video) bool { return v.FileID == "replacement" }) {
				t.Fatalf("items = %+v err=%v", items, err)
			}
			if listed, _, err := app.cat.ListVideos(ctx, catalog.ListParams{PageSize: 10, SkipTotal: true}); err != nil || len(listed) != 1 {
				t.Fatalf("listed = %d err=%v, want 1", len(listed), err)
			}
			if again := app.runScan(ctx, drv.ID()); again.AddedCount != 0 || again.State != scanjob.Succeeded {
				t.Fatalf("rescan = %+v", again)
			}
		})
	}
}

type generationResetScanDrive struct {
	*serverTreeScanDrive
	resets int
	onList func()
}

func (d *generationResetScanDrive) ResetGenerationStreamForScan() { d.resets++ }
func (d *generationResetScanDrive) List(ctx context.Context, dirID string) ([]drives.Entry, error) {
	if d.onList != nil {
		d.onList()
	}
	return d.serverTreeScanDrive.List(ctx, dirID)
}

func TestRunScanStatesPersistenceAndStreamReset(t *testing.T) {
	t.Parallel()
	t.Run("partial discovery persists and clears active work", func(t *testing.T) {
		app, drv := scanResultTestApp(t)
		drv.entries["root"] = []drives.Entry{
			{ID: "failed-dir", Name: "Unavailable", IsDir: true},
			{ID: "live-file", Name: "clip.mp4", Size: 123},
		}
		drv.listErrors = map[string]error{"failed-dir": errors.New("provider unavailable")}
		res := app.runScan(context.Background(), drv.ID())
		if res.State != scanjob.Partial || res.ErrorCount != 1 || res.ScannedCount != 1 || res.AddedCount != 1 || len(res.Issues) != 1 || res.Issues[0].Stage != "discovery" {
			t.Fatalf("result = %+v", res)
		}
		if stored, err := app.cat.LatestScanResults(context.Background()); err != nil || stored[drv.ID()].State != scanjob.Partial || stored[drv.ID()].AddedCount != 1 {
			t.Fatalf("stored = %+v err=%v", stored, err)
		}
		if app.driveHasActiveWork(drv.ID()) {
			t.Fatal("finished scan kept drive busy")
		}
	})

	t.Run("fatal root failure and cancellation persist", func(t *testing.T) {
		app, drv := scanResultTestApp(t)
		drv.listErrors = map[string]error{"root": errors.New("root unavailable")}
		if res := app.runScan(context.Background(), drv.ID()); res.State != scanjob.Failed || res.ErrorCount != 1 {
			t.Fatalf("root fail = %+v", res)
		}
		if stored, _ := app.cat.LatestScanResults(context.Background()); stored[drv.ID()].State != scanjob.Failed {
			t.Fatalf("stored = %+v", stored)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if res := app.runScan(ctx, drv.ID()); res.State != scanjob.Canceled {
			t.Fatalf("cancel = %+v", res)
		}
		if stored, _ := app.cat.LatestScanResults(context.Background()); stored[drv.ID()].State != scanjob.Canceled {
			t.Fatalf("stored cancel = %+v", stored)
		}
	})

	t.Run("resets generation stream once before discovery and skips when already owned", func(t *testing.T) {
		app, base := scanResultTestApp(t)
		drv := &generationResetScanDrive{serverTreeScanDrive: base}
		app.registry.Set(drv.ID(), drv)
		for round := 1; round <= 2; round++ {
			drv.onList = func() {
				if drv.resets != round {
					t.Errorf("resets before discovery=%d want %d", drv.resets, round)
				}
			}
			if res := app.runScan(context.Background(), drv.ID()); res.State != scanjob.Succeeded || drv.resets != round {
				t.Fatalf("round %d: res=%+v resets=%d", round, res, drv.resets)
			}
		}
		if !app.beginDriveScanOrCrawl(drv.ID()) {
			t.Fatal("reserve scan failed")
		}
		defer app.endDriveScanOrCrawl(drv.ID())
		if res := app.runScan(context.Background(), drv.ID()); res.State != scanjob.Skipped || !app.scanQueued[drv.ID()] || drv.resets != 2 {
			t.Fatalf("skipped scan = %+v resets=%d", res, drv.resets)
		}
	})
}

type cleanupCancelingDrive struct {
	*serverTreeScanDrive
	cancel context.CancelFunc
}

func (d *cleanupCancelingDrive) List(ctx context.Context, dirID string) ([]drives.Entry, error) {
	if dirID == "skip-dir" {
		d.cancel()
		return nil, ctx.Err()
	}
	return d.serverTreeScanDrive.List(ctx, dirID)
}

func TestRunScanRetainsPartialCleanupCounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, stage := range []string{"missing", "skip policy", "legacy skip policy"} {
		t.Run(stage, func(t *testing.T) {
			cat, dbPath := openTestCatalog(t)
			driveCfg := &catalog.Drive{ID: "cleanup-drive", Kind: "fake", Name: "Cleanup", RootID: "root"}
			ancestors, parentID := []string{"root"}, "root"
			if stage != "missing" {
				driveCfg.SkipDirIDs = []string{"skip-dir"}
				ancestors, parentID = []string{"root", "skip-dir", "deep"}, "deep"
			}
			if stage == "legacy skip policy" {
				ancestors = nil
			}
			if err := cat.UpsertDrive(ctx, driveCfg); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			for _, id := range []string{"cleanup-a", "cleanup-b"} {
				if err := cat.UpsertVideo(ctx, &catalog.Video{
					ID: id, DriveID: driveCfg.ID, FileID: id, FileName: id + ".mp4",
					ParentID: parentID, AncestorDirIDs: ancestors, Title: id, Size: 123,
					PublishedAt: now, CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_second_cleanup BEFORE DELETE ON videos WHEN OLD.id = 'cleanup-b' BEGIN SELECT RAISE(FAIL, 'forced'); END`); err != nil {
				t.Fatal(err)
			}
			drv := &serverTreeScanDrive{id: driveCfg.ID, entries: map[string][]drives.Entry{
				"root":     {{ID: "skip-dir", Name: "Skipped", IsDir: true}},
				"skip-dir": {{ID: "deep", Name: "Deep", IsDir: true}},
				"deep":     {},
			}}
			reg := proxy.NewRegistry()
			reg.Set(drv.ID(), drv)
			app := &App{cat: cat, registry: reg, cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}, Storage: config.Storage{LocalPreviewDir: t.TempDir()}}}
			res := app.runScan(ctx, drv.ID())
			if res.State != scanjob.Partial || res.CleanedCount != 1 || res.ErrorCount != 1 {
				t.Fatalf("result = %+v", res)
			}
			if _, err := cat.GetVideo(ctx, "cleanup-a"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("cleanup-a err = %v", err)
			}
			if _, err := cat.GetVideo(ctx, "cleanup-b"); err != nil {
				t.Fatalf("cleanup-b missing: %v", err)
			}
			if stored, _ := cat.LatestScanResults(ctx); stored[drv.ID()].CleanedCount != 1 {
				t.Fatalf("stored = %+v", stored)
			}
		})
	}

	t.Run("cancellation retains cleaned count", func(t *testing.T) {
		app, base := scanResultTestApp(t)
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := app.cat.SetDriveSkipDirIDs(ctx, base.ID(), []string{"skip-dir"}); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: "exact-video", FileID: "exact-file", FileName: "exact.mp4", ParentID: "skip-dir", AncestorDirIDs: []string{"root", "skip-dir"}},
			{ID: "legacy-video", FileID: "legacy-file", FileName: "legacy.mp4", ParentID: "deep"},
		} {
			v.DriveID, v.Size, v.PublishedAt, v.CreatedAt, v.UpdatedAt = base.ID(), 123, now, now, now
			if err := app.cat.UpsertVideo(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		base.entries["root"] = []drives.Entry{{ID: "skip-dir", Name: "Skipped", IsDir: true}}
		drv := &cleanupCancelingDrive{serverTreeScanDrive: base, cancel: cancel}
		app.registry.Set(drv.ID(), drv)
		if res := app.runScan(cancelCtx, drv.ID()); res.State != scanjob.Canceled || res.CleanedCount != 1 {
			t.Fatalf("canceled result = %+v", res)
		}
		if stored, _ := app.cat.LatestScanResults(ctx); stored[drv.ID()].State != scanjob.Canceled || stored[drv.ID()].CleanedCount != 1 {
			t.Fatalf("stored = %+v", stored)
		}
	})
}

func TestScheduleScanConcurrencyAndGenerationExclusion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cat, _ := openTestCatalog(t)
	seedGenerationDrive(t, cat, "drive-a")
	seedGenerationDrive(t, cat, "drive-b")
	seedGenerationDrive(t, cat, "drive-busy")

	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: "busy", DriveID: "drive-busy", FileID: "busy", Title: "Busy", ThumbnailURL: "/p/thumb/busy",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	markMediaDone(t, cat, "busy")

	started := make(chan string, 2)
	release := make(chan struct{})
	reg := proxy.NewRegistry()
	reg.Set("drive-a", &serverBlockingListDrive{id: "drive-a", started: started, release: release})
	reg.Set("drive-b", &serverBlockingListDrive{id: "drive-b", started: started, release: release})
	app := &App{cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}}, cat: cat, registry: reg}

	gen := &serverBlockingProbeGenerator{started: make(chan string, 4), release: make(chan struct{})}
	defer close(gen.release)
	startTestGeneration(t, ctx, app, &serverFakeKindDrive{id: "drive-busy", kind: "fake"}, nil, gen)
	select {
	case <-gen.started:
	case <-time.After(2 * time.Second):
		t.Fatal("generation did not start")
	}
	if app.scheduleScan(ctx, "drive-busy") {
		t.Fatal("scheduleScan accepted drive with active generation")
	}
	if !app.scheduleScan(ctx, "drive-a") || !app.scheduleScan(ctx, "drive-b") {
		t.Fatal("concurrent scheduleScan rejected")
	}
	seen := map[string]bool{}
	deadline := time.After(time.Second)
	for len(seen) < 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-deadline:
			close(release)
			t.Fatalf("started = %v, want both drives concurrently", seen)
		}
	}
	close(release)
}

func TestRunScanMissingFileCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("clean scan removes missing immediately without tombstoning", func(t *testing.T) {
		app, drv := scanResultTestApp(t)
		localDir := app.cfg.Storage.LocalPreviewDir
		previewPath := filepath.Join(localDir, "stale.mp4")
		thumbPath := filepath.Join(localDir, "thumbs", "stale-video.jpg")
		writeTestFile(t, previewPath, "asset")
		writeTestFile(t, thumbPath, "asset")
		now := time.Now()
		if err := app.cat.UpsertVideo(ctx, &catalog.Video{
			ID: "stale-video", DriveID: drv.ID(), FileID: "stale-file", FileName: "stale.mp4",
			ParentID: "root", AncestorDirIDs: []string{"root"}, Title: "Stale", Size: 1,
			PreviewLocal: previewPath, PreviewStatus: "ready", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if res := app.runScan(ctx, drv.ID()); res.CleanedCount != 1 {
			t.Fatalf("cleaned = %d want 1", res.CleanedCount)
		}
		if _, err := app.cat.GetVideo(ctx, "stale-video"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("lookup = %v", err)
		}
		if deleted, err := app.cat.IsVideoDeleted(ctx, "stale-video"); err != nil || deleted {
			t.Fatalf("tombstone = %v %v", deleted, err)
		}
		assertPathExists(t, previewPath, false)
		assertPathExists(t, thumbPath, false)
		if res := app.runScan(ctx, drv.ID()); res.CleanedCount != 0 {
			t.Fatalf("rescan cleaned = %d", res.CleanedCount)
		}
	})

	t.Run("partial scan confirms twice and protects failed subtree and other drives", func(t *testing.T) {
		app, drv := scanResultTestApp(t)
		localDir := app.cfg.Storage.LocalPreviewDir
		healthyPreview := filepath.Join(localDir, "healthy.mp4")
		protectedPreview := filepath.Join(localDir, "protected.mp4")
		writeTestFile(t, healthyPreview, "asset")
		writeTestFile(t, protectedPreview, "asset")
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: "stale-healthy", DriveID: drv.ID(), FileID: "healthy-file", FileName: "healthy.mp4", ParentID: "healthy", AncestorDirIDs: []string{"root", "healthy"}, PreviewLocal: healthyPreview, PreviewStatus: "ready", Size: 1},
			{ID: "stale-removed-tree", DriveID: drv.ID(), FileID: "removed-file", FileName: "removed.mp4", ParentID: "removed-deep", AncestorDirIDs: []string{"root", "removed", "removed-deep"}, Size: 2},
			{ID: "protected-failed-tree", DriveID: drv.ID(), FileID: "protected-file", FileName: "protected.mp4", ParentID: "broken-deep", AncestorDirIDs: []string{"root", "broken", "broken-deep"}, PreviewLocal: protectedPreview, PreviewStatus: "ready", Size: 3},
			{ID: "other-drive-video", DriveID: "other-drive", FileID: "other-file", FileName: "other.mp4", Size: 4},
		} {
			v.Title, v.PublishedAt, v.CreatedAt, v.UpdatedAt = v.ID, now, now, now
			if err := app.cat.UpsertVideo(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		drv.entries = map[string][]drives.Entry{
			"root":    {{ID: "healthy", Name: "Healthy", IsDir: true}, {ID: "broken", Name: "Broken", IsDir: true}},
			"healthy": {},
		}
		drv.listErrors = map[string]error{"broken": errors.New("temporary list failure")}

		if first := app.runScan(ctx, drv.ID()); first.CleanedCount != 0 {
			t.Fatalf("first cleaned = %d, want 0", first.CleanedCount)
		}
		if second := app.runScan(ctx, drv.ID()); second.CleanedCount != 2 {
			t.Fatalf("second cleaned = %d, want 2", second.CleanedCount)
		}
		for _, gone := range []string{"stale-healthy", "stale-removed-tree"} {
			if _, err := app.cat.GetVideo(ctx, gone); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s lookup = %v", gone, err)
			}
		}
		for _, kept := range []string{"protected-failed-tree", "other-drive-video"} {
			if _, err := app.cat.GetVideo(ctx, kept); err != nil {
				t.Fatalf("%s missing: %v", kept, err)
			}
		}
		assertPathExists(t, healthyPreview, false)
		assertPathExists(t, protectedPreview, true)
	})
}

func TestRunScanRecoversInvalidSizeWithoutBlacklisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat, dbPath := openTestCatalog(t)
	const driveID, videoID = "size-drive", "original-public-id"
	if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: driveID, Kind: "fake", RootID: "root"}); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: videoID, DriveID: driveID, FileID: "clip", FileName: "clip.mp4", Title: "clip",
		ParentID: "root", Size: 42, Views: 7, SampledSHA256: "original", PreviewLocal: "clip.mp4", PreviewStatus: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	drv := &serverTreeScanDrive{id: driveID, entries: map[string][]drives.Entry{"root": {
		{ID: "clip", Name: "clip.mp4", Size: 0}, {ID: "new", Name: "new.mp4", Size: -1},
	}}}
	reg := proxy.NewRegistry()
	reg.Set(driveID, drv)
	app := &App{cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}, Storage: config.Storage{LocalPreviewDir: t.TempDir()}}, cat: cat, registry: reg}

	if r := app.runScan(ctx, driveID); r.State != scanjob.Succeeded || r.AddedCount != 0 || r.CleanedCount != 0 {
		t.Fatalf("invalid size scan: %+v", r)
	}
	if got, err := cat.GetVideo(ctx, videoID); err != nil || !got.Hidden || got.Size != 42 || got.PreviewLocal != "clip.mp4" {
		t.Fatalf("after invalid size: %+v %v", got, err)
	}
	_ = cat.Close()
	reopened, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	app.cat = reopened
	app.migrateHiddenVideosToTombstone(ctx)

	drv.entries["root"][0].Size, drv.entries["root"][1].Size = 42, 123
	if r := app.runScan(ctx, driveID); r.State != scanjob.Succeeded || r.UpdatedCount != 1 || r.AddedCount != 1 {
		t.Fatalf("recovery scan: %+v", r)
	}
	if got, err := reopened.GetVideo(ctx, videoID); err != nil || got.Hidden || got.Views != 7 || got.SampledSHA256 != "original" || got.PreviewLocal != "clip.mp4" {
		t.Fatalf("after recovery: %+v %v", got, err)
	}
	if _, err := app.deleteVideo(ctx, videoID, catalog.VideoDeletionOptions{}); err != nil {
		t.Fatal(err)
	}
	drv.entries["root"][0].Size = 84
	if r := app.runScan(ctx, driveID); r.State != scanjob.Succeeded || r.TombstonedCount != 1 || r.AddedCount != 0 {
		t.Fatalf("after explicit blacklist: %+v", r)
	}
}

func TestMissingFileCleanupModeUsesPresenceIntegrity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		snapshot scanner.Snapshot
		want     catalog.MissingFileCleanupMode
	}{
		{"complete", scanner.Snapshot{StartDirID: "root", EnumeratedDirIDs: map[string]struct{}{"root": {}}}, catalog.MissingFileCleanupImmediate},
		{"failed dir", scanner.Snapshot{StartDirID: "root", EnumeratedDirIDs: map[string]struct{}{"root": {}}, FailedDirIDs: map[string]struct{}{"b": {}}}, catalog.MissingFileCleanupConfirmTwice},
		{"discovery issue", scanner.Snapshot{StartDirID: "root", EnumeratedDirIDs: map[string]struct{}{"root": {}}, Issues: []scanner.Issue{{Stage: scanner.IssueDiscovery, Err: errors.New("e")}}}, catalog.MissingFileCleanupConfirmTwice},
		{"root not enumerated", scanner.Snapshot{StartDirID: "root"}, catalog.MissingFileCleanupConfirmTwice},
		{"excluded dir is intentional", scanner.Snapshot{StartDirID: "root", EnumeratedDirIDs: map[string]struct{}{"root": {}}, ExcludedDirIDs: map[string]struct{}{"skip": {}}}, catalog.MissingFileCleanupImmediate},
	} {
		if got := missingFileCleanupMode(tc.snapshot); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestRunScanSkipPolicyAndLegacyBackfill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("skip policy root scope move refresh update failure protection and cancel", func(t *testing.T) {
		cat, dbPath := openTestCatalog(t)
		localDir := t.TempDir()
		const driveID = "skip-drive"
		if err := cat.UpsertDrive(ctx, &catalog.Drive{ID: driveID, Kind: "fake", RootID: "new-root", SkipDirIDs: []string{"skip-dir"}}); err != nil {
			t.Fatal(err)
		}
		skipPreview := filepath.Join(localDir, "skip.mp4")
		skipThumb := filepath.Join(localDir, "thumbs", "skipped-video.jpg")
		writeTestFile(t, skipPreview, "asset")
		writeTestFile(t, skipThumb, "asset")
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: "skipped-video", FileID: "f-skip", FileName: "skip.mp4", ParentID: "nested", AncestorDirIDs: []string{"new-root", "skip-dir", "nested"}, PreviewLocal: skipPreview, PreviewStatus: "ready", ThumbnailURL: "/p/thumb/skipped-video"},
			{ID: "outside-root", FileID: "f-old", FileName: "old.mp4", ParentID: "old-dir", AncestorDirIDs: []string{"old-root", "old-dir"}},
			{ID: "moved-ok", FileID: "f-moved-ok", FileName: "ok.mp4", ParentID: "moved-dir", AncestorDirIDs: []string{"new-root", "skip-dir", "moved-dir"}},
			{ID: "moved-fail", FileID: "f-moved-fail", FileName: "fail.mp4", ParentID: "moved-dir", AncestorDirIDs: []string{"new-root", "skip-dir", "moved-dir"}},
		} {
			v.DriveID, v.Title, v.Size, v.PublishedAt, v.CreatedAt, v.UpdatedAt = driveID, v.ID, 123, now, now, now
			if err := cat.UpsertVideo(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, trigErr := db.ExecContext(ctx, `CREATE TRIGGER fail_moved_update BEFORE UPDATE ON videos WHEN OLD.id = 'moved-fail' BEGIN SELECT RAISE(FAIL, 'forced'); END`)
		_ = db.Close()
		if trigErr != nil {
			t.Fatal(trigErr)
		}

		drv := &serverTreeScanDrive{id: driveID, entries: map[string][]drives.Entry{
			"new-root":  {{ID: "skip-dir", Name: "Skipped", IsDir: true}, {ID: "moved-dir", Name: "Moved", IsDir: true}},
			"moved-dir": {{ID: "f-moved-ok", Name: "ok.mp4", Size: 123}, {ID: "f-moved-fail", Name: "fail.mp4", Size: 123}},
		}, listErrors: map[string]error{"skip-dir": errors.New("must not list skipped")}}
		reg := proxy.NewRegistry()
		reg.Set(driveID, drv)
		app := &App{cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}, Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat, registry: reg}
		app.runScan(ctx, driveID)

		for _, gone := range []string{"skipped-video", "outside-root"} {
			if _, err := cat.GetVideo(ctx, gone); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s lookup = %v", gone, err)
			}
		}
		if deleted, _ := cat.IsVideoDeleted(ctx, "skipped-video"); deleted {
			t.Fatal("policy cleanup created tombstone")
		}
		assertPathExists(t, skipPreview, false)
		assertPathExists(t, skipThumb, false)

		if v, err := cat.GetVideo(ctx, "moved-ok"); err != nil || !slices.Equal(v.AncestorDirIDs, []string{"new-root", "moved-dir"}) {
			t.Fatalf("moved-ok = %+v err=%v", v, err)
		}
		if v, err := cat.GetVideo(ctx, "moved-fail"); err != nil || !slices.Equal(v.AncestorDirIDs, []string{"new-root", "skip-dir", "moved-dir"}) {
			t.Fatalf("seen video removed on update error: %+v err=%v", v, err)
		}

		// Canceling skip policy before next scan keeps video.
		if err := cat.SetDriveSkipDirIDs(ctx, driveID, []string{"moved-dir"}); err != nil {
			t.Fatal(err)
		}
		if err := cat.SetDriveSkipDirIDs(ctx, driveID, nil); err != nil {
			t.Fatal(err)
		}
		app.runScan(ctx, driveID)
		if _, err := cat.GetVideo(ctx, "moved-ok"); err != nil {
			t.Fatalf("canceled skip policy removed video: %v", err)
		}
	})

	t.Run("legacy backfill skips empty avoids repeat tracks per-dir and isolates malformed state", func(t *testing.T) {
		cat, dbPath := openTestCatalog(t)
		const driveID = "legacy-drive"
		driveCfg := &catalog.Drive{ID: driveID, Kind: "fake", RootID: "root", SkipDirIDs: []string{"no-legacy-skip"}}
		if err := cat.UpsertDrive(ctx, driveCfg); err != nil {
			t.Fatal(err)
		}
		noLegacyDrv := &serverTreeScanDrive{id: driveID, listErrors: map[string]error{"no-legacy-skip": errors.New("must not list")}, listCalls: map[string]int{}}
		app := &App{cfg: &config.Config{Scanner: config.Scanner{VideoExtensions: []string{".mp4"}}}, cat: cat}
		if res, err := app.cleanupSkippedDriveVideos(ctx, noLegacyDrv, driveCfg, nil, scanner.NewRateLimitBudget()); err != nil || res.ProtectUnlocated || noLegacyDrv.listCalls["no-legacy-skip"] != 0 {
			t.Fatalf("no-legacy cleanup = %+v calls=%v err=%v", res, noLegacyDrv.listCalls, err)
		}

		// Seed two legacy rows (no AncestorDirIDs) under good-skip and broken-skip.
		driveCfg.SkipDirIDs = []string{"good-skip", "broken-skip"}
		if err := cat.UpsertDrive(ctx, driveCfg); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: "good-legacy", DriveID: driveID, FileID: "g", FileName: "g.mp4", ParentID: "good-deep", Size: 1, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
			{ID: "broken-legacy", DriveID: driveID, FileID: "b", FileName: "b.mp4", ParentID: "broken-deep", Size: 2, PublishedAt: now, CreatedAt: now, UpdatedAt: now},
		} {
			if err := cat.UpsertVideo(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		drv := &serverTreeScanDrive{
			id: driveID,
			entries: map[string][]drives.Entry{
				"good-skip":   {{ID: "good-deep", IsDir: true}},
				"good-deep":   {},
				"broken-skip": {{ID: "broken-deep", IsDir: true}},
			},
			listErrors: map[string]error{"broken-deep": errors.New("list failure")},
			listCalls:  map[string]int{},
		}
		res, err := app.cleanupSkippedDriveVideos(ctx, drv, driveCfg, nil, scanner.NewRateLimitBudget())
		if err != nil || !res.ProtectUnlocated {
			t.Fatalf("first legacy cleanup = %+v err=%v", res, err)
		}
		if _, err := cat.GetVideo(ctx, "good-legacy"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("good-legacy err = %v", err)
		}
		if _, err := cat.GetVideo(ctx, "broken-legacy"); err != nil {
			t.Fatalf("broken-legacy removed: %v", err)
		}
		state, _ := cat.GetDriveSkipCleanupState(ctx, driveID)
		if !equalDirIDSets(state.LegacyDoneDirIDs, []string{"good-skip", "no-legacy-skip"}) {
			t.Fatalf("legacy done = %v", state.LegacyDoneDirIDs)
		}
		goodCalls, brokenCalls := drv.listCalls["good-skip"], drv.listCalls["broken-skip"]
		if _, err := app.cleanupSkippedDriveVideos(ctx, drv, driveCfg, nil, scanner.NewRateLimitBudget()); err != nil {
			t.Fatal(err)
		}
		if drv.listCalls["good-skip"] != goodCalls || drv.listCalls["broken-skip"] <= brokenCalls {
			t.Fatalf("calls = %v, want good unchanged and broken retried", drv.listCalls)
		}

		// Nonfatal malformed cleanup state reports partial without blocking discovery or presence cleanup.
		if err := cat.UpsertVideo(ctx, &catalog.Video{
			ID: "stale-video", DriveID: driveID, FileID: "stale", FileName: "stale.mp4",
			ParentID: "root", AncestorDirIDs: []string{"root"}, Size: 1, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, execErr := db.ExecContext(ctx, `UPDATE drives SET skip_cleanup_dir_ids = 'not-json' WHERE id = ?`, driveID)
		_ = db.Close()
		if execErr != nil {
			t.Fatal(execErr)
		}
		reg := proxy.NewRegistry()
		reg.Set(driveID, &serverTreeScanDrive{id: driveID, entries: map[string][]drives.Entry{
			"root": {{ID: "new-video", Name: "new.mp4", Size: 123}},
		}})
		app.registry = reg
		scanRes := app.runScan(ctx, driveID)
		if scanRes.State != scanjob.Partial || scanRes.ErrorCount == 0 {
			t.Fatalf("malformed policy scan = %+v", scanRes)
		}
		if _, err := cat.GetVideo(ctx, "fake-"+driveID+"-new-video"); err != nil {
			t.Fatalf("normal scan blocked: %v", err)
		}
		if _, err := cat.GetVideo(ctx, "stale-video"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("presence cleanup downgraded: %v", err)
		}
	})
}
