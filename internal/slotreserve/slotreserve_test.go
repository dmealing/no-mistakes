package slotreserve

import "testing"

func TestNext(t *testing.T) {
	ready := func(remotes ...string) []Waiter {
		var queue []Waiter
		for _, r := range remotes {
			queue = append(queue, Waiter{Remote: r, Ready: true})
		}
		return queue
	}
	setup := func(remote string) Waiter { return Waiter{Remote: remote} }
	one := map[string]int{"p": 1}
	for _, tc := range []struct {
		name     string
		limit    int
		held     int
		reserved map[string]int
		active   map[string]int
		queue    []Waiter
		want     int
	}{
		{"empty queue", 4, 0, one, nil, nil, -1},
		{"no free slot", 4, 4, one, nil, ready("p"), -1},
		{"others stop at the reserved slot", 4, 3, one, nil, ready("a", ""), -1},
		{"others use the slots beyond it", 4, 2, one, nil, ready("a", "b"), 0},
		{"reserved slot is taken past earlier waiters", 4, 3, one, nil, ready("a", "b", "p"), 2},
		{"open reservation goes first even with a general slot", 4, 0, one, nil, ready("a", "p"), 1},
		{"reserved repository goes first for a general slot", 4, 3, one, map[string]int{"p": 1}, ready("a", "p", "p"), 1},
		{"filled reservation frees the rest", 4, 3, one, map[string]int{"p": 1}, ready("a"), 0},
		{"excess use does not count for another repository", 4, 3, map[string]int{"p": 1, "q": 1}, map[string]int{"p": 3}, ready("a", "p"), -1},
		{"open reservation before filled one", 4, 2, map[string]int{"p": 1, "q": 1}, map[string]int{"p": 1}, ready("p", "q"), 1},
		{"reservations beyond the free slots", 2, 1, map[string]int{"p": 1, "q": 1}, nil, ready("a", "q", "p"), 1},
		{"setup holds its place in its own repository", 4, 3, one, nil, append([]Waiter{setup("p")}, ready("p")...), -1},
		{"setup does not hold another reservation", 4, 2, map[string]int{"p": 1, "q": 1}, nil, append([]Waiter{setup("p")}, ready("q")...), 1},
		{"setup does not hold a lower priority", 4, 2, one, map[string]int{"p": 1}, append([]Waiter{setup("p")}, ready("a")...), 1},
		{"setup holds its place among reserved repositories", 4, 2, map[string]int{"p": 1, "q": 1}, map[string]int{"p": 1, "q": 1}, append([]Waiter{setup("p")}, ready("q")...), -1},
		{"others wait behind a ready reserved repository held by setup", 4, 3, map[string]int{"p": 1, "q": 1}, map[string]int{"p": 1, "q": 1, "a": 1}, append([]Waiter{setup("p")}, ready("q", "a")...), -1},
		{"others wait behind a ready run held by its own setup", 4, 3, one, map[string]int{"p": 1}, append([]Waiter{setup("p")}, ready("p", "a")...), -1},
		{"others wait while an open reservation is in setup", 4, 2, one, nil, append([]Waiter{setup("p")}, ready("p", "a")...), -1},
		{"setup holds its place among the others", 4, 2, one, map[string]int{"p": 1}, append([]Waiter{setup("a")}, ready("b")...), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Next(tc.limit, tc.held, tc.reserved, tc.active, tc.queue); got != tc.want {
				t.Fatalf("Next = %d, want %d", got, tc.want)
			}
		})
	}
}
