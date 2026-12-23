//go:build windows

package testslots

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockByteOffset puts the locked byte far past the metadata. LockFileEx locks
// are mandatory, so locking the content would make it unreadable to others.
const lockByteOffset = 0xFFFFFFFF

func lockFile(f *os.File) error {
	ol := &windows.Overlapped{Offset: lockByteOffset}
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errSlotHeld
	}
	return err
}

func unlockFile(f *os.File) error {
	ol := &windows.Overlapped{Offset: lockByteOffset}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}
