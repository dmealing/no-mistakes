package config

import (
	"fmt"
	"math"
)

// DefaultTestSlotLockCount is how many shared test slots test_slot_lock_dir
// holds when test_slot_lock_count is unset.
const DefaultTestSlotLockCount = 3

// HostAdmission is the global configuration that holds work back while this
// machine is busy. The zero value disables all of it.
type HostAdmission struct {
	// MaxLoad1 is the 1-minute load average above which no new run and no
	// Test step starts; 0 disables the check.
	MaxLoad1 float64
	// MinAvailMemGiB is the available memory below which no new run and no
	// Test step starts; 0 disables the check.
	MinAvailMemGiB float64
	// TestSlotLockDir holds the slot-<n>.lock files the Test step shares with
	// other tools on this host; empty disables them.
	TestSlotLockDir string
	// TestSlotLockCount is how many slots TestSlotLockDir has; 0 disables them.
	TestSlotLockCount int
}

func parseHostAdmission(maxLoad1, minAvailMemGiB float64, lockDir string, lockCount *int) (HostAdmission, error) {
	for _, threshold := range []struct {
		key   string
		value float64
	}{{"max_load1", maxLoad1}, {"min_avail_mem_gib", minAvailMemGiB}} {
		if !(threshold.value >= 0) || math.IsInf(threshold.value, 0) {
			return HostAdmission{}, fmt.Errorf("%s must be 0 (disabled) or a positive number, got %v", threshold.key, threshold.value)
		}
	}
	if lockCount != nil && *lockCount < 0 {
		return HostAdmission{}, fmt.Errorf("test_slot_lock_count must be 0 (disabled) or positive, got %d", *lockCount)
	}
	h := HostAdmission{MaxLoad1: maxLoad1, MinAvailMemGiB: minAvailMemGiB}
	if lockCount != nil {
		h.TestSlotLockCount = *lockCount
	}
	if lockDir != "" {
		dir, err := normalizeForgeProfilePath(lockDir)
		if err != nil {
			return HostAdmission{}, fmt.Errorf("test_slot_lock_dir %q: %w", lockDir, err)
		}
		h.TestSlotLockDir = dir
		if lockCount == nil {
			h.TestSlotLockCount = DefaultTestSlotLockCount
		}
	}
	return h, nil
}
