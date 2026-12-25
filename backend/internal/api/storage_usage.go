package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/storageusage"
)

const driveStorageCacheTTL = 5 * time.Second

type storageUsageFlight struct {
	done  chan struct{}
	usage storageusage.Usage
	err   error
}

type driveStorageCache struct {
	mu         sync.Mutex
	catalogVer uint64
	localDir   string
	expiresAt  time.Time
	usage      storageusage.Usage
	inflight   *storageUsageFlight
	flightVer  uint64
}

func (a *AdminServer) handleDriveStorage(w http.ResponseWriter, r *http.Request) {
	if a.Catalog == nil {
		writeErr(w, r, http.StatusInternalServerError, errors.New("catalog is not configured"))
		return
	}
	if err := r.Context().Err(); err != nil {
		return
	}
	ver := a.Catalog.CatalogVersion()
	localDir := strings.TrimSpace(a.LocalPreviewDir)
	now := time.Now()

	a.storageCache.mu.Lock()
	if a.storageCache.localDir == localDir &&
		a.storageCache.catalogVer == ver &&
		now.Before(a.storageCache.expiresAt) {
		usage := a.storageCache.usage
		a.storageCache.mu.Unlock()
		writeJSON(w, http.StatusOK, usage)
		return
	}
	if a.storageCache.inflight != nil && a.storageCache.flightVer == ver && a.storageCache.localDir == localDir {
		flight := a.storageCache.inflight
		a.storageCache.mu.Unlock()
		select {
		case <-flight.done:
		case <-r.Context().Done():
			return
		}
		if flight.err != nil {
			writeErr(w, r, http.StatusInternalServerError, flight.err)
			return
		}
		writeJSON(w, http.StatusOK, flight.usage)
		return
	}
	flight := &storageUsageFlight{done: make(chan struct{})}
	a.storageCache.inflight = flight
	a.storageCache.flightVer = ver
	a.storageCache.localDir = localDir
	a.storageCache.mu.Unlock()

	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
	usage, err := collectLocalMediaStorage(loadCtx, a.Catalog, localDir)
	cancel()
	flight.usage = usage
	flight.err = err
	close(flight.done)

	a.storageCache.mu.Lock()
	if a.storageCache.inflight == flight {
		a.storageCache.inflight = nil
	}
	if err == nil && a.Catalog.CatalogVersion() == ver {
		a.storageCache.catalogVer = ver
		a.storageCache.localDir = localDir
		a.storageCache.usage = usage
		a.storageCache.expiresAt = now.Add(driveStorageCacheTTL)
	}
	a.storageCache.mu.Unlock()

	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, usage)
}

func collectLocalMediaStorage(ctx context.Context, cat *catalog.Catalog, localDir string) (storageusage.Usage, error) {
	if cat == nil {
		return storageusage.Usage{}, errors.New("catalog is not configured")
	}
	localDir = strings.TrimSpace(localDir)
	if localDir == "" {
		return storageusage.Usage{}, errors.New("local preview dir is not configured")
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return storageusage.Usage{}, err
	}
	drives, err := cat.ListDrives(ctx)
	if err != nil {
		return storageusage.Usage{}, err
	}
	refs, err := cat.ListLocalMediaRefs(ctx)
	if err != nil {
		return storageusage.Usage{}, err
	}
	driveIDs := make([]string, 0, len(drives))
	for _, drive := range drives {
		driveIDs = append(driveIDs, drive.ID)
	}
	assetRefs := make([]storageusage.VideoAssetRef, 0, len(refs))
	for _, ref := range refs {
		assetRefs = append(assetRefs, storageusage.VideoAssetRef{
			ID:           ref.VideoID,
			DriveID:      ref.DriveID,
			PreviewLocal: ref.PreviewLocal,
		})
	}
	return storageusage.ComputeContext(ctx, localDir, assetRefs, driveIDs, localDiskStats)
}
