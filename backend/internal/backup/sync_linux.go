//go:build linux

package backup

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

const syncExtractedFilesPerFile = false

// syncExtractedTree flushes extracted restore files and directory entries to
// durable storage via a single syncfs syscall, falling back to parallel file
// sync if the kernel or container sandbox rejects syncfs.
func syncExtractedTree(ctx context.Context, rootDir string, files []string) error {
	dir, err := os.Open(rootDir)
	if err == nil {
		syncErr := unix.Syncfs(int(dir.Fd()))
		closeErr := dir.Close()
		if syncErr == nil && closeErr == nil {
			return nil
		}
	}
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
