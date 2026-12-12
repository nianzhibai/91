package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/config"
	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
)

func TestCleanupLegacyDeletedCrawlersRemovesOnlyUnconfiguredSources(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	previewDir := filepath.Join(root, "previews")
	cat, err := catalog.Open(filepath.Join(root, "catalog.db"))
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	ghostID := "crawler-deleted"
	activeID := "crawler-active"
	targetID := "target-drive"
	for _, drive := range []*catalog.Drive{
		{
			ID: ghostID, Kind: scriptcrawler.Kind, Name: "Deleted", RootID: "/",
			Credentials: map[string]string{"upload_drive_id": targetID},
		},
		{
			ID: activeID, Kind: scriptcrawler.Kind, Name: "Active", RootID: "/",
			Credentials: map[string]string{"script_path": "/tmp/active.py"},
		},
		{ID: targetID, Kind: "pikpak", Name: "Target", RootID: ""},
	} {
		if err := cat.UpsertDrive(ctx, drive); err != nil {
			t.Fatalf("seed drive %s: %v", drive.ID, err)
		}
	}

	ghostDir := filepath.Join(root, "scriptcrawlers", ghostID)
	if err := os.MkdirAll(filepath.Join(ghostDir, "videos"), 0o755); err != nil {
		t.Fatalf("mkdir ghost storage: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ghostDir, "videos", "source.mp4"), []byte("local"), 0o644); err != nil {
		t.Fatalf("write ghost video: %v", err)
	}
	activeDir := filepath.Join(root, "scriptcrawlers", activeID)
	if err := os.MkdirAll(activeDir, 0o755); err != nil {
		t.Fatalf("mkdir active storage: %v", err)
	}
	activeSentinel := filepath.Join(activeDir, "keep.txt")
	if err := os.WriteFile(activeSentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write active sentinel: %v", err)
	}

	now := time.Now()
	localVideoID := scriptcrawler.BuildVideoID(ghostID, "source")
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: localVideoID, DriveID: ghostID, FileID: "source.mp4", FileName: "source.mp4",
		Title: "Local", Size: 5, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed local crawler video: %v", err)
	}
	migratedVideoID := scriptcrawler.BuildVideoID(ghostID, "migrated")
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: migratedVideoID, DriveID: targetID, FileID: "remote-file", FileName: "remote.mp4",
		Title: "Migrated", Size: 10, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed migrated crawler video: %v", err)
	}
	if err := cat.MarkCrawlerSourceSeen(ctx, scriptcrawler.Kind, ghostID, "source", "imported", localVideoID, "", 5); err != nil {
		t.Fatalf("seed crawler source history: %v", err)
	}

	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
	stats, err := app.cleanupLegacyDeletedCrawlers(ctx)
	if err != nil {
		t.Fatalf("cleanup legacy crawlers: %v", err)
	}
	if stats.RemovedCrawlers != 1 || stats.RemovedVideos != 1 {
		t.Fatalf("cleanup stats = %+v, want one crawler and one local video", stats)
	}
	if _, err := cat.GetDrive(ctx, ghostID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ghost drive lookup error = %v, want sql.ErrNoRows", err)
	}
	if _, err := cat.GetVideo(ctx, localVideoID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("local ghost video lookup error = %v, want sql.ErrNoRows", err)
	}
	if _, err := cat.GetVideo(ctx, migratedVideoID); err != nil {
		t.Fatalf("migrated video should survive cleanup: %v", err)
	}
	if sourceIDs, err := cat.ListCrawlerSourceIDs(ctx, scriptcrawler.Kind, ghostID); err != nil || len(sourceIDs) != 1 || sourceIDs[0] != "migrated" {
		t.Fatalf("crawler source IDs = %#v err=%v, want only preserved migrated video", sourceIDs, err)
	}
	if _, err := os.Stat(ghostDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ghost storage stat error = %v, want not exist", err)
	}
	if _, err := os.Stat(activeSentinel); err != nil {
		t.Fatalf("active crawler storage changed: %v", err)
	}
	if _, err := cat.GetDrive(ctx, activeID); err != nil {
		t.Fatalf("active crawler was removed: %v", err)
	}

	second, err := app.cleanupLegacyDeletedCrawlers(ctx)
	if err != nil {
		t.Fatalf("repeat cleanup: %v", err)
	}
	if second.RemovedCrawlers != 0 || second.RemovedVideos != 0 {
		t.Fatalf("repeat cleanup stats = %+v, want zero", second)
	}
}

func TestCleanupOrphanCrawlerArtifactsRemovesTempOnly(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	previewDir := filepath.Join(root, "previews")
	cat, err := catalog.Open(filepath.Join(root, "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })

	// Prepare active crawler with an imported script revision, orphan import dir,
	// abandoned .crawl workspace, leftover .part files, and real committed files.
	scriptRoot := filepath.Join(root, "crawler-scripts")
	activeImportDir := filepath.Join(scriptRoot, "import-active")
	orphanImportDir := filepath.Join(scriptRoot, "import-orphan")
	if err := os.MkdirAll(activeImportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(orphanImportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activeImportDir, "active.py"), []byte("active"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanImportDir, "stale.py"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cat.UpsertDrive(ctx, &catalog.Drive{
		ID: "crawler-1", Kind: scriptcrawler.Kind, Name: "Active", RootID: "/",
		Credentials: map[string]string{"script_file": "import-active/active.py"},
	}); err != nil {
		t.Fatal(err)
	}

	driveDir := filepath.Join(root, "scriptcrawlers", "crawler-1")
	orphanWorkspace := filepath.Join(driveDir, ".crawl", "task-crashed")
	if err := os.MkdirAll(orphanWorkspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanWorkspace, "job.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"videos", "thumbs"} {
		if err := os.MkdirAll(filepath.Join(driveDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keepVideo := filepath.Join(driveDir, "videos", "committed.mp4")
	orphanVideoPart := filepath.Join(driveDir, "videos", "aborted.mp4.part")
	pendingVideoPart := filepath.Join(driveDir, "videos", "pending-publish.mp4.part")
	pendingVideoFinal := filepath.Join(driveDir, "videos", "pending-publish.mp4")
	keepThumb := filepath.Join(driveDir, "thumbs", "committed.jpg")
	orphanThumbPart := filepath.Join(driveDir, "thumbs", "aborted.jpg.part")
	commonThumbsDir := filepath.Join(previewDir, "thumbs")
	if err := os.MkdirAll(commonThumbsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pendingVideoID := scriptcrawler.BuildVideoID("crawler-1", "pending-publish")
	now := time.Now()
	if err := cat.UpsertVideo(ctx, &catalog.Video{
		ID: pendingVideoID, DriveID: "crawler-1", FileID: "pending-publish.mp4", FileName: "pending-publish.mp4",
		Title: "Committed Before Crash", Size: 7, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	pendingCommonThumbPart := filepath.Join(commonThumbsDir, pendingVideoID+".jpg.part")
	pendingCommonThumbFinal := filepath.Join(commonThumbsDir, pendingVideoID+".jpg")
	orphanCommonThumbPart := filepath.Join(commonThumbsDir, "nonexistent-video.jpg.part")

	for _, f := range []string{keepVideo, orphanVideoPart, pendingVideoPart, keepThumb, orphanThumbPart, pendingCommonThumbPart, orphanCommonThumbPart} {
		if err := os.WriteFile(f, []byte("payload"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	app := &App{cat: cat, cfg: &config.Config{Storage: config.Storage{LocalPreviewDir: previewDir}}}
	stats, err := app.cleanupOrphanCrawlerArtifacts(ctx)
	if err != nil {
		t.Fatalf("cleanup orphan artifacts: %v", err)
	}
	if stats.ReconciledPartFiles != 2 || stats.RemovedWorkspaces != 1 || stats.RemovedPartFiles != 3 || stats.RemovedScriptImports != 1 {
		t.Fatalf("stats = %+v, want reconciled=2 workspaces=1 parts=3 imports=1", stats)
	}
	for _, gone := range []string{orphanWorkspace, orphanVideoPart, orphanThumbPart, orphanCommonThumbPart, pendingVideoPart, pendingCommonThumbPart, orphanImportDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed/promoted, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{keepVideo, keepThumb, pendingVideoFinal, pendingCommonThumbFinal, filepath.Join(activeImportDir, "active.py")} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s preserved/reconciled, stat err=%v", kept, err)
		}
	}
}
