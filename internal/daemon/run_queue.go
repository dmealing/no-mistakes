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

// slotFreeLocked reports whether a new execution may start under the given
// cap. A non-positive cap means unlimited. Callers must hold m.mu: the
// executors count and the queue change only under it, so check-and-register
// stays atomic.
func (m *RunManager) slotFreeLocked(maxConc int) bool {
	return maxConc <= 0 || len(m.executors) < maxConc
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

// nextReservedLocked applies the slot reservations to the queued runs that
// consider accepts.
func (m *RunManager) nextReservedLocked(maxConc int, consider func(queuedRun) bool) int {
	active := make(map[string]int)
	for runID := range m.executors {
		active[m.runRemotes[runID]]++
	}
	var waiters []slotreserve.Waiter
	var indexes []int
	for i, qe := range m.runQueue {
		if consider(qe) {
			waiters = append(waiters, slotreserve.Waiter{Remote: qe.remote, Ready: qe.spawn != nil})
			indexes = append(indexes, i)
		}
	}
	next := slotreserve.Next(maxConc, len(m.executors), m.reservedSlots, active, waiters)
	if next < 0 {
		return -1
	}
	return indexes[next]
}

func (m *RunManager) pumpQueue() {
	m.mu.Lock()
	defer m.mu.Unlock()
	maxConc := m.executionCapLocked()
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
