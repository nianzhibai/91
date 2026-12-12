package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nianzhibai/91/backend/internal/drives/scriptcrawler"
	"github.com/nianzhibai/91/backend/internal/persistence"
)

type orphanCrawlerArtifactStats struct {
	ReconciledPartFiles  int
	RemovedWorkspaces    int
	RemovedPartFiles     int
	RemovedScriptImports int
}

// cleanupOrphanCrawlerArtifacts runs once at startup after InterruptCrawlerTasks
// and before any crawler or HTTP handler starts. First it reconciles any staged
// *.part video/thumbnail whose catalog admission already committed before a
// crash; then it removes genuinely orphaned temporary artifacts (.crawl/<taskID>
// workspaces, uncommitted *.part downloads, and unreferenced
// crawler-scripts/import-* revision directories).
func (a *App) cleanupOrphanCrawlerArtifacts(ctx context.Context) (orphanCrawlerArtifactStats, error) {
	stats := orphanCrawlerArtifactStats{}
	if a == nil || a.cat == nil || a.cfg == nil {
		return stats, nil
	}
	var errs []error

	// 1. Clean abandoned .crawl workspaces and reconcile/clean *.part staging files per crawler drive dir.
	root := a.scriptCrawlerRootDir()
	if driveDirs, err := os.ReadDir(root); err == nil {
		for _, entry := range driveDirs {
			if ctx.Err() != nil {
				return stats, errors.Join(append(errs, ctx.Err())...)
			}
			if !entry.IsDir() {
				continue
			}
			driveID := entry.Name()
			driveDir := filepath.Join(root, driveID)
			crawlDir := filepath.Join(driveDir, ".crawl")
			if subEntries, err := os.ReadDir(crawlDir); err == nil {
				for _, sub := range subEntries {
					target := filepath.Join(crawlDir, sub.Name())
					if err := os.RemoveAll(target); err != nil {
						errs = append(errs, fmt.Errorf("remove orphan crawl workspace %s: %w", target, err))
					} else {
						stats.RemovedWorkspaces++
					}
				}
			}
			for _, subDir := range []string{"videos", "thumbs"} {
				dir := filepath.Join(driveDir, subDir)
				files, err := os.ReadDir(dir)
				if err != nil {
					continue
				}
				for _, f := range files {
					if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".part") {
						continue
					}
					target := filepath.Join(dir, f.Name())
					finalName := f.Name()[:len(f.Name())-len(".part")]
					finalPath := filepath.Join(dir, finalName)
					reconciled, recErr := a.reconcileCommittedCrawlerPart(ctx, driveID, subDir, finalName, target, finalPath)
					if recErr != nil {
						errs = append(errs, recErr)
						continue
					}
					if reconciled {
						stats.ReconciledPartFiles++
						continue
					}
					if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
						errs = append(errs, fmt.Errorf("remove orphan part file %s: %w", target, err))
					} else {
						stats.RemovedPartFiles++
					}
				}
			}
		}
	}

	// Reconcile or remove leftover *.part files in shared common thumbs dir.
	if commonThumbs := a.commonThumbsDir(); commonThumbs != "" {
		if files, err := os.ReadDir(commonThumbs); err == nil {
			for _, f := range files {
				if ctx.Err() != nil {
					return stats, errors.Join(append(errs, ctx.Err())...)
				}
				if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".part") {
					continue
				}
				target := filepath.Join(commonThumbs, f.Name())
				finalName := f.Name()[:len(f.Name())-len(".part")]
				finalPath := filepath.Join(commonThumbs, finalName)
				reconciled, recErr := a.reconcileCommittedCommonThumbPart(ctx, finalName, target, finalPath)
				if recErr != nil {
					errs = append(errs, recErr)
					continue
				}
				if reconciled {
					stats.ReconciledPartFiles++
					continue
				}
				if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
					errs = append(errs, fmt.Errorf("remove orphan common thumb part %s: %w", target, err))
				} else {
					stats.RemovedPartFiles++
				}
			}
		}
	}

	// 2. Clean unreferenced crawler-scripts/import-* revision directories.
	scriptImportRoot, err := filepath.Abs(filepath.Join(filepath.Dir(a.cfg.Storage.LocalPreviewDir), "crawler-scripts"))
	if err != nil {
		return stats, errors.Join(append(errs, err)...)
	}
	importEntries, err := os.ReadDir(scriptImportRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return stats, errors.Join(errs...)
		}
		return stats, errors.Join(append(errs, err)...)
	}
	driveRows, err := a.cat.ListDrives(ctx)
	if err != nil {
		return stats, errors.Join(append(errs, fmt.Errorf("list drives for script gc: %w", err))...)
	}
	activeDirs := make(map[string]struct{})
	for _, d := range driveRows {
		if d == nil || d.Kind != scriptcrawler.Kind {
			continue
		}
		resolved, pathErr := scriptcrawler.ScriptPath(d.Credentials, scriptImportRoot)
		if pathErr != nil || resolved == "" {
			continue
		}
		rel, relErr := filepath.Rel(scriptImportRoot, resolved)
		if relErr != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		top := strings.Split(filepath.ToSlash(rel), "/")[0]
		if top != "" && top != "." {
			activeDirs[top] = struct{}{}
		}
	}
	for _, entry := range importEntries {
		if ctx.Err() != nil {
			return stats, errors.Join(append(errs, ctx.Err())...)
		}
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, "import-") {
			continue
		}
		if _, referenced := activeDirs[name]; referenced {
			continue
		}
		target := filepath.Join(scriptImportRoot, name)
		if err := os.RemoveAll(target); err != nil {
			errs = append(errs, fmt.Errorf("remove unreferenced script import %s: %w", target, err))
		} else {
			stats.RemovedScriptImports++
		}
	}

	return stats, errors.Join(errs...)
}

// reconcileCommittedCrawlerPart promotes a leftover *.part file to its final
// path when the catalog already holds the committed video row and the final
// file does not yet exist (crash window between AdmitCrawlerVideo and Rename).
func (a *App) reconcileCommittedCrawlerPart(ctx context.Context, driveID, subDir, finalName, partPath, finalPath string) (bool, error) {
	if _, err := os.Stat(finalPath); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat pending target %s: %w", finalPath, err)
	}
	committed := false
	switch subDir {
	case "videos":
		videoID, err := a.cat.FindVideoIDByDriveFile(ctx, driveID, finalName)
		if err != nil {
			return false, fmt.Errorf("lookup committed video for %s/%s: %w", driveID, finalName, err)
		}
		committed = videoID != ""
	case "thumbs":
		stem := strings.TrimSuffix(finalName, filepath.Ext(finalName))
		if stem != "" {
			videoID := scriptcrawler.BuildVideoID(driveID, stem)
			v, err := a.cat.GetVideo(ctx, videoID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("lookup committed thumb video %s: %w", videoID, err)
			}
			committed = v != nil
		}
	}
	if !committed {
		return false, nil
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return false, fmt.Errorf("reconcile committed staged file %s -> %s: %w", partPath, finalPath, err)
	}
	return true, nil
}

func (a *App) reconcileCommittedCommonThumbPart(ctx context.Context, finalName, partPath, finalPath string) (bool, error) {
	if _, err := os.Stat(finalPath); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat pending common thumb %s: %w", finalPath, err)
	}
	videoID := strings.TrimSuffix(finalName, filepath.Ext(finalName))
	if videoID == "" {
		return false, nil
	}
	v, err := a.cat.GetVideo(ctx, videoID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lookup committed common thumb video %s: %w", videoID, err)
	}
	if v == nil {
		return false, nil
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return false, fmt.Errorf("reconcile committed common thumb %s -> %s: %w", partPath, finalPath, err)
	}
	return true, nil
}

type legacyDeletedCrawlerCleanupStats struct {
	RemovedCrawlers int
	RemovedVideos   int
}

// cleanupLegacyDeletedCrawlers removes rows left by the legacy soft-delete
// flow. That flow cleared script_path but retained the drive, source history,
// local storage, and unrelated credentials such as upload_drive_id.
//
// This runs before drive attachment and uses the current destructive-delete
// semantics: local crawler videos and storage are removed, while videos that
// were already migrated to another drive remain owned by that destination.
func (a *App) cleanupLegacyDeletedCrawlers(ctx context.Context) (legacyDeletedCrawlerCleanupStats, error) {
	stats := legacyDeletedCrawlerCleanupStats{}
	if a == nil || a.cat == nil || a.cfg == nil {
		return stats, errors.New("legacy crawler cleanup dependencies are unavailable")
	}

	driveRows, err := a.cat.ListDrives(ctx)
	if err != nil {
		return stats, fmt.Errorf("list drives: %w", err)
	}

	var cleanupErrors []error
	for _, drive := range driveRows {
		if drive == nil || drive.Kind != scriptcrawler.Kind || scriptcrawler.IsConfigured(drive.Credentials) {
			continue
		}
		if err := ctx.Err(); err != nil {
			cleanupErrors = append(cleanupErrors, err)
			break
		}

		removedVideos, err := a.cleanupDriveVideosForDelete(ctx, drive.ID)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("cleanup crawler %s storage and videos: %w", drive.ID, err))
			continue
		}
		stats.RemovedVideos += removedVideos

		persistence.RLock()
		err = a.cat.DeleteDrive(ctx, drive.ID)
		persistence.RUnlock()
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("delete crawler %s state: %w", drive.ID, err))
			continue
		}
		stats.RemovedCrawlers++
	}

	return stats, errors.Join(cleanupErrors...)
}
