package mediaimport

import "testing"

func TestDiskClaimsShareFreeSpaceOnOneFilesystem(t *testing.T) {
	dir := t.TempDir()
	first, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	second, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()

	const available, reserve = 100, 10
	if !first.Admit(available, 60, reserve) {
		t.Fatal("first job should fit alone")
	}
	if second.Admit(available, 40, reserve) {
		t.Fatal("second job must not count the first job's pending 60 bytes as free")
	}
	if !second.Admit(available, 30, reserve) {
		t.Fatal("second job should fit in what the first job leaves")
	}
	// The first job's own 60 pending bytes are what it is about to write, so
	// only the second job's 30 reduce what it may write next.
	if !first.Fits(available, 60, reserve) || first.Fits(available, 61, reserve) {
		t.Fatal("a check must subtract only the other claims' pending bytes")
	}

	// Written bytes show up in the filesystem's available space instead.
	first.Wrote(60)
	if !second.Fits(available-60, 30, reserve) {
		t.Fatal("bytes already written must not be counted twice")
	}
	second.Release()
	if !first.Fits(available, 90, reserve) {
		t.Fatal("a released claim must stop counting")
	}
}

func TestDiskClaimsOnOtherFilesystemsDoNotCount(t *testing.T) {
	first := &DiskClaim{device: "a"}
	other := &DiskClaim{device: "b"}
	disk.mu.Lock()
	disk.claims[first] = struct{}{}
	disk.claims[other] = struct{}{}
	disk.mu.Unlock()
	defer first.Release()
	defer other.Release()

	if !other.Admit(100, 90, 10) || !first.Admit(100, 90, 10) {
		t.Fatal("pending bytes on another filesystem must not reduce free space")
	}
}

func TestNilDiskClaimIsPlainReserveCheck(t *testing.T) {
	var claim *DiskClaim
	if !claim.Admit(100, 90, 10) || claim.Fits(100, 91, 10) || claim.Fits(5, 0, 10) {
		t.Fatal("nil claim must apply the reserve to available space alone")
	}
	claim.SetPending(10)
	claim.Wrote(1)
	claim.Release()
}

func TestDiskClaimAdmitReplacesPendingAndSetPendingClamps(t *testing.T) {
	dir := t.TempDir()
	first, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	second, err := ClaimDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()

	const available, reserve = 100, 10
	if !first.Admit(available, 30, reserve) {
		t.Fatal("initial admit failed")
	}
	// Re-admitting replaces pending rather than accumulating 30+60.
	if !first.Admit(available, 60, reserve) {
		t.Fatal("refined admit failed")
	}
	if !second.Fits(available, 30, reserve) || second.Fits(available, 31, reserve) {
		t.Fatal("refined admit must replace prior pending rather than accumulate")
	}
	// A rejected re-admit must leave prior pending intact.
	if first.Admit(available, 91, reserve) {
		t.Fatal("oversized re-admit must fail")
	}
	if second.Fits(available, 31, reserve) {
		t.Fatal("failed re-admit must preserve prior pending")
	}
	// SetPending shrinks pending as bytes land on disk and clamps below zero.
	first.SetPending(20)
	if !second.Fits(available-40, 30, reserve) {
		t.Fatal("SetPending must prevent double counting bytes already on disk")
	}
	first.SetPending(-10)
	if !second.Fits(available-60, 30, reserve) {
		t.Fatal("negative SetPending must clamp to zero")
	}
}
