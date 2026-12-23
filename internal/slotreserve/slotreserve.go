// Package slotreserve decides who gets the next free slot of a capped pool
// when some of its slots are reserved for named repositories (config
// reserved_slots). The daemon's run queue and the test-slot pool share it, so
// both caps follow the same rules.
package slotreserve

// Waiter is one queue entry.
type Waiter struct {
	// Remote is the normalized remote of the waiter's repository, "" when it
	// has none.
	Remote string
	// Ready is false for an entry that only keeps a place in the queue. It is
	// never picked, and nothing of its own priority overtakes it.
	Ready bool
}

// Next returns the index in queue, which is in arrival order, of the waiter
// that takes the next slot, or -1 when none may. held is how many of the limit
// slots are taken and active how many of those each remote holds.
//
// A slot a repository has reserved but does not hold stays open for it, so any
// other waiter needs a free slot beyond those. In order of priority:
//
//  1. waiters whose repository has an open reserved slot
//  2. other waiters of repositories with a reservation
//  3. everyone else
//
// Within a priority the earliest waiter goes first. Reserved slots of
// different repositories are independent, so an entry that is not ready holds
// up only its own repository's reserved slot. A repository without a
// reservation takes no slot while a ready waiter of one with it is queued.
func Next(limit, held int, reserved, active map[string]int, queue []Waiter) int {
	free := limit - held
	if free <= 0 {
		return -1
	}
	open := Open(reserved, active)
	keptOpen := 0
	for _, n := range open {
		keptOpen += n
	}
	blocked := map[string]bool{}
	firstReserved, firstOther := -1, -1
	reservedReady := false
	for i, w := range queue {
		reservedReady = reservedReady || w.Ready && reserved[w.Remote] > 0
		switch {
		case open[w.Remote] > 0:
			if w.Ready && !blocked[w.Remote] {
				return i
			}
			blocked[w.Remote] = true
		case reserved[w.Remote] > 0:
			if firstReserved < 0 {
				firstReserved = i
			}
		case firstOther < 0:
			firstOther = i
		}
	}
	if free <= keptOpen {
		return -1
	}
	next := firstOther
	if reservedReady {
		next = firstReserved
	}
	if next >= 0 && queue[next].Ready {
		return next
	}
	return -1
}

// Open returns how many reserved slots each remote has not taken yet, leaving
// out remotes with none.
func Open(reserved, active map[string]int) map[string]int {
	open := make(map[string]int, len(reserved))
	for remote, n := range reserved {
		if n > active[remote] {
			open[remote] = n - active[remote]
		}
	}
	return open
}
