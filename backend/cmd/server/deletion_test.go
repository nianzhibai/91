package main

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/api"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/proxy"
	"github.com/nianzhibai/91/backend/internal/scanner"
)

func seedDeferredVideoAssets(t *testing.T) (*App, *catalog.Video, []string, string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	dbPath := filepath.Join(root, "catalog.db")
	cat, err := catalog.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "previews")
	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: dir}}}
	t.Cleanup(func() { _ = app.cat.Close() })
	now := time.Now()
	video := &catalog.Video{
		ID: "deferred-video", DriveID: "source-drive", FileID: "source.mp4", FileName: "source.mp4",
		Title: "Original", Size: 4096, ThumbnailURL: "/p/thumb/deferred-video",
		PreviewLocal: "deferred-video.mp4", PreviewStatus: "ready", SampledSHA256: "sampled", FingerprintStatus: "ready",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := cat.UpsertVideo(ctx, video); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		mediaasset.PreviewPath(dir, video.ID),
		mediaasset.ThumbnailPath(dir, video.ID),
		mediaasset.ShortsBackgroundPath(dir, video.ID),
	}
	for _, p := range paths {
		writeTestFile(t, p, "retained asset")
	}
	return app, video, paths, dbPath
}

func TestDeletedVideoAssetGraceAndCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("undo during grace retains assets and skips cover regeneration", func(t *testing.T) {
		app, video, paths, _ := seedDeferredVideoAssets(t)
		originalFile := filepath.Join(t.TempDir(), "clip.mp4")
		writeTestFile(t, originalFile, "original")
		invalidations := 0
		app.onTagsChanged = func() { invalidations++ }

		res, err := app.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{})
		if err != nil || !res.OK || res.DeletedSource {
			t.Fatalf("delete = %+v err=%v", res, err)
		}
		if deleted, _ := app.cat.IsDeletedVideoCandidate(ctx, video.ID, video.DriveID, video.FileID, "", video.FileName, video.Size); !deleted {
			t.Fatal("tombstone missing")
		}
		items, _, _ := app.cat.ListDeletedVideos(ctx, catalog.ListParams{Page: 1, PageSize: 10})
		deadline := time.UnixMilli(items[0].AssetCleanupAfter)
		if delay := deadline.Sub(time.UnixMilli(items[0].DeletedAt)); delay < videoDeletionGracePeriod-time.Second || delay > videoDeletionGracePeriod {
			t.Fatalf("grace delay = %s", delay)
		}
		if err := app.cleanupExpiredDeletedVideoAssets(ctx, deadline.Add(-time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			assertPathExists(t, p, true)
		}

		if err := app.restoreDeletedVideo(ctx, video.ID); err != nil {
			t.Fatal(err)
		}
		if restored, err := app.cat.GetVideo(ctx, video.ID); err != nil || restored.PreviewLocal != video.PreviewLocal || restored.PreviewStatus != "ready" || restored.ThumbnailURL != video.ThumbnailURL {
			t.Fatalf("restored = %+v err=%v", restored, err)
		}
		if counts, err := app.cat.CountDueGeneration(ctx, video.DriveID, true, time.Now()); err != nil || counts.Media != 1 || counts.Thumbnails != 0 || invalidations != 1 {
			t.Fatalf("undo counts = %+v inv=%d err=%v", counts, invalidations, err)
		}
		if err := app.cleanupExpiredDeletedVideoAssets(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			assertPathExists(t, p, true)
		}
		assertPathExists(t, originalFile, true)
	})

	t.Run("expired assets clean after restart and post-grace undo cleans before rediscovery", func(t *testing.T) {
		app, video, paths, dbPath := seedDeferredVideoAssets(t)
		if err := app.cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, catalog.DeleteVideoTombstoneOptions{AssetCleanupAfter: time.Now().Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
		_ = app.cat.Close()
		var err error
		app.cat, err = catalog.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.cleanupExpiredDeletedVideoAssets(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			assertPathExists(t, p, false)
		}
		if deleted, _ := app.cat.IsVideoDeleted(ctx, video.ID); !deleted {
			t.Fatal("cleanup removed blacklist")
		}

		app2, video2, paths2, _ := seedDeferredVideoAssets(t)
		_ = app2.cat.DeleteVideoWithTombstoneOptions(ctx, video2.ID, catalog.DeleteVideoTombstoneOptions{AssetCleanupAfter: time.Now().Add(-time.Second)})
		if err := app2.restoreDeletedVideo(ctx, video2.ID); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths2 {
			assertPathExists(t, p, false)
		}
		if _, err := app2.cat.GetVideo(ctx, video2.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("post-grace restore recreated row: %v", err)
		}
		if deleted, _ := app2.cat.IsVideoDeleted(ctx, video2.ID); deleted {
			t.Fatal("blacklist remained after undo")
		}
	})

	t.Run("stale expired snapshot cannot delete newer deletion in grace", func(t *testing.T) {
		app, video, paths, _ := seedDeferredVideoAssets(t)
		_ = app.cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, catalog.DeleteVideoTombstoneOptions{AssetCleanupAfter: time.Now().Add(-time.Second)})
		ids, err := app.cat.ListExpiredDeletedVideoAssets(ctx, time.Now(), 10)
		if err != nil || len(ids) != 1 {
			t.Fatalf("snapshot = %v err=%v", ids, err)
		}
		_ = app.cat.RecordSourceDeleted(ctx, video)
		_ = app.cat.UpsertVideo(ctx, video)
		if _, err := app.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := app.cleanupDeletedVideoAssets(ctx, ids[0], time.Now(), false); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			assertPathExists(t, p, true)
		}
	})
}

func TestDeleteVideoSourceRemoval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("Remove fallback and SourceRemover metadata", func(t *testing.T) {
		app, video, paths, _ := seedDeferredVideoAssets(t)
		drv := &serverRemovableFakeDrive{id: video.DriveID}
		app.registry = proxy.NewRegistry()
		app.registry.Set(drv.ID(), drv)
		if res, err := app.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{DeleteSource: true}); err != nil || !res.DeletedSource {
			t.Fatalf("delete = %+v err=%v", res, err)
		}
		if drv.removedFileID != video.FileID {
			t.Fatalf("removed = %q", drv.removedFileID)
		}
		for _, p := range paths {
			assertPathExists(t, p, false)
		}
		items, _, _ := app.cat.ListDeletedVideos(ctx, catalog.ListParams{Page: 1, PageSize: 10})
		if len(items) != 1 || !items[0].SourceDeleted {
			t.Fatalf("tombstones = %+v", items)
		}

		cat, _ := openTestCatalog(t)
		now := time.Now()
		_ = cat.UpsertVideo(ctx, &catalog.Video{
			ID: "rich", DriveID: "rich-drive", FileID: "fid", ParentID: "pdir", FileName: "clip.mp4",
			Title: "Rich", Size: 123, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		})
		richDrv := &serverSourceRemovableFakeDrive{id: "rich-drive"}
		reg := proxy.NewRegistry()
		reg.Set(richDrv.ID(), richDrv)
		app2 := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: t.TempDir()}}, cat: cat, registry: reg}
		if res, err := app2.deleteVideo(ctx, "rich", catalog.VideoDeletionOptions{DeleteSource: true}); err != nil || !res.DeletedSource || richDrv.fallbackRemoveCalled {
			t.Fatalf("rich delete = %+v fallback=%v err=%v", res, richDrv.fallbackRemoveCalled, err)
		}
		want := drives.SourceFile{FileID: "fid", ParentID: "pdir", Name: "clip.mp4", Size: 123}
		if richDrv.removedSource != want {
			t.Fatalf("removedSource = %+v want %+v", richDrv.removedSource, want)
		}
	})

	t.Run("scriptcrawler source and assets", func(t *testing.T) {
		root := t.TempDir()
		localDir := filepath.Join(root, "previews")
		cat, _ := openTestCatalog(t)
		_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "crawler-main", Kind: scriptcrawler.Kind, Name: "Crawler", RootID: "/"})
		app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat, registry: proxy.NewRegistry()}
		srcDir := app.scriptCrawlerDriveDir("crawler-main")
		app.registry.Set("crawler-main", scriptcrawler.New(scriptcrawler.Config{ID: "crawler-main", RootDir: srcDir}))
		files := []string{
			filepath.Join(srcDir, "videos", "source.mp4"),
			filepath.Join(srcDir, "thumbs", "source.jpg"),
			filepath.Join(localDir, "scriptcrawler-crawler-main-source.mp4"),
			filepath.Join(localDir, "thumbs", "scriptcrawler-crawler-main-source.jpg"),
		}
		for _, f := range files {
			writeTestFile(t, f, "file")
		}
		now := time.Now()
		_ = cat.UpsertVideo(ctx, &catalog.Video{
			ID: "scriptcrawler-crawler-main-source", DriveID: "crawler-main", FileID: "source.mp4", FileName: "source.mp4",
			Ext: "mp4", Title: "Crawler", PreviewLocal: files[2], PreviewStatus: "ready",
			ThumbnailURL: "/p/thumb/scriptcrawler-crawler-main-source", Size: 456, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
		})
		if res, err := app.deleteVideo(ctx, "scriptcrawler-crawler-main-source", catalog.VideoDeletionOptions{DeleteSource: true}); err != nil || !res.DeletedSource {
			t.Fatalf("delete crawler video = %+v err=%v", res, err)
		}
		for _, f := range files {
			assertPathExists(t, f, false)
		}
		if deleted, _ := cat.IsVideoDeleted(ctx, "scriptcrawler-crawler-main-source"); !deleted {
			t.Fatal("crawler tombstone missing")
		}
	})
}

func TestCleanupDriveVideosForDeletePreservesLocalOriginals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	localDir := filepath.Join(root, "previews")
	originalVideo := filepath.Join(root, "local-videos", "clip.mp4")
	writeTestFile(t, originalVideo, "original")
	cat, _ := openTestCatalog(t)
	_ = cat.UpsertDrive(ctx, &catalog.Drive{ID: "local-main", Kind: "localstorage", RootID: "/", Credentials: map[string]string{"path": filepath.Dir(originalVideo)}})

	assets := []string{
		filepath.Join(localDir, "localstorage-local-main-file.mp4"),
		filepath.Join(localDir, "thumbs", "localstorage-local-main-file.jpg"),
		mediaasset.ShortsBackgroundPath(localDir, "localstorage-local-main-file"),
	}
	for _, p := range assets {
		writeTestFile(t, p, "generated")
	}
	now := time.Now()
	_ = cat.UpsertVideo(ctx, &catalog.Video{ID: "localstorage-local-main-file", DriveID: "local-main", FileID: "f", PreviewLocal: assets[0], PreviewStatus: "ready", ThumbnailURL: "/p/thumb/localstorage-local-main-file", PublishedAt: now, CreatedAt: now, UpdatedAt: now})
	_ = cat.UpsertVideo(ctx, &catalog.Video{ID: "pikpak-other", DriveID: "PikPak", FileID: "o", PublishedAt: now, CreatedAt: now, UpdatedAt: now})

	app := &App{cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: localDir}}, cat: cat, registry: proxy.NewRegistry()}
	if removed, err := app.cleanupDriveVideosForDelete(ctx, "local-main"); err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, err := cat.GetVideo(ctx, "localstorage-local-main-file"); err != sql.ErrNoRows {
		t.Fatalf("deleted video err = %v", err)
	}
	if _, err := cat.GetVideo(ctx, "pikpak-other"); err != nil {
		t.Fatalf("other drive video missing: %v", err)
	}
	for _, p := range assets {
		assertPathExists(t, p, false)
	}
	assertPathExists(t, originalVideo, true)
}

func TestBlacklistSourceDeleteBatchAndGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("batch and targeted runs track counts and keep failures pending", func(t *testing.T) {
		cat, _ := openTestCatalog(t)
		now := time.Now()
		for _, v := range []*catalog.Video{
			{ID: "ok-1", DriveID: "drv", FileID: "f1", ParentID: "p1", FileName: "1.mp4", Size: 10},
			{ID: "ok-2", DriveID: "drv", FileID: "f2", ParentID: "p2", FileName: "2.mp4", Size: 20},
			{ID: "fail-1", DriveID: "missing", FileID: "f3", FileName: "3.mp4", Size: 30},
		} {
			v.Title, v.PublishedAt, v.CreatedAt, v.UpdatedAt = v.ID, now, now, now
			_ = cat.UpsertVideo(ctx, v)
			_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, catalog.DeleteVideoTombstoneOptions{})
		}
		drv := &serverSourceRemovableFakeDrive{id: "drv"}
		reg := proxy.NewRegistry()
		reg.Set(drv.ID(), drv)
		app := &App{cat: cat, registry: reg}

		// Targeted deletion affects only ok-1.
		app.runBlacklistSourceDelete(ctx, api.BlacklistSourceDeleteRequest{IDs: []string{"ok-1"}})
		if st := app.blacklistSourceDeleteStatus(); st.State != "completed" || st.Total != 1 || st.Deleted != 1 || st.Failed != 0 {
			t.Fatalf("targeted status = %+v", st)
		}
		// Full batch on fresh status state deletes ok-2 and leaves fail-1 pending.
		app = &App{cat: cat, registry: reg}
		app.runBlacklistSourceDelete(ctx)
		if st := app.blacklistSourceDeleteStatus(); st.State != "completed" || st.Total != 2 || st.Deleted != 1 || st.Failed != 1 {
			t.Fatalf("batch status = %+v", st)
		}
		if pending, err := cat.CountDeletedVideosPendingSourceDeletion(ctx); err != nil || pending != 1 {
			t.Fatalf("pending = %d err=%v", pending, err)
		}
	})

	t.Run("explicit delete bypasses grace and removes shared file only once", func(t *testing.T) {
		app, video, paths, _ := seedDeferredVideoAssets(t)
		alias := *video
		alias.ID = "alias"
		_ = app.cat.UpsertVideo(ctx, &alias)
		if _, err := app.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{}); err != nil {
			t.Fatal(err)
		}
		rows, err := app.cat.ListDeletedVideosPendingSourceDeletion(ctx)
		if err != nil || len(rows) != 2 {
			t.Fatalf("pending = %+v err=%v", rows, err)
		}
		drv := &serverRemovableFakeDrive{id: video.DriveID}
		app.registry = proxy.NewRegistry()
		app.registry.Set(drv.ID(), drv)
		if skipped, err := app.deleteBlacklistedVideoSource(ctx, rows[0]); err != nil || skipped || drv.removedFileID != video.FileID {
			t.Fatalf("first delete skipped=%v removed=%q err=%v", skipped, drv.removedFileID, err)
		}
		drv.removedFileID = ""
		if skipped, err := app.deleteBlacklistedVideoSource(ctx, rows[1]); err != nil || !skipped || drv.removedFileID != "" {
			t.Fatalf("second delete skipped=%v removed=%q err=%v", skipped, drv.removedFileID, err)
		}
		_ = app.cleanupPendingDuplicateAssets(ctx, app.cfg.Storage.LocalPreviewDir)
		for _, p := range paths {
			assertPathExists(t, p, false)
		}
	})

	t.Run("skips reassigned source and stale snapshot after restore/re-delete", func(t *testing.T) {
		app, video, _, _ := seedDeferredVideoAssets(t)
		_, _ = app.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{})
		items, _ := app.cat.ListDeletedVideosPendingSourceDeletion(ctx)
		drv := &serverRemovableFakeDrive{id: video.DriveID}
		app.registry = proxy.NewRegistry()
		app.registry.Set(drv.ID(), drv)
		_ = app.cat.UpsertVideo(ctx, &catalog.Video{ID: "other-owner", DriveID: video.DriveID, FileID: video.FileID, Hidden: true})
		if skipped, err := app.deleteBlacklistedVideoSource(ctx, items[0]); err != nil || !skipped || drv.removedFileID != "" {
			t.Fatalf("reassigned skipped=%v removed=%q err=%v", skipped, drv.removedFileID, err)
		}

		// Restored and re-tombstoned video creates a newer tombstone generation that stale snapshot cannot claim.
		cat, _ := openTestCatalog(t)
		now := time.Now()
		v := &catalog.Video{ID: "local-upload-stale", DriveID: "local-upload", FileID: "stale.mp4", FileName: "stale.mp4", Title: "Stale", Size: 2048, PublishedAt: now, CreatedAt: now, UpdatedAt: now}
		_ = cat.UpsertVideo(ctx, v)
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, catalog.DeleteVideoTombstoneOptions{})
		snap, _ := cat.ListDeletedVideosPendingSourceDeletion(ctx)
		uDrv := &serverRestorableLocalUploadDrive{entry: &drives.Entry{ID: v.FileID, Name: v.FileName, Size: v.Size, ModTime: now}}
		reg := proxy.NewRegistry()
		reg.Set(uDrv.ID(), uDrv)
		app2 := &App{cat: cat, registry: reg}
		if err := app2.restoreDeletedVideo(ctx, v.ID); err != nil {
			t.Fatal(err)
		}
		if skipped, err := app2.deleteBlacklistedVideoSource(ctx, snap[0]); err != nil || !skipped || uDrv.removeCalls != 0 {
			t.Fatalf("after restore: skipped=%v calls=%d err=%v", skipped, uDrv.removeCalls, err)
		}
		time.Sleep(2 * time.Millisecond)
		_ = cat.DeleteVideoWithTombstoneOptions(ctx, v.ID, catalog.DeleteVideoTombstoneOptions{})
		if skipped, err := app2.deleteBlacklistedVideoSource(ctx, snap[0]); err != nil || !skipped || uDrv.removeCalls != 0 {
			t.Fatalf("newer tombstone claimed: skipped=%v calls=%d err=%v", skipped, uDrv.removeCalls, err)
		}
	})
}

func TestBlacklistSourceDeleteAndRestoreAreSerializedPerVideo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	now := time.Now()
	video := &catalog.Video{
		ID: "local-upload-race", DriveID: "local-upload", FileID: "race.mp4", FileName: "race.mp4",
		Title: "Race", Size: 2048, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	_ = cat.UpsertVideo(ctx, video)
	_ = cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, catalog.DeleteVideoTombstoneOptions{})
	snapshot, err := cat.ListDeletedVideosPendingSourceDeletion(ctx)
	if err != nil || len(snapshot) != 1 {
		t.Fatalf("snapshot = %+v err=%v", snapshot, err)
	}

	removeStarted := make(chan struct{}, 1)
	allowRemove := make(chan struct{})
	var releaseOnce sync.Once
	releaseRemove := func() { releaseOnce.Do(func() { close(allowRemove) }) }
	t.Cleanup(releaseRemove)
	drv := &serverRestorableLocalUploadDrive{
		entry:         &drives.Entry{ID: video.FileID, Name: video.FileName, Size: video.Size, ModTime: now},
		removeStarted: removeStarted, allowRemove: allowRemove,
	}
	reg := proxy.NewRegistry()
	reg.Set(drv.ID(), drv)
	app := &App{cat: cat, registry: reg}

	type delRes struct {
		skipped bool
		err     error
	}
	deleteDone := make(chan delRes, 1)
	go func() {
		skipped, err := app.deleteBlacklistedVideoSource(ctx, snapshot[0])
		deleteDone <- delRes{skipped, err}
	}()
	select {
	case <-removeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("delete did not reach provider")
	}

	restoreDone := make(chan error, 1)
	go func() { restoreDone <- app.restoreDeletedVideo(ctx, video.ID) }()
	waitUntil(t, 2*time.Second, "restore waiting on video lock", func() bool {
		app.blacklistVideoLocks.mu.Lock()
		item := app.blacklistVideoLocks.items[video.ID]
		refs := 0
		if item != nil {
			refs = item.refs
		}
		app.blacklistVideoLocks.mu.Unlock()
		return refs == 2
	})
	drv.mu.Lock()
	statCalls := drv.statCalls
	drv.mu.Unlock()
	if statCalls != 0 {
		t.Fatalf("restore inspected source during deletion: statCalls=%d", statCalls)
	}

	releaseRemove()
	if res := <-deleteDone; res.err != nil || res.skipped {
		t.Fatalf("delete result = %+v", res)
	}
	if err := <-restoreDone; err != nil {
		t.Fatalf("restore error = %v", err)
	}
	if deleted, _ := cat.IsVideoDeleted(ctx, video.ID); deleted {
		t.Fatal("tombstone remained after restore")
	}
	if _, err := cat.GetVideo(ctx, video.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted source resurrected: %v", err)
	}
}

func TestRestoreDeletedLocalUploadVideo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	now := time.Now()
	video := &catalog.Video{
		ID: "local-upload-restored", DriveID: "local-upload", FileID: "restored.mp4", FileName: "restored.mp4",
		Title: "Restored", Size: 4096, ThumbnailURL: "/p/thumb/local-upload-restored", PreviewLocal: "/tmp/restored.mp4", PreviewStatus: "ready",
		PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	_ = cat.UpsertVideo(ctx, video)
	_ = cat.DeleteVideoWithTombstoneOptions(ctx, video.ID, catalog.DeleteVideoTombstoneOptions{})

	drv := &serverRestorableLocalUploadDrive{entry: &drives.Entry{ID: video.FileID, Name: video.FileName}}
	reg := proxy.NewRegistry()
	reg.Set(drv.ID(), drv)
	tagInvalidations := 0
	app := &App{cat: cat, registry: reg, onTagsChanged: func() { tagInvalidations++ }}

	// Empty (size=0) source is rejected without lifting tombstone.
	if err := app.restoreDeletedVideo(ctx, video.ID); !errors.Is(err, catalog.ErrDeletedVideoSourceMissing) {
		t.Fatalf("empty source err = %v", err)
	}
	if deleted, _ := cat.IsVideoDeleted(ctx, video.ID); !deleted {
		t.Fatal("empty source lifted tombstone")
	}

	// Valid source restores, invalidates tags, and wakes paused generation runner.
	drv.entry.Size = video.Size
	drv.entry.ModTime = now
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	gen := &serverFakeTeaserGenerator{}
	runner := startPausedTestGeneration(t, runCtx, app, drv, gen, gen)
	if err := app.restoreDeletedVideo(ctx, video.ID); err != nil {
		t.Fatal(err)
	}
	if runner.Status().Paused || tagInvalidations != 1 {
		t.Fatalf("paused=%v inv=%d", runner.Status().Paused, tagInvalidations)
	}
	waitGenerationIdle(t, app, drv.ID())
	if restored, err := cat.GetVideo(ctx, video.ID); err != nil || restored.PreviewStatus != "ready" || restored.PreviewLocal != video.ID+".mp4" {
		t.Fatalf("restored = %+v err=%v", restored, err)
	}
}

func TestMergedSourceDeletionVerificationAndProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("protects shared migrated source and backup-restored video", func(t *testing.T) {
		app, crawler, _, _ := seedDeferredVideoAssets(t)
		target := &catalog.Video{ID: "on-target", DriveID: "remote", FileID: "remote-file", FileName: "on-target.mp4", ContentHash: "aabbcc", Size: crawler.Size}
		_ = app.cat.UpsertVideo(ctx, target)
		if err := app.cat.MigrateVideoToDrive(ctx, crawler.ID, catalog.VideoDriveMigration{DriveID: target.DriveID, FileID: target.FileID, ContentHash: "AABBCC"}); err != nil {
			t.Fatal(err)
		}
		drv := &serverRemovableFakeDrive{id: target.DriveID}
		app.registry = proxy.NewRegistry()
		app.registry.Set(drv.ID(), drv)
		if err := app.cleanupDuplicateVideoAssets(ctx); err != nil {
			t.Fatal(err)
		}
		app.runBlacklistSourceDelete(ctx)
		app.runBlacklistSourceDelete(ctx, api.BlacklistSourceDeleteRequest{IDs: []string{target.ID}})
		if drv.removedFileID != "" {
			t.Fatalf("deleted shared file %q", drv.removedFileID)
		}
		scanDrv := &serverTreeScanDrive{id: target.DriveID, entries: map[string][]drives.Entry{"root": {{ID: target.FileID, Name: "renamed.mp4", Hash: target.ContentHash, Size: target.Size}}}}
		if res, err := scanner.New(app.cat, scanDrv, []string{".mp4"}, nil, nil).Scan(ctx, "root"); err != nil || res.Tombstoned != 0 || res.Updated != 1 {
			t.Fatalf("rescan = %+v err=%v", res, err)
		}
		if v, _ := app.cat.GetVideo(ctx, crawler.ID); v.FileName != "renamed.mp4" {
			t.Fatalf("survivor = %+v", v)
		}

		// Backup-restored video deleted during grace is skipped by pending duplicate cleanup job.
		app2, video, paths, _ := seedDeferredVideoAssets(t)
		_ = app2.cat.UpsertVideo(ctx, &catalog.Video{ID: "kept", DriveID: "source-drive", FileID: "kept.mp4", Size: video.Size})
		_ = app2.cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: video.ID, CanonicalVideoID: "kept"}})
		_ = app2.cat.UpsertVideo(ctx, video)
		_, _ = app2.deleteVideo(ctx, video.ID, catalog.VideoDeletionOptions{})
		if err := app2.cleanupPendingDuplicateAssets(ctx, app2.cfg.Storage.LocalPreviewDir); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			assertPathExists(t, p, true)
		}
		if jobs, _ := app2.cat.ListDuplicateAssetCleanupJobs(ctx, 10); len(jobs) != 0 {
			t.Fatalf("jobs remained: %+v", jobs)
		}
	})

	t.Run("delete group verifies merged historical file hash before deleting", func(t *testing.T) {
		app, root, _, _ := seedDeferredVideoAssets(t)
		old := &catalog.Video{ID: "retired", DriveID: "local-upload", FileID: "restored.mp4", FileName: "restored.mp4", Size: 10, ContentHash: "old"}
		_ = app.cat.UpsertVideo(ctx, old)
		_ = app.cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: old.ID, CanonicalVideoID: root.ID}})
		other := &serverRestorableLocalUploadDrive{entry: &drives.Entry{ID: old.FileID, Name: old.FileName, Size: old.Size, Hash: "new"}}
		selected := &serverRemovableFakeDrive{id: root.DriveID}
		app.registry = proxy.NewRegistry()
		app.registry.Set(other.ID(), other)
		app.registry.Set(selected.ID(), selected)
		prev, err := app.cat.PreviewVideoDeletion(ctx, root.ID)
		if err != nil {
			t.Fatal(err)
		}
		all := true
		opts := catalog.VideoDeletionOptions{DeleteSource: true, IncludeDuplicates: &all, GroupRevision: prev.GroupRevision}
		if _, err := app.deleteVideo(ctx, root.ID, opts); err == nil || selected.removedFileID != "" || other.removeCalls != 0 {
			t.Fatalf("mismatched hash was not aborted: err=%v", err)
		}
		other.entry.Hash = old.ContentHash
		if _, err := app.deleteVideo(ctx, root.ID, opts); err != nil || other.removeCalls != 1 || selected.removedFileID != root.FileID {
			t.Fatalf("confirmed merged removal failed: err=%v other=%d sel=%q", err, other.removeCalls, selected.removedFileID)
		}
	})

	t.Run("admin merged source deletion verifies provider states", func(t *testing.T) {
		for _, tc := range []struct {
			name, storedHash, providerHash string
			missing                        bool
			wantErr                        error
			state                          string
			calls                          int
		}{
			{"confirmed", "old", "old", false, nil, catalog.MergedSourceGone, 1},
			{"already absent", "old", "", true, nil, catalog.MergedSourceGone, 0},
			{"replaced", "old", "new", false, catalog.ErrMergedSourceReplaced, catalog.MergedSourceReplaced, 0},
			{"unverified", "", "", false, catalog.ErrMergedSourceUnverified, catalog.MergedSourceRecorded, 0},
		} {
			app, kept, _, _ := seedDeferredVideoAssets(t)
			v := &catalog.Video{ID: "alias", DriveID: "local-upload", FileID: "stored.mp4", FileName: "stored.mp4", Size: 50, ContentHash: tc.storedHash}
			_ = app.cat.UpsertVideo(ctx, v)
			_ = app.cat.ApplyDuplicateVideoDeletions(ctx, []catalog.DuplicateVideoDeletion{{VideoID: v.ID, CanonicalVideoID: kept.ID}})
			drv := &serverRestorableLocalUploadDrive{}
			if !tc.missing {
				drv.entry = &drives.Entry{ID: v.FileID, Name: v.FileName, Size: v.Size, Hash: tc.providerHash}
			}
			app.registry = proxy.NewRegistry()
			app.registry.Set(drv.ID(), drv)
			app.runBlacklistSourceDelete(ctx)
			if drv.removeCalls != 0 || drv.statCalls != 0 {
				t.Fatalf("%s: blacklist batch touched auto-merged source", tc.name)
			}
			m, _ := app.cat.GetMergedVideo(ctx, v.ID)
			if err := app.deleteMergedSource(ctx, v.ID, m.SourceRevision); !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: err=%v want %v", tc.name, err, tc.wantErr)
			}
			if tc.wantErr == nil {
				if err := app.deleteMergedSource(ctx, v.ID, m.SourceRevision); err != nil {
					t.Fatalf("%s idempotent retry: %v", tc.name, err)
				}
			}
			if m, err := app.cat.GetMergedVideo(ctx, v.ID); err != nil || m.SourceState != tc.state || drv.removeCalls != tc.calls {
				t.Fatalf("%s: record=%+v calls=%d err=%v", tc.name, m, drv.removeCalls, err)
			}
			if resolved, _ := app.cat.ResolveVideoID(ctx, v.ID); resolved != kept.ID {
				t.Fatalf("%s: resolved=%s", tc.name, resolved)
			}
		}
	})
}
