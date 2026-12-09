package mediaimport

import "sync"

// Import sources (HTTP, Telegram, yt-dlp) download in parallel. Reading free
// space alone would let each job count the same free bytes as its own, so
// every download holds a DiskClaim for the bytes it has admitted but not yet
// written, and free-space checks subtract the other claims on the same
// filesystem. With a single job the checks match a plain free-space check.
//
// The ledger is process-wide because the disk is: sources live in different
// packages and each claims on whichever filesystem it writes to.
var disk = struct {
	mu     sync.Mutex
	claims map[*DiskClaim]struct{}
}{claims: make(map[*DiskClaim]struct{})}

// DiskClaim is one job's share of a filesystem's free space. Its methods are
// safe for concurrent use and do nothing on a nil claim.
type DiskClaim struct {
	device  string
	pending int64 // guarded by disk.mu
}

// ClaimDisk registers a claim on the filesystem that holds path, which must
// exist. Callers must Release the claim when the job stops writing.
func ClaimDisk(path string) (*DiskClaim, error) {
	device, err := filesystemID(path)
	if err != nil {
		return nil, err
	}
	c := &DiskClaim{device: device}
	disk.mu.Lock()
	disk.claims[c] = struct{}{}
	disk.mu.Unlock()
	return c, nil
}

// SameFilesystem reports whether a and b, which must exist, are on one
// filesystem, so that moving a file between them is a rename.
func SameFilesystem(a, b string) (bool, error) {
	idA, err := filesystemID(a)
	if err != nil {
		return false, err
	}
	idB, err := filesystemID(b)
	if err != nil {
		return false, err
	}
	return idA == idB, nil
}

// Release drops the claim; its remaining pending bytes no longer count.
func (c *DiskClaim) Release() {
	if c == nil {
		return
	}
	disk.mu.Lock()
	delete(disk.claims, c)
	disk.mu.Unlock()
}

// Fits reports whether n more bytes can be written while available, less the
// bytes other claims on this filesystem still expect to write, stays at or
// above reserve.
func (c *DiskClaim) Fits(available, n, reserve int64) bool {
	if c == nil {
		return fitsReserve(available, n, reserve)
	}
	disk.mu.Lock()
	defer disk.mu.Unlock()
	return fitsReserve(available-c.othersPendingLocked(), n, reserve)
}

// Admit is Fits that, on success, sets the claim's pending bytes to n in the
// same step, so two jobs admitted together cannot both count the same space.
func (c *DiskClaim) Admit(available, n, reserve int64) bool {
	if c == nil {
		return fitsReserve(available, n, reserve)
	}
	disk.mu.Lock()
	defer disk.mu.Unlock()
	if !fitsReserve(available-c.othersPendingLocked(), n, reserve) {
		return false
	}
	c.pending = max(n, 0)
	return true
}

// SetPending updates the claim's expected remaining bytes without changing its
// registration, e.g. when polling bytes written by a subprocess.
func (c *DiskClaim) SetPending(n int64) {
	if c == nil {
		return
	}
	disk.mu.Lock()
	c.pending = max(n, 0)
	disk.mu.Unlock()
}

// Wrote records that n pending bytes are now on disk, where they already
// reduce the available space other checks read.
func (c *DiskClaim) Wrote(n int64) {
	if c == nil || n <= 0 {
		return
	}
	disk.mu.Lock()
	c.pending = max(c.pending-n, 0)
	disk.mu.Unlock()
}

func (c *DiskClaim) othersPendingLocked() int64 {
	var total int64
	for other := range disk.claims {
		if other != c && other.device == c.device {
			total += other.pending
		}
	}
	return total
}

func fitsReserve(available, n, reserve int64) bool {
	return available >= reserve && n <= available-reserve
}
