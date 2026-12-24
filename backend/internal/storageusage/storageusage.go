package storageusage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/nianzhibai/91/backend/internal/localpath"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
)

type VideoAssetRef struct {
	ID           string
	DriveID      string
	PreviewLocal string
}

type DiskStats struct {
	AvailableBytes int64 `json:"availableBytes"`
	CapacityBytes  int64 `json:"capacityBytes"`
}

type DriveUsage struct {
	ThumbnailBytes int64 `json:"thumbnailBytes"`
	TeaserBytes    int64 `json:"teaserBytes"`
	TotalBytes     int64 `json:"totalBytes"`
}

type Usage struct {
	ThumbnailBytes int64                 `json:"thumbnailBytes"`
	TeaserBytes    int64                 `json:"teaserBytes"`
	TotalBytes     int64                 `json:"totalBytes"`
	AvailableBytes int64                 `json:"availableBytes"`
	CapacityBytes  int64                 `json:"capacityBytes"`
	Drives         map[string]DriveUsage `json:"drives"`
}

func Compute(
	localDir string,
	refs []VideoAssetRef,
	driveIDs []string,
	diskStats func(string) (DiskStats, error),
) (Usage, error) {
	return ComputeContext(context.Background(), localDir, refs, driveIDs, diskStats)
}

func ComputeContext(ctx context.Context, localDir string, refs []VideoAssetRef, driveIDs []string, diskStats func(string) (DiskStats, error)) (Usage, error) {
	localDir = strings.TrimSpace(localDir)
	if localDir == "" {
		return Usage{}, errors.New("local preview dir is not configured")
	}
	if diskStats == nil {
		diskStats = func(string) (DiskStats, error) { return DiskStats{}, nil }
	}
	stats, err := diskStats(localDir)
	if err != nil {
		return Usage{}, err
	}

	out := Usage{
		AvailableBytes: stats.AvailableBytes,
		CapacityBytes:  stats.CapacityBytes,
		Drives:         make(map[string]DriveUsage, len(driveIDs)),
	}
	allowed := make(map[string]bool, len(driveIDs))
	for _, id := range driveIDs {
		if id == "" {
			continue
		}
		allowed[id] = true
		out.Drives[id] = DriveUsage{}
	}

	if len(refs) == 0 || len(allowed) == 0 {
		return out, nil
	}

	cleanLocalDir := filepath.Clean(localDir)
	absLocalDir, err := filepath.Abs(cleanLocalDir)
	if err != nil {
		absLocalDir = cleanLocalDir
	}
	cleanThumbsDir := filepath.Join(cleanLocalDir, "thumbs")
	absThumbsDir := filepath.Join(absLocalDir, "thumbs")
	cleanShortsBGDir := filepath.Join(cleanLocalDir, "thumbs-shorts-bg")
	absShortsBGDir := filepath.Join(absLocalDir, "thumbs-shorts-bg")

	thumbsIdx, err := scanFlatDir(ctx, absThumbsDir)
	if err != nil {
		return Usage{}, err
	}
	shortsBGIdx, err := scanFlatDir(ctx, absShortsBGDir)
	if err != nil {
		return Usage{}, err
	}
	localIdx, err := scanFlatDir(ctx, absLocalDir)
	if err != nil {
		return Usage{}, err
	}

	lookupSize := func(filePath string) (int64, bool, error) {
		dir, base := filepath.Dir(filePath), filepath.Base(filePath)
		switch {
		case (dir == absThumbsDir || dir == cleanThumbsDir) && thumbsIdx.scanned:
			size, ok := thumbsIdx.files[base]
			return size, ok, nil
		case (dir == absShortsBGDir || dir == cleanShortsBGDir) && shortsBGIdx.scanned:
			size, ok := shortsBGIdx.files[base]
			return size, ok, nil
		case (dir == absLocalDir || dir == cleanLocalDir) && localIdx.scanned:
			size, ok := localIdx.files[base]
			return size, ok, nil
		default:
			return regularFileSize(filePath)
		}
	}

	type seenAssetKey struct {
		driveID string
		bucket  uint8
		name    string
	}
	const (
		bucketThumb    uint8 = 1
		bucketShortsBG uint8 = 2
		bucketLocal    uint8 = 3
		bucketFallback uint8 = 4
	)
	var seen map[seenAssetKey]struct{}
	recordUnique := func(driveID string, bucket uint8, name string, size int64) int64 {
		if seen == nil {
			seen = make(map[seenAssetKey]struct{}, min(len(refs), 1024))
		}
		key := seenAssetKey{driveID: driveID, bucket: bucket, name: name}
		if _, dup := seen[key]; dup {
			return 0
		}
		seen[key] = struct{}{}
		return size
	}

	fastThumbs := thumbsIdx.scanned && shortsBGIdx.scanned
	anyThumbFiles := len(thumbsIdx.files) > 0 || len(shortsBGIdx.files) > 0
	hasThumbs := len(thumbsIdx.files) > 0
	hasShortsBG := len(shortsBGIdx.files) > 0
	hasLocalFiles := len(localIdx.files) > 0

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return Usage{}, err
		}
		if ref.ID == "" || ref.DriveID == "" || !allowed[ref.DriveID] {
			continue
		}
		var thumbAdded, teaserAdded int64

		if fastThumbs {
			if anyThumbFiles {
				safeThumb, legacyThumb := mediaasset.ThumbnailFilenameCandidates(ref.ID)
				if hasThumbs {
					if size, exists := thumbsIdx.files[safeThumb]; exists {
						thumbAdded += recordUnique(ref.DriveID, bucketThumb, safeThumb, size)
					}
					if legacyThumb != "" {
						if size, exists := thumbsIdx.files[legacyThumb]; exists {
							thumbAdded += recordUnique(ref.DriveID, bucketThumb, legacyThumb, size)
						}
					}
				}
				if hasShortsBG {
					if size, exists := shortsBGIdx.files[safeThumb]; exists {
						thumbAdded += recordUnique(ref.DriveID, bucketShortsBG, safeThumb, size)
					}
				}
			}
		} else {
			for _, thumbPath := range mediaasset.ThumbnailAssetPathCandidates(localDir, ref.ID) {
				if size, exists, err := lookupSize(thumbPath); err != nil {
					return Usage{}, err
				} else if exists {
					thumbAdded += recordUnique(ref.DriveID, bucketFallback, thumbPath, size)
				}
			}
		}

		preview := strings.TrimSpace(ref.PreviewLocal)
		if preview != "" {
			if localIdx.scanned && preview != "." && preview != ".." && !strings.ContainsAny(preview, `/\`) {
				if hasLocalFiles {
					if size, exists := localIdx.files[preview]; exists {
						teaserAdded += recordUnique(ref.DriveID, bucketLocal, preview, size)
					}
				}
			} else if previewPath, ok := localpath.Managed(absLocalDir, preview); ok {
				if size, exists, err := lookupSize(previewPath); err != nil {
					return Usage{}, err
				} else if exists {
					bucket, name := bucketFallback, previewPath
					if filepath.Dir(previewPath) == absLocalDir {
						bucket, name = bucketLocal, filepath.Base(previewPath)
					}
					teaserAdded += recordUnique(ref.DriveID, bucket, name, size)
				}
			}
		}

		if thumbAdded != 0 || teaserAdded != 0 {
			driveUsage := out.Drives[ref.DriveID]
			driveUsage.ThumbnailBytes += thumbAdded
			driveUsage.TeaserBytes += teaserAdded
			driveUsage.TotalBytes = driveUsage.ThumbnailBytes + driveUsage.TeaserBytes
			out.Drives[ref.DriveID] = driveUsage
		}
	}

	for _, driveUsage := range out.Drives {
		out.ThumbnailBytes += driveUsage.ThumbnailBytes
		out.TeaserBytes += driveUsage.TeaserBytes
	}
	out.TotalBytes = out.ThumbnailBytes + out.TeaserBytes
	return out, nil
}

type dirFileIndex struct {
	scanned bool
	files   map[string]int64
}

func scanFlatDir(ctx context.Context, dir string) (dirFileIndex, error) {
	if err := ctx.Err(); err != nil {
		return dirFileIndex{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return dirFileIndex{scanned: true}, nil
		}
		// Fall back to per-file os.Stat if the directory cannot be listed.
		return dirFileIndex{scanned: false}, nil
	}
	files := make(map[string]int64, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return dirFileIndex{}, err
		}
		typ := entry.Type()
		if typ.IsDir() {
			continue
		}
		name := entry.Name()
		if typ&os.ModeSymlink != 0 {
			info, statErr := os.Stat(filepath.Join(dir, name))
			if statErr != nil {
				continue
			}
			if info.Mode().IsRegular() {
				files[name] = info.Size()
			}
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if info.Mode().IsRegular() {
			files[name] = info.Size()
		}
	}
	return dirFileIndex{scanned: true, files: files}, nil
}

func regularFileSize(path string) (int64, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if !info.Mode().IsRegular() {
		return 0, false, nil
	}
	return info.Size(), true, nil
}

func pathWithin(root, path string) (string, bool) {
	return localpath.Within(root, path)
}
