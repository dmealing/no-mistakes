package daemon

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/hosthealth"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/slotreserve"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

type queuedRun struct {
	sequence  uint64
	recovered *db.Run
	runID     string
	repoID    string
	branch    string
	remote    string // normalized upstream remote; "" matches no reservation
	gateDir   string
	wtDir     string
	executor  *pipeline.Executor
	cancel    context.CancelCauseFunc
	done      chan struct{}
	agent     agent.Agent
	spawn     func()
}

type resumeWaiter struct {
	runID  string
	remote string
	ready  chan struct{}
}

// activeSlotCountLocked returns the number of runs currently occupying an
// execution slot: active executors that are not parked at an approval gate.
// Callers must hold m.mu.
func (m *RunManager) activeSlotCountLocked() int {
	active := 0
	for runID := range m.executors {
		if !m.parkedRuns[runID] {
			active++
		}
	}
	return active
}

// activeRemotesLocked counts active (non-parked) executors by normalized
// upstream remote for slot reservation checks. Callers must hold m.mu.
func (m *RunManager) activeRemotesLocked() map[string]int {
	active := make(map[string]int)
	for runID := range m.executors {
		if m.parkedRuns[runID] {
			continue
		}
		active[m.runRemotes[runID]]++
	}
	return active
}

// removeResumeWaiterLocked removes any pending resume waiter for runID.
// Callers must hold m.mu.
func (m *RunManager) removeResumeWaiterLocked(runID string) {
	kept := m.resumeQueue[:0]
	for _, w := range m.resumeQueue {
		if w.runID != runID {
			kept = append(kept, w)
		}
	}
	for i := len(kept); i < len(m.resumeQueue); i++ {
		m.resumeQueue[i] = nil
	}
	m.resumeQueue = kept
}

// onRunParked releases runID's concurrency slot while its executor waits at an
// approval gate, keeping the executor registered so gate responses, answers,
// cancellation, and worktree custody continue to work unchanged.
func (m *RunManager) onRunParked(runID string) {
	m.mu.Lock()
	if _, ok := m.executors[runID]; !ok {
		m.mu.Unlock()
		return
	}
	m.parkedRuns[runID] = true
	m.mu.Unlock()
	m.pumpQueue()
}

// onRunResuming re-acquires a concurrency slot for a parked run after its gate
// has been answered. Resumed runs wait on resumeQueue ahead of newly submitted
// runs in runQueue so they never starve behind new arrivals.
func (m *RunManager) onRunResuming(ctx context.Context, runID string) error {
	m.mu.Lock()
	if !m.parkedRuns[runID] {
		m.mu.Unlock()
		return nil
	}
	waiter := &resumeWaiter{
		runID:  runID,
		remote: m.runRemotes[runID],
		ready:  make(chan struct{}),
	}
	m.resumeQueue = append(m.resumeQueue, waiter)
	m.mu.Unlock()

	m.pumpQueue()

	select {
	case <-waiter.ready:
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return nil
	case <-ctx.Done():
		m.mu.Lock()
		if idx := slices.Index(m.resumeQueue, waiter); idx >= 0 {
			m.resumeQueue = slices.Delete(m.resumeQueue, idx, idx+1)
		}
		m.mu.Unlock()
		return context.Cause(ctx)
	}
}

// slotFreeLocked reports whether a new execution may start under the given
// cap. A non-positive cap means unlimited. Callers must hold m.mu: the
// executors count, parked set, and queues change only under it, so
// check-and-register stays atomic.
func (m *RunManager) slotFreeLocked(maxConc int) bool {
	return maxConc <= 0 || m.activeSlotCountLocked() < maxConc
}

// defaultHostPollInterval is how often a run held back for host headroom, or
// by a reserved slot, is reconsidered.
const defaultHostPollInterval = 10 * time.Second

// executionCapLocked reloads the cap, and the slot reservations, host
// admission settings and max_build_jobs with it, while m.mu is held. Read the
// file directly: LoadGlobal treats a missing file as defaults, which would
// clear a loaded cap during config replacement. The initial zero still means
// unlimited. A failure is logged when it changes, not on every reload, because
// waiting runs reload every few seconds.
func (m *RunManager) executionCapLocked() int {
	data, err := os.ReadFile(m.paths.ConfigFile())
	if err == nil {
		var global *config.GlobalConfig
		global, err = config.LoadGlobalFromBytes(data)
		if err == nil {
			m.maxConcurrentRuns = global.MaxConcurrentRuns
			m.reservedSlots = global.ReservedSlots
			m.testSlotCap = global.TestSlots
			m.hostAdmission = global.HostAdmission
			m.maxBuildJobs = global.MaxBuildJobs
		}
	}
	if err == nil {
		m.configErr = ""
	} else if msg := err.Error(); msg != m.configErr {
		m.configErr = msg
		slog.Warn("failed to load global config for execution cap; retaining previous limit", "error", err)
	}
	return m.maxConcurrentRuns
}

// currentHostAdmission reloads and returns the host admission settings.
func (m *RunManager) currentHostAdmission() config.HostAdmission {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executionCapLocked()
	return m.hostAdmission
}

// testSlotReservations reloads and returns the test_slots cap with the
// reservations that apply to it. No cap means nothing to reserve.
func (m *RunManager) testSlotReservations() (int, map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executionCapLocked()
	if m.testSlotCap <= 0 {
		return 0, nil
	}
	return m.testSlotCap, m.reservedSlots
}

// currentMaxBuildJobs reloads and returns the max_build_jobs cap.
func (m *RunManager) currentMaxBuildJobs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executionCapLocked()
	return m.maxBuildJobs
}

// deferForHostLocked reports whether next must stay queued because the host
// has no headroom, and schedules the re-check when it must. Only the start and
// end of a deferral are logged. A recovered run is never deferred: it started
// before the restart, and it has to resume for its gate to be answerable.
// Callers must hold m.mu.
func (m *RunManager) deferForHostLocked(next queuedRun) bool {
	if next.recovered != nil {
		return false
	}
	reason := hosthealth.Shortfall(m.hostAdmission.MaxLoad1, m.hostAdmission.MinAvailMemGiB, m.hostHealth)
	if reason == "" {
		if m.hostDeferred {
			m.hostDeferred = false
			slog.Info("host has headroom again; admitting queued runs")
		}
		return false
	}
	if !m.hostDeferred {
		m.hostDeferred = true
		slog.Info("deferring queued run until the host has headroom", "run_id", next.runID, "branch", next.branch, "reason", reason)
	}
	m.retryQueueLocked()
	return true
}

// retryQueueLocked schedules one re-check of the queue, for runs held back by
// something no finishing run will announce. Callers must hold m.mu.
func (m *RunManager) retryQueueLocked() {
	if m.queueRetry != nil {
		return
	}
	m.queueRetry = time.AfterFunc(m.hostPollInterval, func() {
		m.mu.Lock()
		m.queueRetry = nil
		m.mu.Unlock()
		m.pumpQueue()
	})
}

// reserveAdmission takes a place in the queue for a submission still in setup.
// remote gives that place its repository's priority.
func (m *RunManager) reserveAdmission(remote string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.executionCapLocked()
	m.nextAdmission++
	sequence := m.nextAdmission
	m.runQueue = append(m.runQueue, queuedRun{sequence: sequence, remote: remote})
	return sequence
}

func (m *RunManager) releaseAdmission(sequence uint64) {
	m.mu.Lock()
	for i, qe := range m.runQueue {
		if qe.sequence == sequence && qe.spawn == nil {
			m.runQueue = slices.Delete(m.runQueue, i, i+1)
			m.mu.Unlock()
			m.pumpQueue()
			return
		}
	}
	m.mu.Unlock()
}

func (m *RunManager) admitRun(sequence uint64, qe queuedRun) {
	m.mu.Lock()
	if m.shuttingDown.Load() {
		m.mu.Unlock()
		m.shutdownQueuedRun(qe)
		return
	}
	for i := range m.runQueue {
		if m.runQueue[i].sequence == sequence {
			qe.sequence = sequence
			m.runQueue[i] = qe
			break
		}
	}
	m.mu.Unlock()
	m.pumpQueue()
}

// nextQueuedLocked returns the index of the queued run to start next, or -1
// when none may start. An entry still in setup is never picked and, under a
// cap, holds back the entries behind it. Callers must hold m.mu and have
// checked that a slot is free.
func (m *RunManager) nextQueuedLocked(maxConc int) int {
	if maxConc <= 0 {
		return slices.IndexFunc(m.runQueue, func(qe queuedRun) bool { return qe.spawn != nil })
	}
	if len(m.reservedSlots) > 0 {
		return m.nextReservedLocked(maxConc, func(queuedRun) bool { return true })
	}
	if m.runQueue[0].spawn == nil {
		return -1
	}
	return 0
}

// nextRecoveredLocked is nextQueuedLocked for recovered runs alone. It finds
// none unless reservations are in force, because only they reorder the queue.
func (m *RunManager) nextRecoveredLocked(maxConc int) int {
	if maxConc <= 0 || len(m.reservedSlots) == 0 {
		return -1
	}
	return m.nextReservedLocked(maxConc, func(qe queuedRun) bool { return qe.recovered != nil })
}

// nextResumeLocked returns the index in resumeQueue to wake next, or -1 when
// none may take a slot. Callers must hold m.mu and have checked that a slot is
// free.
func (m *RunManager) nextResumeLocked(maxConc int) int {
	if maxConc <= 0 {
		return 0
	}
	if len(m.reservedSlots) > 0 {
		active := m.activeRemotesLocked()
		waiters := make([]slotreserve.Waiter, len(m.resumeQueue))
		for i, w := range m.resumeQueue {
			waiters[i] = slotreserve.Waiter{Remote: w.remote, Ready: true}
		}
		return slotreserve.Next(maxConc, m.activeSlotCountLocked(), m.reservedSlots, active, waiters)
	}
	return 0
}

// nextReservedLocked applies the slot reservations to the queued runs that
// consider accepts.
func (m *RunManager) nextReservedLocked(maxConc int, consider func(queuedRun) bool) int {
	active := m.activeRemotesLocked()
	var waiters []slotreserve.Waiter
	var indexes []int
	for i, qe := range m.runQueue {
		if consider(qe) {
			waiters = append(waiters, slotreserve.Waiter{Remote: qe.remote, Ready: qe.spawn != nil})
			indexes = append(indexes, i)
		}
	}
	next := slotreserve.Next(maxConc, m.activeSlotCountLocked(), m.reservedSlots, active, waiters)
	if next < 0 {
		return -1
	}
	return indexes[next]
}

func (m *RunManager) pumpQueue() {
	m.mu.Lock()
	defer m.mu.Unlock()
	maxConc := m.executionCapLocked()
	// Drain answered (resuming) runs first so they resume ahead of newly
	// submitted runs and are exempt from host-headroom deferral, just like
	// recovered runs.
	for !m.shuttingDown.Load() && len(m.resumeQueue) > 0 && m.slotFreeLocked(maxConc) {
		i := m.nextResumeLocked(maxConc)
		if i < 0 {
			if maxConc > 0 && len(m.reservedSlots) > 0 {
				m.retryQueueLocked()
			}
			break
		}
		waiter := m.resumeQueue[i]
		m.resumeQueue = slices.Delete(m.resumeQueue, i, i+1)
		delete(m.parkedRuns, waiter.runID)
		close(waiter.ready)
		slog.Info("resuming answered run", "run_id", waiter.runID)
	}
	for !m.shuttingDown.Load() && len(m.runQueue) > 0 && m.slotFreeLocked(maxConc) {
		i := m.nextQueuedLocked(maxConc)
		if i < 0 {
			if maxConc > 0 && len(m.reservedSlots) > 0 {
				// A slot is free but kept open. If no run is active, only
				// this re-check notices an edit that lifts the reservation.
				m.retryQueueLocked()
			}
			return
		}
		if m.deferForHostLocked(m.runQueue[i]) {
			// Priority may have put a new run ahead of a recovered one, which
			// the host never holds back.
			if i = m.nextRecoveredLocked(maxConc); i < 0 {
				return
			}
		}
		next := m.runQueue[i]
		m.runQueue = slices.Delete(m.runQueue, i, i+1)
		m.executors[next.runID] = next.executor
		m.runRemotes[next.runID] = next.remote
		m.cancels[next.runID] = next.cancel
		m.dones[next.runID] = next.done
		m.ciWakes[next.runID] = make(chan struct{}, 1)
		slog.Info("starting admitted run", "run_id", next.runID, "branch", next.branch)
		next.spawn()
	}
	if len(m.runQueue) == 0 {
		m.hostDeferred = false
	}
}

func (m *RunManager) shutdownQueuedRun(qe queuedRun) {
	if qe.spawn == nil {
		return
	}
	if qe.recovered != nil {
		qe.cancel(pipeline.ErrDaemonShutdown)
		_ = qe.agent.Close()
		return
	}
	m.cancelQueuedRun(qe, "daemon shutting down")
}

// extractQueuedLocked removes and returns the queued run with the given id,
// preserving the order of the rest. Callers must hold m.mu.
func (m *RunManager) extractQueuedLocked(runID string) (queuedRun, bool) {
	for i, qe := range m.runQueue {
		if qe.spawn != nil && qe.runID == runID {
			copy(m.runQueue[i:], m.runQueue[i+1:])
			m.runQueue[len(m.runQueue)-1] = queuedRun{}
			m.runQueue = m.runQueue[:len(m.runQueue)-1]
			return qe, true
		}
	}
	return queuedRun{}, false
}

// extractQueuedForBranchLocked removes and returns every queued run for the
// given repo and branch, in queue order. Callers must hold m.mu.
func (m *RunManager) extractQueuedForBranchLocked(repoID, branch string) []queuedRun {
	var out []queuedRun
	kept := m.runQueue[:0]
	for _, qe := range m.runQueue {
		if qe.spawn != nil && qe.repoID == repoID && qe.branch == branch {
			out = append(out, qe)
		} else {
			kept = append(kept, qe)
		}
	}
	for i := len(kept); i < len(m.runQueue); i++ {
		m.runQueue[i] = queuedRun{}
	}
	m.runQueue = kept
	return out
}

// cancelQueuedRun records a queued run terminal without starting or resuming
// its executor and releases its setup resources. A recovered run's head must
// be preserved before its worktree is removed. It frees no execution slot in
// this daemon lifetime, so no pump follows.
func (m *RunManager) cancelQueuedRun(qe queuedRun, cause string) {
	var head string
	var verified bool
	if qe.recovered != nil {
		head, verified = preserveRunHead(m.db, qe.wtDir, qe.recovered)
	}
	var err error
	if verified {
		err = m.db.UpdateRunErrorStatusWithVerifiedHead(qe.runID, cause, types.RunCancelled, head)
	} else {
		err = m.db.UpdateRunErrorStatus(qe.runID, cause, types.RunCancelled)
	}
	if err != nil {
		slog.Error("failed to mark queued run cancelled", "run_id", qe.runID, "error", err)
	}
	if err == nil && qe.recovered != nil && qe.recovered.AwaitingAgentSince != nil {
		parkStart := time.Unix(*qe.recovered.AwaitingAgentSince, 0)
		if dbErr := m.db.CompleteRunAwaitingAgent(qe.runID, time.Since(parkStart).Milliseconds()); dbErr != nil {
			slog.Warn("failed to complete queued run awaiting-agent state", "run_id", qe.runID, "error", dbErr)
		}
	}
	if err == nil {
		status := string(types.RunCancelled)
		event := ipc.Event{
			Type: ipc.EventRunCompleted, RunID: qe.runID, RepoID: qe.repoID,
			Branch: &qe.branch, Status: &status, Error: &cause,
		}
		if qe.recovered != nil {
			event.PRURL = qe.recovered.PRURL
		}
		m.broadcast(event)
	}
	if err == nil && (qe.recovered == nil || verified) {
		m.removeRunWorktree(qe.repoID, qe.runID, qe.gateDir, qe.wtDir, "queued_run_cancelled")
	}
	qe.cancel(nil)
	qe.agent.Close()
	m.closeSubscribers(qe.runID)
	slog.Info("cancelled queued run", "run_id", qe.runID, "branch", qe.branch)
}
