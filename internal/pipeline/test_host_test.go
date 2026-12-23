package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/testslots"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// fakeHost is a gate over a host whose health and settings the test controls.
type fakeHost struct {
	settings atomic.Pointer[config.HostAdmission]
	load     atomic.Int64
	avail    atomic.Int64
}

func newFakeHost(settings config.HostAdmission) *fakeHost {
	h := &fakeHost{}
	h.settings.Store(&settings)
	h.avail.Store(64)
	return h
}

func (h *fakeHost) gate() *TestHostGate {
	return &TestHostGate{
		Settings:     func() config.HostAdmission { return *h.settings.Load() },
		Health:       func() (float64, float64, bool) { return float64(h.load.Load()), float64(h.avail.Load()), true },
		PollInterval: 5 * time.Millisecond,
	}
}

// startHostRun executes a one-step pipeline in the background. stop cancels it.
func startHostRun(t *testing.T, host *fakeHost, step Step) (logPath string, done <-chan error, stop context.CancelFunc) {
	t.Helper()
	database, p, run, repo := setupTest(t)
	exec := NewExecutor(database, p, &config.Config{}, nil, []Step{step}, nil)
	exec.SetTestHostGate(host.gate())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	result := make(chan error, 1)
	finished := make(chan struct{})
	workDir := t.TempDir()
	go func() {
		defer close(finished)
		result <- exec.Execute(ctx, run, repo, workDir)
	}()
	t.Cleanup(func() { cancel(); <-finished })
	return filepath.Join(p.RunLogDir(run.ID), "test.log"), result, cancel
}

func waitForLog(t *testing.T, path, want string) string {
	t.Helper()
	var log string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		data, _ := os.ReadFile(path)
		if log = string(data); strings.Contains(log, want) {
			return log
		}
	}
	t.Fatalf("step log never contained %q:\n%s", want, log)
	return ""
}

func TestExecutor_TestStepWaitsForHostHeadroom(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings config.HostAdmission
		starve   func(*fakeHost)
		recover  func(*fakeHost)
		reason   string
	}{
		{
			name: "load", settings: config.HostAdmission{MaxLoad1: 10}, reason: "max_load1",
			starve:  func(h *fakeHost) { h.load.Store(50) },
			recover: func(h *fakeHost) { h.load.Store(1) },
		},
		{
			name: "memory", settings: config.HostAdmission{MinAvailMemGiB: 8}, reason: "min_avail_mem_gib",
			starve:  func(h *fakeHost) { h.avail.Store(1) },
			recover: func(h *fakeHost) { h.avail.Store(32) },
		},
		{
			name: "config edit releases a waiting run", settings: config.HostAdmission{MaxLoad1: 10}, reason: "max_load1",
			starve:  func(h *fakeHost) { h.load.Store(50) },
			recover: func(h *fakeHost) { h.settings.Store(&config.HostAdmission{MaxLoad1: 100}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A run waiting for headroom must not occupy a shared slot.
			dir := filepath.Join(t.TempDir(), "slots")
			tc.settings.TestSlotLockDir, tc.settings.TestSlotLockCount = dir, 1
			host := newFakeHost(tc.settings)
			tc.starve(host)
			step := newPassStep(types.StepTest)
			logPath, done, _ := startHostRun(t, host, step)
			waitForLog(t, logPath, tc.reason)
			time.Sleep(50 * time.Millisecond)
			if step.callCount() != 0 {
				t.Fatal("test step executed without host headroom")
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("shared slots were touched while waiting for headroom: %v", err)
			}
			tc.recover(host)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if step.callCount() != 1 {
				t.Fatalf("test step calls = %d, want 1", step.callCount())
			}
			log := waitForLog(t, logPath, "host is ready for the test step")
			if n := strings.Count(log, "queued for host headroom"); n != 1 {
				t.Fatalf("deferral logged %d times, want once:\n%s", n, log)
			}
		})
	}
}

func requireFileSlotFree(t *testing.T, dir string) {
	t.Helper()
	slot, err := testslots.TryAcquireFile(dir, 1, "probe", "")
	if err != nil || slot == nil {
		t.Fatalf("shared slot still held: %v, err %v", slot, err)
	}
	slot.Release()
}

// slotProbeStep records whether the only shared slot was held while it ran.
type slotProbeStep struct {
	dir  string
	held bool
}

func (s *slotProbeStep) Name() types.StepName { return types.StepTest }

func (s *slotProbeStep) Execute(*StepContext) (*StepOutcome, error) {
	slot, err := testslots.TryAcquireFile(s.dir, 1, "probe", "")
	s.held = slot == nil && err == nil
	slot.Release()
	return &StepOutcome{}, nil
}

func TestExecutor_TestStepHoldsASharedSlotOnlyWhileExecuting(t *testing.T) {
	dir := t.TempDir()
	external, err := testslots.TryAcquireFile(dir, 1, "other tool", "")
	if err != nil || external == nil {
		t.Fatal(external, err)
	}
	defer external.Release()
	host := newFakeHost(config.HostAdmission{TestSlotLockDir: dir, TestSlotLockCount: 1})
	step := &slotProbeStep{dir: dir}
	logPath, done, _ := startHostRun(t, host, step)
	waitForLog(t, logPath, "queued for a shared test slot")
	external.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !step.held {
		t.Fatal("test step executed without holding the shared slot")
	}
	requireFileSlotFree(t, dir)
}

func TestExecutor_CancelledWhileWaitingForASharedSlot(t *testing.T) {
	dir := t.TempDir()
	external, err := testslots.TryAcquireFile(dir, 1, "other tool", "")
	if err != nil || external == nil {
		t.Fatal(external, err)
	}
	defer external.Release()
	step := newPassStep(types.StepTest)
	logPath, done, stop := startHostRun(t, newFakeHost(config.HostAdmission{TestSlotLockDir: dir, TestSlotLockCount: 1}), step)
	waitForLog(t, logPath, "queued for a shared test slot")
	stop()
	if err := <-done; err == nil {
		t.Fatal("run cancelled while queued reported success")
	}
	if step.callCount() != 0 {
		t.Fatal("test step executed without a shared slot")
	}
	external.Release()
	requireFileSlotFree(t, dir)
}

func TestExecutor_UnsetHostSettingsNeverWait(t *testing.T) {
	host := newFakeHost(config.HostAdmission{})
	host.load.Store(1000)
	host.avail.Store(0)
	step := newPassStep(types.StepTest)
	logPath, done, _ := startHostRun(t, host, step)
	if err := <-done; err != nil || step.callCount() != 1 {
		t.Fatalf("calls %d, err %v", step.callCount(), err)
	}
	if log := waitForLog(t, logPath, "executing test"); strings.Contains(log, "queued for") {
		t.Fatalf("run queued with nothing configured:\n%s", log)
	}
}

func TestExecutor_OtherStepsIgnoreTheHostGate(t *testing.T) {
	host := newFakeHost(config.HostAdmission{MaxLoad1: 1})
	host.load.Store(1000)
	_, done, _ := startHostRun(t, host, newPassStep(types.StepLint))
	if err := <-done; err != nil {
		t.Fatalf("lint step was held by the host gate: %v", err)
	}
}
