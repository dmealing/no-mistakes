package testslots

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// reservations is an editable reservation source.
type reservations struct {
	mu       sync.Mutex
	limit    int
	reserved map[string]int
}

func (r *reservations) set(limit int, reserved map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.limit, r.reserved = limit, reserved
}

func (r *reservations) get() (int, map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limit, r.reserved
}

func reservedPool(limit int, reserved map[string]int) (*Pool, *reservations) {
	r := &reservations{limit: limit, reserved: reserved}
	p := NewPool()
	p.SetReservations(r.get)
	return p, r
}

// take acquires a slot that must be free.
func take(t *testing.T, p *Pool, limit int, label, remote string) *Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, waited, err := p.Acquire(ctx, limit, label, remote, nil)
	if err != nil || lease == nil || waited != 0 {
		t.Fatalf("%s: lease %v, waited %v, err %v; want a slot at once", label, lease, waited, err)
	}
	return lease
}

// wait starts an Acquire that must queue. Its first WaitState is returned, and
// the slot it gets later is released by the test through the pool's state.
func wait(t *testing.T, p *Pool, ctx context.Context, limit int, label, remote string) (WaitState, <-chan acquired) {
	t.Helper()
	states := make(chan WaitState, 1)
	got := make(chan acquired, 1)
	go func() {
		lease, _, err := p.Acquire(ctx, limit, label, remote, func(s WaitState, _ bool) {
			select {
			case states <- s:
			default:
			}
		})
		got <- acquired{lease, err}
	}()
	select {
	case s := <-states:
		return s, got
	case <-time.After(5 * time.Second):
		t.Fatalf("waiter %s never queued", label)
		return WaitState{}, nil
	}
}

func TestReservedSlotStaysOpenAndIsTakenPastTheQueue(t *testing.T) {
	p, _ := reservedPool(3, map[string]int{"p": 1})
	take(t, p, 3, "a1", "a")
	take(t, p, 3, "b1", "b")
	state, _ := wait(t, p, context.Background(), 3, "a2", "a")
	if line := state.Describe(); !strings.Contains(line, "free slots reserved for other repositories: 1") {
		t.Fatalf("queued line %q does not explain the free slot", line)
	}
	take(t, p, 3, "p1", "p")
	requireQueueState(t, p, []string{"a1", "b1", "p1"}, []string{"a2"})
}

// Once its own slot is used, a reserved repository still goes first for any
// other slot, and each group keeps arrival order.
func TestReservedRepositoryGoesFirstForAGeneralSlot(t *testing.T) {
	p, _ := reservedPool(2, map[string]int{"p": 1})
	ctx := context.Background()
	held := take(t, p, 2, "a1", "a")
	take(t, p, 2, "p1", "p")
	wait(t, p, ctx, 2, "a2", "a")
	wait(t, p, ctx, 2, "b2", "")
	state, gotP2 := wait(t, p, ctx, 2, "p2", "p")
	if state.Position != 1 || state.Queued != 3 {
		t.Fatalf("p2 is at position %d of %d, want 1 of 3", state.Position, state.Queued)
	}
	state, gotP3 := wait(t, p, ctx, 2, "p3", "p")
	if state.Position != 2 {
		t.Fatalf("p3 is at position %d, want 2", state.Position)
	}

	held.Release()
	requireQueueState(t, p, []string{"p1", "p2"}, []string{"a2", "b2", "p3"})
	(<-gotP2).lease.Release()
	requireQueueState(t, p, []string{"p1", "p3"}, []string{"a2", "b2"})
	(<-gotP3).lease.Release()
	requireQueueState(t, p, []string{"p1", "a2"}, []string{"b2"})
}

func TestReservedSlotIsKeptWhenItsHolderReleases(t *testing.T) {
	p, _ := reservedPool(2, map[string]int{"p": 1})
	take(t, p, 2, "a1", "a")
	reserved := take(t, p, 2, "p1", "p")
	wait(t, p, context.Background(), 2, "a2", "a")
	reserved.Release()
	requireQueueState(t, p, []string{"a1"}, []string{"a2"})
}

func TestCancelledReservedWaiterLeavesTheOthersInOrder(t *testing.T) {
	p, _ := reservedPool(2, map[string]int{"p": 1})
	held := take(t, p, 2, "a1", "a")
	take(t, p, 2, "p1", "p")
	wait(t, p, context.Background(), 2, "a2", "a")
	ctx, cancel := context.WithCancel(context.Background())
	_, got := wait(t, p, ctx, 2, "p2", "p")
	cancel()
	if r := <-got; r.lease != nil || r.err != context.Canceled {
		t.Fatalf("cancelled waiter: lease %v, err %v", r.lease, r.err)
	}
	held.Release()
	requireQueueState(t, p, []string{"p1", "a2"}, nil)
}

// Nothing holds a slot here, so no release will ever wake the waiter: it must
// notice by itself that the reservation keeping it out is gone.
func TestLiftedReservationAdmitsAWaiterWithoutARelease(t *testing.T) {
	p, r := reservedPool(1, map[string]int{"p": 1})
	p.notifyInterval = 10 * time.Millisecond
	state, got := wait(t, p, context.Background(), 1, "a1", "a")
	if line := state.Describe(); !strings.Contains(line, "slot holders: none") {
		t.Fatalf("queued line = %q, want it to say no slot is held", line)
	}
	r.set(1, nil)
	select {
	case a := <-got:
		if a.err != nil || a.lease == nil {
			t.Fatalf("lease %v, err %v", a.lease, a.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter was not admitted after the reservation was lifted")
	}
}

// A run that started while test_slots was unlimited must still stay out of a
// reserved slot, and must get a slot once the reservation is gone.
func TestRunWithoutALimitHonorsReservations(t *testing.T) {
	p, r := reservedPool(1, map[string]int{"p": 1})
	p.notifyInterval = 10 * time.Millisecond
	_, got := wait(t, p, context.Background(), 0, "a1", "a")
	r.set(0, nil)
	select {
	case a := <-got:
		if a.err != nil || a.lease == nil {
			t.Fatalf("lease %v, err %v", a.lease, a.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter was not admitted after the reservation was lifted")
	}
}

// A run that started under a smaller test_slots than the reservations now need
// must not be shut out for good.
func TestRunWithAnOlderLimitFollowsTheReservationsLimit(t *testing.T) {
	p, _ := reservedPool(4, map[string]int{"p": 2})
	take(t, p, 2, "a1", "a")
	take(t, p, 2, "a2", "a")
	state, _ := wait(t, p, context.Background(), 2, "a3", "a")
	if state.Limit != 4 {
		t.Fatalf("waiting under limit %d, want 4", state.Limit)
	}
	take(t, p, 2, "p1", "p")
	take(t, p, 2, "p2", "p")
}

func TestReservationsHoldUnderConcurrentUse(t *testing.T) {
	p, _ := reservedPool(3, map[string]int{"p": 1})
	var mu sync.Mutex
	var total, others int
	var wg sync.WaitGroup
	for i := range 40 {
		remote := "a"
		if i%4 == 0 {
			remote = "p"
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, _, err := p.Acquire(context.Background(), 3, "caller", remote, nil)
			if err != nil {
				t.Error(err)
				return
			}
			count := func(n int) {
				mu.Lock()
				defer mu.Unlock()
				total += n
				if remote != "p" {
					others += n
				}
				if total > 3 || others > 2 {
					t.Errorf("%d slots held, %d by other repositories; want at most 3 and 2", total, others)
				}
			}
			count(1)
			time.Sleep(time.Millisecond)
			count(-1)
			lease.Release()
		}()
	}
	wg.Wait()
}
