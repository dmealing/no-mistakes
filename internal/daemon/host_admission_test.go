package daemon

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
)

// hostAdmissionManager is a manager whose host health the test controls.
type hostAdmissionManager struct {
	*RunManager
	paths   *paths.Paths
	load    atomic.Int64
	avail   atomic.Int64
	reads   atomic.Int64
	started chan string
}

func newHostAdmissionManager(t *testing.T, configYAML string) *hostAdmissionManager {
	t.Helper()
	p := paths.WithRoot(t.TempDir())
	h := &hostAdmissionManager{RunManager: NewRunManager(nil, p, nil), paths: p, started: make(chan string, 8)}
	h.avail.Store(64)
	h.hostPollInterval = 5 * time.Millisecond
	h.hostHealth = func() (float64, float64, bool) {
		h.reads.Add(1)
		return float64(h.load.Load()), float64(h.avail.Load()), true
	}
	h.writeConfig(t, configYAML)
	t.Cleanup(func() {
		h.mu.Lock()
		h.runQueue = nil
		h.mu.Unlock()
		h.Shutdown()
	})
	return h
}

func (h *hostAdmissionManager) writeConfig(t *testing.T, content string) {
	t.Helper()
	// Replace atomically: the manager may be polling the file.
	tmp := h.paths.ConfigFile() + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Windows refuses to replace a file while a poll has it open.
	var err error
	for range 200 {
		if err = os.Rename(tmp, h.paths.ConfigFile()); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(err)
}

func (h *hostAdmissionManager) submit(id string, recovered *db.Run) {
	h.admitRun(h.reserveAdmission(""), queuedRun{runID: id, branch: id, recovered: recovered, cancel: func(error) {}, spawn: func() { h.started <- id }})
}

func (h *hostAdmissionManager) expectStarted(t *testing.T, id string) {
	t.Helper()
	select {
	case got := <-h.started:
		if got != id {
			t.Fatalf("started %s, want %s", got, id)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("run %s never started", id)
	}
}

// expectDeferred waits until the host has been re-checked several times and
// nothing started.
func (h *hostAdmissionManager) expectDeferred(t *testing.T) {
	t.Helper()
	target := h.reads.Load() + 4
	for deadline := time.Now().Add(10 * time.Second); h.reads.Load() < target; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("deferred run is not being re-checked")
		}
	}
	select {
	case id := <-h.started:
		t.Fatalf("run %s started without host headroom", id)
	default:
	}
}

func TestHostAdmission_DefersQueuedRunsUntilHeadroomReturns(t *testing.T) {
	const thresholds = "max_load1: 10\nmin_avail_mem_gib: 8\n"
	for _, tc := range []struct {
		name            string
		starve, recover func(*testing.T, *hostAdmissionManager)
	}{
		{
			name:    "load",
			starve:  func(_ *testing.T, h *hostAdmissionManager) { h.load.Store(50) },
			recover: func(_ *testing.T, h *hostAdmissionManager) { h.load.Store(1) },
		},
		{
			name:    "memory",
			starve:  func(_ *testing.T, h *hostAdmissionManager) { h.avail.Store(2) },
			recover: func(_ *testing.T, h *hostAdmissionManager) { h.avail.Store(32) },
		},
		{
			name:    "config edit",
			starve:  func(_ *testing.T, h *hostAdmissionManager) { h.load.Store(50) },
			recover: func(t *testing.T, h *hostAdmissionManager) { h.writeConfig(t, "max_load1: 0\n") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHostAdmissionManager(t, thresholds)
			h.submit("running", nil)
			h.expectStarted(t, "running")

			tc.starve(t, h)
			h.submit("first", nil)
			h.submit("second", nil)
			h.expectDeferred(t)
			if !h.tracksRun("first") || !h.tracksRun("running") {
				t.Fatal("a deferral dropped a run")
			}
			tc.recover(t, h)
			h.expectStarted(t, "first")
			h.expectStarted(t, "second")
		})
	}
}

func TestHostAdmission_LogsOncePerDeferral(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(previous)

	h := newHostAdmissionManager(t, "max_load1: 10\n")
	for _, id := range []string{"one", "two"} {
		h.load.Store(50)
		h.submit(id, nil)
		h.expectDeferred(t)
		h.load.Store(1)
		h.expectStarted(t, id)
	}
	h.mu.Lock() // every admission log is written under mu
	defer h.mu.Unlock()
	if n := strings.Count(buf.String(), "deferring queued run"); n != 2 {
		t.Fatalf("deferral logged %d times over two episodes:\n%s", n, buf.String())
	}
}

func TestHostAdmission_UnsetNeverReadsTheHost(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 0\n")
	h.load.Store(1000)
	h.avail.Store(0)
	h.submit("run", nil)
	h.expectStarted(t, "run")
	if n := h.reads.Load(); n != 0 {
		t.Fatalf("host read %d times with no threshold set", n)
	}
}

// A recovered run parked at a gate can only be answered once it resumes.
func TestHostAdmission_RecoveredRunsAreNotDeferred(t *testing.T) {
	h := newHostAdmissionManager(t, "max_load1: 10\n")
	h.load.Store(50)
	h.submit("recovered", &db.Run{ID: "recovered"})
	h.expectStarted(t, "recovered")
}

func TestHostAdmission_ShutdownStopsReChecking(t *testing.T) {
	h := newHostAdmissionManager(t, "max_load1: 10\n")
	h.load.Store(50)
	h.submit("run", nil)
	h.expectDeferred(t)
	h.mu.Lock()
	h.runQueue = nil // a bare fixture has no database to record a cancellation in
	h.mu.Unlock()
	h.Shutdown()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.queueRetry != nil {
		t.Fatal("a re-check is still scheduled after shutdown")
	}
}

// Test steps and queued runs must follow a config edit without a restart, and
// keep the last good settings while the file is broken.
func TestHostAdmission_SettingsReload(t *testing.T) {
	h := newHostAdmissionManager(t, "max_load1: 10\n")
	for _, step := range []struct {
		yaml string
		want float64
	}{{"max_load1: 10\n", 10}, {"max_load1: 20\n", 20}, {"max_load1: -1\n", 20}, {"agent: claude\n", 0}} {
		h.writeConfig(t, step.yaml)
		if got := h.currentHostAdmission().MaxLoad1; got != step.want {
			t.Fatalf("after %q: max_load1 = %v, want %v", step.yaml, got, step.want)
		}
	}
}
