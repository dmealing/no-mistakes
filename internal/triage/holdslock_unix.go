//go:build unix

package triage

import (
	"os"
	"syscall"
)

func lockBundleHoldsFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func unlockBundleHoldsFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
