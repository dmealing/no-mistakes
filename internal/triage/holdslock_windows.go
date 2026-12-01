//go:build windows

package triage

import (
	"os"

	"golang.org/x/sys/windows"
)

const bundleHoldsLockOffset = 0xFFFFFFFF

func lockBundleHoldsFile(f *os.File) error {
	overlapped := &windows.Overlapped{Offset: bundleHoldsLockOffset}
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, overlapped)
}

func unlockBundleHoldsFile(f *os.File) error {
	overlapped := &windows.Overlapped{Offset: bundleHoldsLockOffset}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
}
