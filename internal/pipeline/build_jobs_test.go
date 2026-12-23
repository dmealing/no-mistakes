package pipeline

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

type envCaptureAgent struct{ envs [][]string }

func (a *envCaptureAgent) Name() string { return "env-capture" }
func (a *envCaptureAgent) Run(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
	a.envs = append(a.envs, opts.Env)
	return &agent.Result{}, nil
}
func (a *envCaptureAgent) Close() error { return nil }

// funcStep runs fn as the Lint step.
type funcStep struct{ fn func(*StepContext) error }

func (s funcStep) Name() types.StepName { return types.StepLint }
func (s funcStep) Execute(sctx *StepContext) (*StepOutcome, error) {
	return &StepOutcome{}, s.fn(sctx)
}

func runBuildJobsStep(t *testing.T, cfg *config.Config, live func() int, fn func(*StepContext) error) [][]string {
	t.Helper()
	database, p, run, repo := setupTest(t)
	ag := &envCaptureAgent{}
	exec := NewExecutor(database, p, cfg, ag, []Step{funcStep{fn}}, nil)
	if live != nil {
		exec.SetMaxBuildJobs(live)
	}
	if err := exec.Execute(context.Background(), run, repo, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return ag.envs
}

func TestExecutor_AgentsReceiveTheBuildJobsCap(t *testing.T) {
	envs := runBuildJobsStep(t, &config.Config{MaxBuildJobs: 3}, nil, func(sctx *StepContext) error {
		if _, err := sctx.RunAgent(agent.RunOpts{}); err != nil {
			return err
		}
		// Steps may also call the agent directly, and an explicit value wins.
		_, err := sctx.Agent.Run(sctx.Ctx, agent.RunOpts{Env: []string{"GOMAXPROCS=1"}})
		return err
	})
	if len(envs) != 2 {
		t.Fatalf("agent ran %d times, want 2", len(envs))
	}
	for _, want := range []string{"GOMAXPROCS=3", "CARGO_BUILD_JOBS=3", "NM_BUILD_JOBS=3"} {
		if !slices.Contains(envs[0], want) {
			t.Errorf("agent environment lacks %s: %v", want, envs[0])
		}
	}
	if !slices.Contains(envs[1], "GOMAXPROCS=1") || slices.Contains(envs[1], "GOMAXPROCS=3") || !slices.Contains(envs[1], "CARGO_BUILD_JOBS=3") {
		t.Errorf("explicit override did not win: %v", envs[1])
	}
}

func TestExecutor_BuildJobsDisabledLeavesAgentEnvironmentAlone(t *testing.T) {
	envs := runBuildJobsStep(t, &config.Config{}, nil, func(sctx *StepContext) error {
		_, err := sctx.RunAgent(agent.RunOpts{})
		return err
	})
	if len(envs) != 1 || envs[0] != nil {
		t.Fatalf("agent environments = %v, want one nil", envs)
	}
}

// A config edit must reach a step that is already executing, for commands and
// agents alike, and must take precedence over the value the run started with.
func TestExecutor_BuildJobsFollowTheLiveValue(t *testing.T) {
	var live atomic.Int64
	live.Store(5)
	envs := runBuildJobsStep(t, &config.Config{MaxBuildJobs: 9}, func() int { return int(live.Load()) }, func(sctx *StepContext) error {
		for _, value := range []int64{5, 2, 0} {
			live.Store(value)
			if _, err := sctx.RunAgent(agent.RunOpts{}); err != nil {
				return err
			}
			env := sctx.EnvWithBuildJobs()
			if value == 0 && env != nil {
				t.Errorf("command environment after disabling = %v, want nil", env)
			}
			if value == 2 && !slices.Contains(env, "NM_BUILD_JOBS=2") {
				t.Errorf("command environment did not follow the edit: %v", env)
			}
		}
		return nil
	})
	if len(envs) != 3 || !slices.Contains(envs[0], "NM_BUILD_JOBS=5") || !slices.Contains(envs[1], "NM_BUILD_JOBS=2") || envs[2] != nil {
		t.Fatalf("agent environments did not follow the live value: %v", envs)
	}
}
