package pipeline

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/testslots"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// SetTestSlotPool installs the pool the Test step takes its slot from. The
// daemon gives every run's executor the same pool, which is what makes
// test_slots a cap across runs and repositories. Without a pool the Test step
// is not capped.
func (e *Executor) SetTestSlotPool(pool *testslots.Pool) {
	e.testSlots = pool
}

// executeWithTestSlot runs execute, which performs one Execute of step
// (including any same-run agent crash retries). The Test step takes a test
// slot first (config test_slots), so only a bounded number of runs across all
// repos do heavy test work at once. A run without a slot waits and never
// fails for lack of one. With its slot held it then waits for the host: see
// waitForTestHost. The request carries the repository's remote, so slots
// reserved for it (config reserved_slots) are honored.
//
// The step's own clocks must not count the wait: the returned wait duration
// is how far the caller advances its phase clock, and agent invocation
// timeouts start inside Execute, after acquisition. While queued the step
// heartbeats an activity line naming the holders, so the watchdog's stall
// clock stays quiet and axi status shows the run as queued, not wedged. The
// slot is released when execute returns on any path, so a step parked at a
// gate holds none and each fix round queues for a slot again. A crash retry
// stays inside the slot it already holds.
func (e *Executor) executeWithTestSlot(step Step, sctx *StepContext, execute func() (*StepOutcome, error)) (*StepOutcome, time.Duration, error) {
	if step.Name() != types.StepTest || e.config == nil {
		outcome, err := execute()
		return outcome, 0, err
	}
	remote := ""
	if sctx.Repo != nil {
		remote = config.RepositoryRemoteKey(sctx.Repo.UpstreamURL)
	}
	label := fmt.Sprintf("run %s (%s)", sctx.Run.ID, sctx.Run.Branch)
	lease, waited, err := e.testSlots.Acquire(sctx.Ctx, e.config.TestSlots, label, remote, func(state testslots.WaitState, changed bool) {
		msg := fmt.Sprintf("queued for a test slot (test_slots=%d): %s", state.Limit, state.Describe())
		if changed {
			sctx.Log(msg)
			return
		}
		if dbErr := e.db.TouchStepActivity(sctx.StepResultID, msg); dbErr != nil {
			slog.Warn("failed to touch step activity in db", "step", step.Name(), "error", dbErr)
		}
	})
	if err != nil {
		return nil, waited, fmt.Errorf("wait for test slot: %w", err)
	}
	defer lease.Release()
	if waited > 0 {
		sctx.Log(fmt.Sprintf("acquired a test slot after waiting %s", waited.Truncate(time.Second)))
	}
	hostSlot, hostWaited, err := e.waitForTestHost(sctx)
	waited += hostWaited
	if err != nil {
		return nil, waited, err
	}
	defer hostSlot.Release()
	outcome, err := execute()
	return outcome, waited, err
}
