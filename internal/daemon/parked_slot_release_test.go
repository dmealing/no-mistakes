package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// controllableStep signals when it starts and blocks until its release channel
// closes or ctx is cancelled.
type controllableStep struct {
	name    types.StepName
	started chan string
	mu      sync.Mutex
	release map[string]chan struct{}
}

func newControllableStep(name types.StepName) *controllableStep {
	return &controllableStep{
		name:    name,
		started: make(chan string, 16),
		release: make(map[string]chan struct{}),
	}
}

func (s *controllableStep) Name() types.StepName { return s.name }

func (s *controllableStep) allow(branch string) {
	s.mu.Lock()
	ch, ok := s.release[branch]
	if !ok {
		ch = make(chan struct{})
		s.release[branch] = ch
	}
	s.mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (s *controllableStep) releaseCh(branch string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.release[branch]
	if !ok {
		ch = make(chan struct{})
		s.release[branch] = ch
	}
	return ch
}

func (s *controllableStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	s.started <- sctx.Run.Branch
	select {
	case <-s.releaseCh(sctx.Run.Branch):
		return &pipeline.StepOutcome{}, nil
	case <-sctx.Ctx.Done():
		return nil, context.Cause(sctx.Ctx)
	}
}

// branchScopedApprovalStep parks only for branches in parkBranches; other
// branches pass immediately.
type branchScopedApprovalStep struct {
	name         types.StepName
	parkBranches map[string]bool
	parked       chan string
}

func (s *branchScopedApprovalStep) Name() types.StepName { return s.name }

func (s *branchScopedApprovalStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	if !s.parkBranches[sctx.Run.Branch] {
		return &pipeline.StepOutcome{}, nil
	}
	if s.parked != nil {
		s.parked <- sctx.Run.Branch
	}
	return &pipeline.StepOutcome{
		NeedsApproval: true,
		Findings:      `{"findings":[{"id":"doc-1","severity":"warning","description":"needs operator answer","action":"ask-user"}],"summary":"needs operator answer"}`,
	}, nil
}

func waitForParkedGate(t *testing.T, m *RunManager, runID string, step types.StepName) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		m.mu.Lock()
		exec := m.executors[runID]
		parked := m.parkedRuns[runID]
		m.mu.Unlock()
		if exec != nil && parked {
			// Also confirm the step is recorded awaiting approval in DB.
			steps, err := m.db.GetStepsByRun(runID)
			if err != nil {
				t.Fatal(err)
			}
			for _, sr := range steps {
				if sr.StepName == step && sr.Status == types.StepStatusAwaitingApproval {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s did not park at step %s", runID, step)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// With max_concurrent_runs = 1, when Run A parks on a gate it releases its
// concurrency slot so queued Run B starts immediately while Run A stays parked.
func TestMaxConcurrentRuns_ParkedRunReleasesSlotForQueuedRun(t *testing.T) {
	p, d := newParkedRunEnv(t)
	appendConfig(t, p.ConfigFile(), "max_concurrent_runs: 1\n")

	work := newControllableStep(types.StepLint)
	parkStep := &branchScopedApprovalStep{
		name:         types.StepDocument,
		parkBranches: map[string]bool{"feature/run-a": true},
	}
	m := NewRunManager(d, p, func() []pipeline.Step {
		return []pipeline.Step{parkStep, work}
	})
	t.Cleanup(m.Shutdown)

	repo, head := setupTestGitRepo(t, p, d, "park-release-slot")
	runA, err := m.startRun(context.Background(), repo, "feature/run-a", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForParkedGate(t, m, runA, types.StepDocument)

	// Run B must start immediately even though max_concurrent_runs = 1 and Run A is still parked.
	runB, err := m.startRun(context.Background(), repo, "feature/run-b", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	expectQueuedBranch(t, work.started, "feature/run-b")

	// Run A is still parked and tracked in executors.
	runARow, err := d.GetRun(runA)
	if err != nil {
		t.Fatal(err)
	}
	if runARow.Status != types.RunRunning || runARow.AwaitingAgentSince == nil {
		t.Fatalf("Run A should remain parked while Run B runs: status=%s awaiting=%v", runARow.Status, runARow.AwaitingAgentSince)
	}

	// Finish Run B, then approve Run A and verify Run A completes cleanly.
	work.allow("feature/run-b")
	if got := waitForRunTerminalStatus(t, d, runB); got.Status != types.RunCompleted {
		t.Fatalf("Run B status = %s, want completed", got.Status)
	}

	if err := m.HandleRespond(runA, types.StepDocument, types.ActionApprove, nil); err != nil {
		t.Fatalf("approve Run A: %v", err)
	}
	expectQueuedBranch(t, work.started, "feature/run-a")
	work.allow("feature/run-a")
	if got := waitForRunTerminalStatus(t, d, runA); got.Status != types.RunCompleted {
		t.Fatalf("Run A status = %s, want completed", got.Status)
	}
}

// With max_concurrent_runs = 1, when Run A is parked, Run B is running, and
// Run C is queued, answering Run A causes Run A to resume FIRST ahead of Run C
// as soon as Run B frees the slot.
func TestMaxConcurrentRuns_AnsweredRunResumesAheadOfQueuedRuns(t *testing.T) {
	p, d := newParkedRunEnv(t)
	appendConfig(t, p.ConfigFile(), "max_concurrent_runs: 1\n")

	work := newControllableStep(types.StepLint)
	parkStep := &branchScopedApprovalStep{
		name:         types.StepDocument,
		parkBranches: map[string]bool{"feature/run-a": true},
	}
	m := NewRunManager(d, p, func() []pipeline.Step {
		return []pipeline.Step{parkStep, work}
	})
	t.Cleanup(m.Shutdown)

	repo, head := setupTestGitRepo(t, p, d, "park-priority-resume")
	runA, err := m.startRun(context.Background(), repo, "feature/run-a", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForParkedGate(t, m, runA, types.StepDocument)

	runB, err := m.startRun(context.Background(), repo, "feature/run-b", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	expectQueuedBranch(t, work.started, "feature/run-b")

	runC, err := m.startRun(context.Background(), repo, "feature/run-c", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := runStatus(t, d, runC); got != types.RunPending {
		t.Fatalf("Run C status = %s, want pending", got)
	}

	// Answer Run A while Run B holds the sole slot. Run A must wait until Run B
	// finishes, then resume ahead of Run C.
	if err := m.HandleRespond(runA, types.StepDocument, types.ActionApprove, nil); err != nil {
		t.Fatalf("approve Run A: %v", err)
	}
	// Wait until Run A has entered resumeQueue so the ordering assertion is deterministic.
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		queuedForResume := len(m.resumeQueue)
		m.mu.Unlock()
		if queuedForResume == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run A never entered resumeQueue")
		}
		time.Sleep(10 * time.Millisecond)
	}
	expectNoQueuedBranch(t, work.started)

	// Release Run B -> Run A must resume first, NOT Run C.
	work.allow("feature/run-b")
	if got := waitForRunTerminalStatus(t, d, runB); got.Status != types.RunCompleted {
		t.Fatalf("Run B status = %s, want completed", got.Status)
	}
	expectQueuedBranch(t, work.started, "feature/run-a")
	expectNoQueuedBranch(t, work.started)
	if got := runStatus(t, d, runC); got != types.RunPending {
		t.Fatalf("Run C status = %s while Run A is resumed, want pending", got)
	}

	// Release Run A -> now Run C gets the slot.
	work.allow("feature/run-a")
	if got := waitForRunTerminalStatus(t, d, runA); got.Status != types.RunCompleted {
		t.Fatalf("Run A status = %s, want completed", got.Status)
	}
	expectQueuedBranch(t, work.started, "feature/run-c")
	work.allow("feature/run-c")
	if got := waitForRunTerminalStatus(t, d, runC); got.Status != types.RunCompleted {
		t.Fatalf("Run C status = %s, want completed", got.Status)
	}
}

// A parked run from a reserved repository frees its reserved slot while parked
// (so another run from the reserved repo can use it) and re-acquires cleanly on
// resume, while a non-reserved resuming run cannot steal an open reserved slot.
func TestReservedSlots_ParkedReservedRunFreesAndReacquiresSlot(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 2\n"+oneReserved)

	// Start p1 (uses reserved slot) and o1 (uses general slot).
	h.submitFor(priorityRemote, "p1", nil)
	h.expectStarted(t, "p1")
	h.submitFor(otherRemote, "o1", nil)
	h.expectStarted(t, "o1")

	// Queue p2 and o2 while both slots are full.
	h.submitFor(priorityRemote, "p2", nil)
	h.submitFor(otherRemote, "o2", nil)
	h.expectNoneStarted(t)

	// p1 parks -> frees the reserved slot -> p2 immediately takes it!
	// o2 stays queued because o1 holds the general slot.
	h.onRunParked("p1")
	h.expectStarted(t, "p2")
	h.expectNoneStarted(t)

	// Now p1 gets answered while p2 and o1 hold both slots.
	p1Resumed := make(chan error, 1)
	go func() {
		p1Resumed <- h.onRunResuming(context.Background(), "p1")
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		n := len(h.resumeQueue)
		h.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("p1 did not enter resumeQueue")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-p1Resumed:
		t.Fatalf("p1 resumed while both slots were occupied: %v", err)
	default:
	}

	// p2 finishes -> p1 re-acquires the reserved slot ahead of o2!
	h.finish("p2")
	select {
	case err := <-p1Resumed:
		if err != nil {
			t.Fatalf("p1 resume error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("p1 did not re-acquire its reserved slot after p2 finished")
	}
	h.expectNoneStarted(t)

	// Also verify a non-reserved resuming run cannot steal an open reserved slot:
	// park p1 (reserved slot is now open) and o1 (general slot is now open, o2 takes general slot).
	h.onRunParked("o1")
	h.expectStarted(t, "o2")
	h.onRunParked("p1")
	h.expectNoneStarted(t)

	// Now o2 holds the general slot and the reserved slot is open.
	// Answering o1 must NOT steal the reserved slot.
	o1Resumed := make(chan error, 1)
	go func() {
		o1Resumed <- h.onRunResuming(context.Background(), "o1")
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-o1Resumed:
		t.Fatalf("non-reserved o1 stole the open reserved slot: %v", err)
	default:
	}

	// When o2 finishes, o1 resumes into the general slot.
	h.finish("o2")
	select {
	case err := <-o1Resumed:
		if err != nil {
			t.Fatalf("o1 resume error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("o1 did not resume when the general slot freed")
	}
}

// A daemon restart while a run is parked waiting on an answer preserves its
// findings, step state, gate, and worktree, releases its concurrency slot while
// recovered and still waiting, and resumes cleanly to completion once answered.
func TestRestartRecovery_ParkedRunPreservesStateReleasesSlotAndResumes(t *testing.T) {
	p, d := newParkedRunEnv(t)
	appendConfig(t, p.ConfigFile(), "max_concurrent_runs: 1\n")

	work1 := newControllableStep(types.StepLint)
	park1 := &branchScopedApprovalStep{
		name:         types.StepDocument,
		parkBranches: map[string]bool{"feature/parked": true},
	}
	m1 := NewRunManager(d, p, func() []pipeline.Step {
		return []pipeline.Step{park1, work1}
	})

	repo, head := setupTestGitRepo(t, p, d, "restart-parked-recovery")
	parkedID, err := m1.startRun(context.Background(), repo, "feature/parked", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForParkedGate(t, m1, parkedID, types.StepDocument)

	// Write a marker file inside the parked run's worktree to verify worktree
	// custody survives the restart untouched.
	wtDir := p.WorktreeDir(repo.ID, parkedID)
	markerPath := filepath.Join(wtDir, "preserved-across-restart.txt")
	if err := os.WriteFile(markerPath, []byte("keep-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate daemon shutdown while the run is parked.
	m1.Shutdown()

	// Verify DB row, step findings, gate status, and worktree survived shutdown.
	afterShutdownRun, err := d.GetRun(parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if afterShutdownRun.Status != types.RunRunning || afterShutdownRun.AwaitingAgentSince == nil {
		t.Fatalf("after shutdown: status=%s awaiting=%v, want running & parked", afterShutdownRun.Status, afterShutdownRun.AwaitingAgentSince)
	}
	stepsAfterShutdown, err := d.GetStepsByRun(parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stepsAfterShutdown) != 2 || stepsAfterShutdown[0].Status != types.StepStatusAwaitingApproval ||
		stepsAfterShutdown[0].FindingsJSON == nil || !strings.Contains(*stepsAfterShutdown[0].FindingsJSON, "needs operator answer") {
		t.Fatalf("step findings/gate lost across shutdown: %+v", stepsAfterShutdown)
	}
	if data, err := os.ReadFile(markerPath); err != nil || string(data) != "keep-me\n" {
		t.Fatalf("worktree state lost across shutdown: data=%q err=%v", string(data), err)
	}

	// Start a fresh daemon RunManager and recover the parked run.
	work2 := newControllableStep(types.StepLint)
	park2 := &branchScopedApprovalStep{
		name:         types.StepDocument,
		parkBranches: map[string]bool{"feature/parked": true},
	}
	m2 := NewRunManager(d, p, func() []pipeline.Step {
		return []pipeline.Step{park2, work2}
	})
	t.Cleanup(m2.Shutdown)

	plans := m2.recoverableParkedRuns(context.Background())
	if len(plans) != 1 || plans[0].run.ID != parkedID {
		t.Fatalf("recoverable plans = %d, want 1 (%s)", len(plans), parkedID)
	}
	m2.resumeRecoveredRuns(plans)
	waitForParkedGate(t, m2, parkedID, types.StepDocument)

	// Because the recovered parked run releases its slot while still waiting,
	// a newly submitted run must start immediately under max_concurrent_runs: 1!
	newRunID, err := m2.startRun(context.Background(), repo, "feature/fresh", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	expectQueuedBranch(t, work2.started, "feature/fresh")

	// Answer the recovered run while the fresh run holds the slot; it queues
	// to resume and finishes cleanly once the fresh run releases the slot.
	if err := m2.HandleRespond(parkedID, types.StepDocument, types.ActionApprove, nil); err != nil {
		t.Fatalf("approve recovered run: %v", err)
	}
	expectNoQueuedBranch(t, work2.started)

	work2.allow("feature/fresh")
	if got := waitForRunTerminalStatus(t, d, newRunID); got.Status != types.RunCompleted {
		t.Fatalf("fresh run status = %s, want completed", got.Status)
	}

	expectQueuedBranch(t, work2.started, "feature/parked")
	// Worktree file is still intact when the recovered run's next step runs.
	if data, err := os.ReadFile(markerPath); err != nil || string(data) != "keep-me\n" {
		t.Fatalf("worktree state lost on resume: data=%q err=%v", string(data), err)
	}
	work2.allow("feature/parked")
	if got := waitForRunTerminalStatus(t, d, parkedID); got.Status != types.RunCompleted {
		t.Fatalf("recovered run status = %s, want completed", got.Status)
	}
}

func TestShutdownWhileAnsweredRunAwaitsSlot_KeepsGateForRecovery(t *testing.T) {
	p, d := newParkedRunEnv(t)
	appendConfig(t, p.ConfigFile(), "max_concurrent_runs: 1\n")

	newManager := func() (*RunManager, *controllableStep) {
		work := newControllableStep(types.StepLint)
		park := &branchScopedApprovalStep{
			name:         types.StepDocument,
			parkBranches: map[string]bool{"feature/parked": true},
		}
		m := NewRunManager(d, p, func() []pipeline.Step {
			return []pipeline.Step{park, work}
		})
		t.Cleanup(m.Shutdown)
		return m, work
	}

	repo, head := setupTestGitRepo(t, p, d, "shutdown-while-resume-queued")
	m, work := newManager()
	parkedID, err := m.startRun(context.Background(), repo, "feature/parked", head, head, "push", nil, "", "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForParkedGate(t, m, parkedID, types.StepDocument)

	recoverParked := func() {
		t.Helper()
		m, work = newManager()
		plans := m.recoverableParkedRuns(context.Background())
		if len(plans) != 1 || plans[0].run.ID != parkedID {
			t.Fatalf("recoverable plans = %d, want 1 (%s)", len(plans), parkedID)
		}
		m.resumeRecoveredRuns(plans)
		waitForParkedGate(t, m, parkedID, types.StepDocument)
	}

	for _, holder := range []string{"feature/holder-live", "feature/holder-recovered"} {
		if _, err := m.startRun(context.Background(), repo, holder, head, head, "push", nil, "", "", false, "", nil); err != nil {
			t.Fatal(err)
		}
		expectQueuedBranch(t, work.started, holder)
		if err := m.HandleRespond(parkedID, types.StepDocument, types.ActionApprove, nil); err != nil {
			t.Fatalf("approve parked run: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			m.mu.Lock()
			waiting := len(m.resumeQueue)
			m.mu.Unlock()
			if waiting == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("answered run never entered resumeQueue")
			}
			time.Sleep(10 * time.Millisecond)
		}

		m.Shutdown()

		run, err := d.GetRun(parkedID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != types.RunRunning || run.AwaitingAgentSince == nil {
			t.Fatalf("after shutdown: status=%s awaiting=%v, want running and parked", run.Status, run.AwaitingAgentSince)
		}
		steps, err := d.GetStepsByRun(parkedID)
		if err != nil {
			t.Fatal(err)
		}
		if steps[0].Status != types.StepStatusAwaitingApproval {
			t.Fatalf("gate step status = %s, want awaiting_approval", steps[0].Status)
		}
		if _, err := os.Stat(p.WorktreeDir(repo.ID, parkedID)); err != nil {
			t.Fatalf("worktree lost across shutdown: %v", err)
		}
		recoverParked()
	}

	if err := m.HandleRespond(parkedID, types.StepDocument, types.ActionApprove, nil); err != nil {
		t.Fatalf("approve recovered run: %v", err)
	}
	expectQueuedBranch(t, work.started, "feature/parked")
	work.allow("feature/parked")
	if got := waitForRunTerminalStatus(t, d, parkedID); got.Status != types.RunCompleted {
		t.Fatalf("recovered run status = %s, want completed", got.Status)
	}
}
