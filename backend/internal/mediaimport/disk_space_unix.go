//go:build !windows

package mediaimport

import (
	"strconv"

	"golang.org/x/sys/unix"
)

func diskAvailableBytes(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(uint64(stat.Bavail) * uint64(stat.Bsize)), nil
}

// filesystemID names the filesystem holding path, for DiskClaim accounting.
func filesystemID(path string) (string, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(stat.Dev), 10), nil
}
