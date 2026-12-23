package daemon

import (
	"os"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// Commands and agents must follow a config edit without a restart, and keep
// the last good cap while the file is broken.
func TestMaxBuildJobs_Reloads(t *testing.T) {
	h := newHostAdmissionManager(t, "max_build_jobs: 4\n")
	for _, step := range []struct {
		yaml string
		want int
	}{{"max_build_jobs: 4\n", 4}, {"max_build_jobs: 6\n", 6}, {"max_build_jobs: -1\n", 6}, {"max_build_jobs: [\n", 6}, {"agent: claude\n", 0}} {
		h.writeConfig(t, step.yaml)
		if got := h.currentMaxBuildJobs(); got != step.want {
			t.Fatalf("after %q: max_build_jobs = %d, want %d", step.yaml, got, step.want)
		}
	}
}

type buildJobsStep struct {
	started chan int
	resume  chan struct{}
	after   chan int
}

func (s *buildJobsStep) Name() types.StepName { return types.StepLint }
func (s *buildJobsStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	s.started <- sctx.MaxBuildJobs()
	select {
	case <-s.resume:
	case <-sctx.Ctx.Done():
		return nil, sctx.Ctx.Err()
	}
	s.after <- sctx.MaxBuildJobs()
	return &pipeline.StepOutcome{}, nil
}

// The daemon must install the live value on the executors it builds, so an
// edit reaches a step that is already executing.
func TestMaxBuildJobs_EditReachesAnExecutingStep(t *testing.T) {
	step := &buildJobsStep{started: make(chan int, 1), resume: make(chan struct{}), after: make(chan int, 1)}
	p, d := startTestDaemonWithSteps(t, func() []pipeline.Step { return []pipeline.Step{step} })
	base, err := os.ReadFile(p.ConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	write := func(line string) {
		t.Helper()
		if err := os.WriteFile(p.ConfigFile(), append(append([]byte(nil), base...), line...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(ch <-chan int, want int) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("step saw max_build_jobs %d, want %d", got, want)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("step did not report in time")
		}
	}

	write("max_build_jobs: 4\n")
	_, headSHA := setupTestGitRepo(t, p, d, "build-jobs-repo")
	client, err := ipc.Dial(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var result ipc.PushReceivedResult
	if err := client.Call(ipc.MethodPushReceived, &ipc.PushReceivedParams{
		Gate: p.RepoDir("build-jobs-repo"),
		Ref:  "refs/heads/feature",
		Old:  "0000000000000000000000000000000000000000",
		New:  headSHA,
	}, &result); err != nil {
		t.Fatal(err)
	}
	expect(step.started, 4)
	write("max_build_jobs: 2\n")
	close(step.resume)
	expect(step.after, 2)
}
