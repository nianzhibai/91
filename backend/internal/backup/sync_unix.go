//go:build !linux && !windows

package backup

import (
	"context"
	"os"
)

const syncExtractedFilesPerFile = false

func syncExtractedTree(ctx context.Context, rootDir string, files []string) error {
	return syncFilesParallel(ctx, rootDir, files)
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}
