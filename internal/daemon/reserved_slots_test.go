package daemon

import (
	"context"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	priorityRemote = "github.com/acme/priority-app"
	otherRemote    = "github.com/acme/other-app"

	oneReserved = "reserved_slots:\n  git@github.com:acme/priority-app.git: 1\n"
)

func (h *hostAdmissionManager) submitFor(remote, id string, recovered *db.Run) {
	h.fill(h.reserveAdmission(remote), remote, id, recovered)
}

// fill ends the setup of the submission holding sequence.
func (h *hostAdmissionManager) fill(sequence uint64, remote, id string, recovered *db.Run) {
	h.admitRun(sequence, queuedRun{runID: id, branch: id, remote: remote, recovered: recovered, cancel: func(error) {}, spawn: func() { h.started <- id }})
}

// finish frees the slot of a started run as its goroutine would.
func (h *hostAdmissionManager) finish(id string) {
	h.mu.Lock()
	delete(h.executors, id)
	delete(h.runRemotes, id)
	h.mu.Unlock()
	h.pumpQueue()
}

// expectNoneStarted relies on pumpQueue starting runs before it returns.
func (h *hostAdmissionManager) expectNoneStarted(t *testing.T) {
	t.Helper()
	select {
	case id := <-h.started:
		t.Fatalf("run %s started, want none", id)
	default:
	}
}

func TestReservedSlots_KeptOpenAndPrioritized(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 4\n"+oneReserved)
	for _, id := range []string{"o1", "o2", "o3", "o4", "o5"} {
		h.submitFor(otherRemote, id, nil)
	}
	for _, id := range []string{"o1", "o2", "o3"} {
		h.expectStarted(t, id)
	}
	h.expectNoneStarted(t)

	h.submitFor(priorityRemote, "p1", nil)
	h.expectStarted(t, "p1")
	h.submitFor(priorityRemote, "p2", nil)
	h.submitFor(priorityRemote, "p3", nil)
	h.expectNoneStarted(t)

	// p1 fills the reservation, so a slot any other run frees is a general one.
	for i, id := range []string{"p2", "p3", "o4"} {
		h.finish([]string{"o1", "p2", "p3"}[i])
		h.expectStarted(t, id)
		h.expectNoneStarted(t)
	}
	// The reserved slot itself stays open for the next priority run.
	h.finish("p1")
	h.expectNoneStarted(t)
	h.finish("o2")
	h.expectStarted(t, "o5")
}

func TestReservedSlots_SetupHoldsOnlyItsOwnPriority(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 3\n"+oneReserved)
	slow := h.reserveAdmission(priorityRemote)
	h.submitFor(otherRemote, "o1", nil)
	h.expectStarted(t, "o1")
	h.submitFor(priorityRemote, "p2", nil)
	h.submitFor(otherRemote, "o2", nil)
	h.expectNoneStarted(t)
	h.fill(slow, priorityRemote, "p1", nil)
	h.expectStarted(t, "p1")
	h.expectStarted(t, "p2")
	h.finish("o1")
	h.expectStarted(t, "o2")

	// An abandoned setup gives up its place.
	abandoned := h.reserveAdmission(otherRemote)
	h.submitFor(otherRemote, "o3", nil)
	h.finish("o2")
	h.expectNoneStarted(t)
	h.releaseAdmission(abandoned)
	h.expectStarted(t, "o3")
}

func TestReservedSlots_RecoveredRunsCount(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 2\nmax_load1: 10\n"+oneReserved)
	h.submitFor(priorityRemote, "recovered-p", &db.Run{ID: "recovered-p"})
	h.expectStarted(t, "recovered-p")
	h.submitFor(otherRemote, "o1", nil)
	h.expectStarted(t, "o1")
	h.submitFor(otherRemote, "recovered-o", &db.Run{ID: "recovered-o"})
	h.submitFor(priorityRemote, "p2", nil)

	// p2 has priority but a busy host holds it back; the recovered run must
	// still resume, or its gate could not be answered.
	h.load.Store(50)
	h.finish("o1")
	h.expectStarted(t, "recovered-o")
	h.expectNoneStarted(t)
	h.load.Store(1)
	h.finish("recovered-p")
	h.expectStarted(t, "p2")
}

// With every slot reserved and none in use, nothing but the queue's own
// re-check can notice that an edit lifted the reservation.
func TestReservedSlots_EditReleasesHeldRuns(t *testing.T) {
	h := newHostAdmissionManager(t, "max_concurrent_runs: 1\n"+oneReserved)
	h.submitFor(otherRemote, "o1", nil)
	h.expectNoneStarted(t)
	h.writeConfig(t, "max_concurrent_runs: 1\n")
	h.expectStarted(t, "o1")
}

func TestReservedSlots_Reload(t *testing.T) {
	h := newHostAdmissionManager(t, "agent: claude\n")
	one := map[string]int{priorityRemote: 1}
	for _, step := range []struct {
		yaml  string
		limit int
		want  map[string]int
	}{
		{"agent: claude\n", config.DefaultTestSlots, nil},
		{"test_slots: 3\n" + oneReserved, 3, one},
		{"test_slots: 0\nmax_concurrent_runs: 0\nreserved_slots:\n  bad: 1\n", 3, one},
		{"agent: [invalid\n", 3, one},
		{"test_slots: 0\n" + oneReserved, 0, nil},
		{"test_slots: 3\n", 3, nil},
	} {
		h.writeConfig(t, step.yaml)
		if limit, got := h.testSlotReservations(); limit != step.limit || !maps.Equal(got, step.want) {
			t.Fatalf("after %q: limit %d, reservations %v; want %d, %v", step.yaml, limit, got, step.limit, step.want)
		}
	}
}

// A run's remote has to reach both queues from its repository record.
func TestReservedSlots_RunsCarryTheirRepositorysRemote(t *testing.T) {
	p, d := newParkedRunEnv(t)
	started := make(chan string, 4)
	m := NewRunManager(d, p, func() []pipeline.Step {
		return []pipeline.Step{&notifyBlockStep{name: types.StepTest, started: started}}
	})
	t.Cleanup(m.Shutdown)
	appendConfig(t, p.ConfigFile(), "max_concurrent_runs: 4\ntest_slots: 1\n"+oneReserved)
	repo, head := setupTestGitRepo(t, p, d, "reserved-remote")

	start := func(upstream, branch string) string {
		t.Helper()
		r := *repo
		r.UpstreamURL = upstream
		id, err := m.startRun(context.Background(), &r, branch, head, head, "push", nil, "", "", false, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	other := start(repo.UpstreamURL, "feature/other")
	expectNoQueuedBranch(t, started)
	priority := start("https://github.com/acme/priority-app", "feature/priority")
	m.mu.Lock()
	got := map[string]string{other: m.runRemotes[other], priority: m.runRemotes[priority]}
	m.mu.Unlock()
	if got[priority] != priorityRemote || got[other] == priorityRemote {
		t.Fatalf("run remotes = %v", got)
	}
	select {
	case branch := <-started:
		if branch != "feature/priority" {
			t.Fatalf("Test step of %s took the reserved slot", branch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the priority run's Test step never started")
	}
}

func appendConfig(t *testing.T, path, yaml string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(content, yaml...), 0o644); err != nil {
		t.Fatal(err)
	}
}
