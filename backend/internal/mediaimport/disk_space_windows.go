//go:build windows

package mediaimport

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

func diskAvailableBytes(path string) (int64, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetDiskFreeSpaceExW")
	var available uint64
	result, _, _ := proc.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&available)),
		0,
		0,
	)
	if result == 0 {
		return 0, errors.New("GetDiskFreeSpaceExW failed")
	}
	return int64(available), nil
}

// filesystemID names the volume holding path, for DiskClaim accounting.
func filesystemID(path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if volume := filepath.VolumeName(path); volume != "" {
		return strings.ToLower(volume), nil
	}
	return strings.ToLower(path), nil
}
