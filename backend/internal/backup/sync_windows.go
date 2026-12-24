//go:build windows

package backup

import (
	"context"
	"os"
)

const syncExtractedFilesPerFile = true

func syncExtractedTree(ctx context.Context, rootDir string, files []string) error {
	if files != nil {
		// Each extracted file was already synced before close during extraction.
		return nil
	}
	return syncFilesParallel(ctx, rootDir, nil)
}

func syncPath(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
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
