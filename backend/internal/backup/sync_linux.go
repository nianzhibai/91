//go:build linux

package backup

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const syncExtractedFilesPerFile = false

// syncExtractedTree flushes extracted restore files and directory entries to
// durable storage via a single syncfs syscall, falling back to parallel file
// sync only when the kernel or container sandbox rejects syncfs. Genuine I/O
// or quota errors (EIO, ENOSPC, EDQUOT) are returned immediately.
func syncExtractedTree(ctx context.Context, rootDir string, files []string) error {
	dir, err := os.Open(rootDir)
	if err != nil {
		return err
	}
	syncErr := unix.Syncfs(int(dir.Fd()))
	closeErr := dir.Close()
	if syncErr == nil {
		return closeErr
	}
	if errors.Is(syncErr, unix.ENOSYS) || errors.Is(syncErr, unix.EPERM) ||
		errors.Is(syncErr, unix.EACCES) || errors.Is(syncErr, unix.EINVAL) {
		return syncFilesParallel(ctx, rootDir, files)
	}
	return syncErr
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
