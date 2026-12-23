package config

import (
	"fmt"
	"maps"
	"slices"
)

// parseReservedSlots normalizes reserved_slots and checks that the
// reservations fit each enabled cap. A count of 0 reserves nothing and is
// dropped. Errors never quote the remote as written: it may carry credentials.
func parseReservedSlots(raw map[string]int, maxConcurrentRuns, testSlots int) (map[string]int, error) {
	reserved := make(map[string]int, len(raw))
	for _, remote := range slices.Sorted(maps.Keys(raw)) {
		key, err := normalizeRepositoryRemote(remote)
		if err != nil {
			return nil, fmt.Errorf("invalid reserved_slots remote: %w", err)
		}
		if _, exists := reserved[key]; exists {
			return nil, fmt.Errorf("invalid reserved_slots: duplicate remote %s after normalization", key)
		}
		if raw[remote] < 0 {
			return nil, fmt.Errorf("reserved_slots.%s must be 0 (no reservation) or positive, got %d", key, raw[remote])
		}
		reserved[key] = raw[remote]
	}
	maps.DeleteFunc(reserved, func(_ string, n int) bool { return n == 0 })
	for _, limit := range []struct {
		key   string
		value int
	}{{"max_concurrent_runs", maxConcurrentRuns}, {"test_slots", testSlots}} {
		if limit.value <= 0 {
			continue
		}
		left := limit.value
		for _, n := range reserved {
			if n > left {
				return nil, fmt.Errorf("reserved_slots reserves more slots in total than %s allows (%d)", limit.key, limit.value)
			}
			left -= n
		}
	}
	return reserved, nil
}

// RepositoryRemoteKey returns the normalized form of remote that ReservedSlots
// is keyed by, or "" when remote cannot be normalized, which matches no
// reservation.
func RepositoryRemoteKey(remote string) string {
	key, err := normalizeRepositoryRemote(remote)
	if err != nil {
		return ""
	}
	return key
}
