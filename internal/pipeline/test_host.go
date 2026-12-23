package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/hosthealth"
	"github.com/kunchenguid/no-mistakes/internal/testslots"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const defaultTestHostPollInterval = 5 * time.Second

// TestHostGate is what the Test step waits on besides the daemon's own slot
// pool: headroom on this machine, and a slot in a lock directory shared with
// other tools.
type TestHostGate struct {
	// Settings returns the current global settings. It is read on every poll,
	// so a config edit also reaches a Test step that is already waiting.
	Settings func() config.HostAdmission
	Health   hosthealth.Reader
	// PollInterval is the time between checks while waiting; 0 is the default.
	PollInterval time.Duration
}

// SetTestHostGate installs the host checks the Test step passes before it
// executes. Without a gate it makes none.
func (e *Executor) SetTestHostGate(gate *TestHostGate) {
	e.testHost = gate
}

// waitForTestHost blocks until the host has headroom and, when a lock
// directory is configured, a shared slot is held. Headroom is checked first so
// that a run waiting for it never occupies a slot other tools could use. The
// returned duration is 0 when there was nothing to wait for. The caller
// releases the slot, which is nil when no directory is configured.
func (e *Executor) waitForTestHost(sctx *StepContext) (*testslots.FileSlot, time.Duration, error) {
	gate := e.testHost
	if gate == nil {
		return nil, 0, nil
	}
	interval := gate.PollInterval
	if interval <= 0 {
		interval = defaultTestHostPollInterval
	}

	start := time.Now()
	var waited time.Duration
	var loggedKind string
	var lastNotice time.Time
	for {
		if err := sctx.Ctx.Err(); err != nil {
			return nil, waited, fmt.Errorf("wait for test host: %w", err)
		}
		settings := gate.Settings()
		kind := "host headroom"
		reason := hosthealth.Shortfall(settings.MaxLoad1, settings.MinAvailMemGiB, gate.Health)
		if reason == "" {
			if settings.TestSlotLockDir == "" || settings.TestSlotLockCount <= 0 {
				return nil, e.finishTestHostWait(sctx, waited), nil
			}
			slot, err := testslots.TryAcquireFile(settings.TestSlotLockDir, settings.TestSlotLockCount, "no-mistakes/"+sctx.Run.Branch, sctx.WorkDir)
			if err != nil {
				return nil, waited, fmt.Errorf("acquire a shared test slot (test_slot_lock_dir): %w", err)
			}
			if slot != nil {
				return slot, e.finishTestHostWait(sctx, waited), nil
			}
			kind = "a shared test slot"
			reason = fmt.Sprintf("all %d slots in %s are held", settings.TestSlotLockCount, settings.TestSlotLockDir)
		}

		// Log when what the run waits for changes. In between only heartbeat,
		// so the stall watchdog sees a queued run and not a wedged one.
		msg := fmt.Sprintf("queued for %s: %s", kind, reason)
		if kind != loggedKind {
			sctx.Log(msg)
			loggedKind, lastNotice = kind, time.Now()
		} else if time.Since(lastNotice) >= testslots.DefaultNotifyInterval {
			if err := e.db.TouchStepActivity(sctx.StepResultID, msg); err != nil {
				slog.Warn("failed to touch step activity in db", "step", types.StepTest, "error", err)
			}
			lastNotice = time.Now()
		}
		sleepContext(sctx.Ctx, interval)
		waited = time.Since(start)
	}
}

func (e *Executor) finishTestHostWait(sctx *StepContext, waited time.Duration) time.Duration {
	if waited > 0 {
		sctx.Log(fmt.Sprintf("host is ready for the test step after waiting %s", waited.Truncate(time.Second)))
	}
	return waited
}

// sleepContext sleeps for d or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
