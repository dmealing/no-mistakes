// Package testslots caps how many runs do heavy test work at once.
//
// A Pool is a counting semaphore held in the daemon's memory and shared by
// every run's executor, so the cap spans all repositories the daemon serves.
// Waiters are admitted in arrival order, except that slots reserved for a
// repository stay open for it and its waiters go first (see SetReservations).
// Nothing is persisted: a slot ends with its Lease, and a daemon restart starts
// with every slot free.
package testslots

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/slotreserve"
)

// DefaultNotifyInterval is the longest a waiter stays silent: onWait is
// re-invoked at least this often so a step heartbeat keeps a queued run from
// looking wedged.
const DefaultNotifyInterval = 30 * time.Second

// Holder describes one live slot holder.
type Holder struct {
	Label string
	Since time.Time
}

// Describe renders the holder for a human, e.g. "run abc (feature), slot
// held 3m0s". The age is how long it has held its slot, and says so: a bare
// age read as a newcomer that had just taken a slot ahead of the queue, when
// it was a run that had waited longer and had only just been admitted.
func (h Holder) Describe() string {
	return h.Label + ", slot held " + time.Since(h.Since).Truncate(time.Second).String()
}

// DescribeHolders renders holders as one "; "-joined line.
func DescribeHolders(holders []Holder) string {
	parts := make([]string, 0, len(holders))
	for _, h := range holders {
		parts = append(parts, h.Describe())
	}
	return strings.Join(parts, "; ")
}

// WaitState is what a queued caller sees: its own place in the queue, how
// long it has waited, and who holds the slots it is waiting for.
type WaitState struct {
	// Position is the caller's 1-based place in the queue; position 1 is
	// admitted next.
	Position int
	// Queued is how many callers are waiting, the caller included.
	Queued  int
	Waited  time.Duration
	Holders []Holder
	// Limit is the cap the caller is waiting under.
	Limit int
	// KeptOpen is how many free slots the caller may not take because they
	// are reserved for other repositories.
	KeptOpen int
}

// Describe renders the state for a human, e.g. "position 2 of 3 in the queue,
// waiting 4m0s; slot holders: run abc (feature), slot held 12m0s".
func (s WaitState) Describe() string {
	holders := "none"
	if len(s.Holders) > 0 {
		holders = DescribeHolders(s.Holders)
	}
	line := fmt.Sprintf("position %d of %d in the queue, waiting %s; slot holders: %s",
		s.Position, s.Queued, s.Waited.Truncate(time.Second), holders)
	if s.KeptOpen > 0 {
		line += fmt.Sprintf("; free slots reserved for other repositories: %d", s.KeptOpen)
	}
	return line
}

// Pool is the shared set of held slots and the queue behind them. The zero
// value is ready to use. The cap is not a property of the pool: each Acquire
// passes the limit from its own run's config, so a config edit applies to the
// next run without a daemon restart. While reservations are in force their own
// limit applies to every caller instead.
type Pool struct {
	mu      sync.Mutex
	holders []*Lease
	waiters []*waiter

	reservations func() (limit int, reserved map[string]int)

	notifyInterval time.Duration
}

// NewPool returns an empty pool.
func NewPool() *Pool {
	return &Pool{}
}

// SetReservations installs the source of the slot reservations, keyed by
// normalized remote; see slotreserve.Next for the rules. It is read on every
// admission decision, so an edit reaches callers that are already waiting. The
// limit comes with it because a waiting run's own limit can predate the
// reservations, and the two only fit together as one configuration. No
// reservations means plain arrival order under each caller's own limit.
//
// Call it before the pool is shared. source runs under the pool's lock and
// must not call back into the pool.
func (p *Pool) SetReservations(source func() (limit int, reserved map[string]int)) {
	p.reservations = source
}

// Lease is a held slot. Release is idempotent and safe on a nil receiver.
type Lease struct {
	pool   *Pool
	holder Holder
	remote string
}

type waiter struct {
	limit  int
	label  string
	remote string
	// lease is set under Pool.mu when the waiter is admitted.
	lease *Lease
	// wake is signalled when the waiter is admitted or the holder set or its
	// place in the queue changed.
	wake chan struct{}
}

// Release frees the slot and admits the waiters it makes room for.
func (l *Lease) Release() {
	if l == nil {
		return
	}
	p := l.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.holders, l)
	if i < 0 {
		return
	}
	p.holders = slices.Delete(p.holders, i, i+1)
	p.admitLocked()
	for _, w := range p.waiters {
		w.signal()
	}
}

// Acquire blocks until fewer than limit slots are held and every earlier
// waiter has been admitted, or ctx ends. It never fails for lack of a slot.
// remote is the normalized remote of the caller's repository, which
// reservations go by and may admit out of order; "" has none.
// A nil pool, or a limit <= 0 while no reservations are in force, means
// unlimited: it returns at once with a nil Lease.
//
// onWait, when non-nil, is called with the caller's WaitState when the wait
// starts and whenever the holder set or its place in the queue changes
// (changed true), and again after DefaultNotifyInterval when nothing changed
// (changed false), so a caller can log on changes and heartbeat on the rest.
//
// It returns the time spent waiting, zero when a slot was free at once, so
// the caller can start its own budget clocks at acquisition. A wait that ends
// without a slot reports its length too, so the caller never books queue
// time as its own.
func (p *Pool) Acquire(ctx context.Context, limit int, label, remote string, onWait func(WaitState, bool)) (*Lease, time.Duration, error) {
	if p == nil {
		return nil, 0, nil
	}
	p.mu.Lock()
	if limit <= 0 {
		if _, reserved := p.reservationsLocked(); len(reserved) == 0 {
			p.mu.Unlock()
			return nil, 0, nil
		}
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, 0, err
	}
	start := time.Now()
	w := &waiter{limit: limit, label: label, remote: remote, wake: make(chan struct{}, 1)}
	p.waiters = append(p.waiters, w)
	// Reservations can admit this caller, or queue it, ahead of others.
	if p.admitLocked() || p.reservedLocked(remote) {
		p.signalOthersLocked(w)
	}
	if w.lease != nil {
		p.mu.Unlock()
		return w.lease, 0, nil
	}
	state := p.waitStateLocked(w, start)
	interval := p.notifyInterval
	p.mu.Unlock()
	if interval <= 0 {
		interval = DefaultNotifyInterval
	}

	changed := true
	for {
		if onWait != nil {
			onWait(state, changed)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			p.mu.Lock()
			lease := w.lease
			if lease == nil {
				i := slices.Index(p.waiters, w)
				p.waiters = slices.Delete(p.waiters, i, i+1)
				moved := p.admitLocked() || p.reservedLocked(remote)
				// Every waiter that was behind this one moved up a place; if a
				// slot was handed out, every waiter's holders changed. A
				// reserved waiter was ahead of earlier arrivals too.
				for j, o := range p.waiters {
					if moved || j >= i {
						o.signal()
					}
				}
			}
			p.mu.Unlock()
			lease.Release()
			return nil, time.Since(start), ctx.Err()
		case <-w.wake:
			timer.Stop()
			changed = true
		case <-timer.C:
			changed = false
		}
		p.mu.Lock()
		if !changed && p.admitLocked() {
			// The reservations were edited while no slot changed hands.
			p.signalOthersLocked(w)
		}
		lease := w.lease
		if lease == nil {
			state = p.waitStateLocked(w, start)
		}
		p.mu.Unlock()
		if lease != nil {
			return lease, time.Since(start), nil
		}
	}
}

func (w *waiter) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (p *Pool) signalOthersLocked(w *waiter) {
	for _, o := range p.waiters {
		if o != w {
			o.signal()
		}
	}
}

// admitLocked hands free slots to the waiters whose turn it is and reports
// whether it admitted any.
func (p *Pool) admitLocked() bool {
	limit, reserved := p.reservationsLocked()
	admitted := false
	for {
		i := p.nextLocked(limit, reserved)
		if i < 0 {
			return admitted
		}
		w := p.waiters[i]
		p.waiters = slices.Delete(p.waiters, i, i+1)
		w.lease = &Lease{pool: p, holder: Holder{Label: w.label, Since: time.Now()}, remote: w.remote}
		p.holders = append(p.holders, w.lease)
		w.signal()
		admitted = true
	}
}

// nextLocked returns the index of the waiter to admit next, or -1. Without
// reservations only the head of the queue qualifies, so a later waiter never
// overtakes an earlier one, not even one whose own limit is lower.
func (p *Pool) nextLocked(limit int, reserved map[string]int) int {
	if len(p.waiters) == 0 {
		return -1
	}
	if len(reserved) == 0 {
		if head := p.waiters[0].limit; head <= 0 || len(p.holders) < head {
			return 0
		}
		return -1
	}
	queue := make([]slotreserve.Waiter, len(p.waiters))
	for i, w := range p.waiters {
		queue[i] = slotreserve.Waiter{Remote: w.remote, Ready: true}
	}
	return slotreserve.Next(limit, len(p.holders), reserved, p.activeLocked(), queue)
}

func (p *Pool) reservationsLocked() (int, map[string]int) {
	if p.reservations == nil {
		return 0, nil
	}
	return p.reservations()
}

// reservedLocked reports whether remote has a reservation.
func (p *Pool) reservedLocked(remote string) bool {
	if remote == "" {
		return false
	}
	_, reserved := p.reservationsLocked()
	return reserved[remote] > 0
}

// activeLocked counts the held slots per remote.
func (p *Pool) activeLocked() map[string]int {
	active := make(map[string]int)
	for _, l := range p.holders {
		active[l.remote]++
	}
	return active
}

// waitStateLocked reports where the queued waiter w stands.
func (p *Pool) waitStateLocked(w *waiter, start time.Time) WaitState {
	state := WaitState{
		Position: slices.Index(p.waiters, w) + 1,
		Queued:   len(p.waiters),
		Waited:   time.Since(start),
		Holders:  p.holdersLocked(),
		Limit:    w.limit,
	}
	limit, reserved := p.reservationsLocked()
	if len(reserved) == 0 {
		return state
	}
	state.Limit = limit
	state.Position = p.priorityPositionLocked(w, reserved)
	// A waiter is only queued while free slots exist if they are not its own.
	state.KeptOpen = max(0, limit-len(p.holders))
	return state
}

// priorityPositionLocked is w's 1-based place in admission order: waiters an
// open reserved slot is waiting for, then other waiters with a reservation,
// then the rest, each in arrival order.
func (p *Pool) priorityPositionLocked(w *waiter, reserved map[string]int) int {
	open := slotreserve.Open(reserved, p.activeLocked())
	var groups [3][]*waiter
	for _, o := range p.waiters {
		group := 2
		if open[o.remote] > 0 {
			open[o.remote]--
			group = 0
		} else if reserved[o.remote] > 0 {
			group = 1
		}
		groups[group] = append(groups[group], o)
	}
	return slices.Index(slices.Concat(groups[:]...), w) + 1
}

func (p *Pool) holdersLocked() []Holder {
	holders := make([]Holder, 0, len(p.holders))
	for _, l := range p.holders {
		holders = append(holders, l.holder)
	}
	return holders
}
