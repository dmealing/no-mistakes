package steps

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

type spyStep struct {
	name  types.StepName
	calls atomic.Int32
	fn    func(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error)
}

func (s *spyStep) Name() types.StepName { return s.name }

func (s *spyStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(sctx)
	}
	return &pipeline.StepOutcome{}, nil
}

func setupQuickTestExecutorRun(t *testing.T, workDir, baseSHA, headSHA string, cfg *config.Config, runSteps []pipeline.Step) (*pipeline.Executor, *db.DB, *db.Run, *db.Repo, *paths.Paths) {
	t.Helper()
	ensureHermeticOrigin(t, workDir)

	root := t.TempDir()
	p := paths.WithRoot(root)
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	repo, err := database.InsertRepo(workDir, "https://github.com/example/quicktest-repo", "main")
	if err != nil {
		t.Fatalf("insert repo: %v", err)
	}
	run, err := database.InsertRun(repo.ID, "feature", headSHA, baseSHA)
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}

	ag := &mockAgent{name: "mock"}
	exec := pipeline.NewExecutor(database, p, cfg, ag, runSteps, nil)
	return exec, database, run, repo, p
}

func createCustomGitRepo(t *testing.T, baseFiles, branchFiles map[string]string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(testGitExecutable, append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.com")

	writeFiles := func(files map[string]string) {
		for rel, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
	}

	writeFiles(baseFiles)
	runGit("add", "-A")
	runGit("commit", "-m", "initial base commit")
	baseSHA := runGit("rev-parse", "HEAD")

	runGit("checkout", "-b", "feature")
	if len(branchFiles) > 0 {
		writeFiles(branchFiles)
		runGit("add", "-A")
		runGit("commit", "-m", "feature change")
	}
	headSHA := runGit("rev-parse", "HEAD")
	ensureHermeticOrigin(t, dir)
	return dir, baseSHA, headSHA
}

func findStepResult(t *testing.T, database *db.DB, runID string, name types.StepName) *db.StepResult {
	t.Helper()
	rows, err := database.GetStepsByRun(runID)
	if err != nil {
		t.Fatalf("GetStepsByRun: %v", err)
	}
	for _, r := range rows {
		if r.StepName == name {
			return r
		}
	}
	t.Fatalf("step %s not found in step_results", name)
	return nil
}

func TestQuickTestStep_FailingCommandStopsStrictlyBeforeReview(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	reviewSpy := &spyStep{name: types.StepReview}
	testSpy := &spyStep{name: types.StepTest}
	cfg := &config.Config{
		Agent: types.AgentClaude,
		Commands: config.Commands{
			QuickTest: `printf 'FAIL pkg/widget: TestBroken expected 42 got 0\n' && exit 1`,
		},
	}

	executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
		&QuickTestStep{},
		reviewSpy,
		testSpy,
	})

	err := executor.Execute(context.Background(), run, repo, dir)
	if err == nil {
		t.Fatal("Execute() succeeded, want failure from quick_test")
	}
	if !strings.Contains(err.Error(), "exit code 1") || !strings.Contains(err.Error(), "TestBroken expected 42 got 0") {
		t.Fatalf("Execute() error = %q, want exit code and failing test output", err.Error())
	}
	if got := reviewSpy.calls.Load(); got != 0 {
		t.Fatalf("review step calls = %d, want 0 (must stop strictly before review)", got)
	}
	if got := testSpy.calls.Load(); got != 0 {
		t.Fatalf("test step calls = %d, want 0", got)
	}

	// Verify 0 agent invocations recorded in state.sqlite.
	invocations, err := database.GetAgentInvocationsByRun(run.ID)
	if err != nil {
		t.Fatalf("GetAgentInvocationsByRun: %v", err)
	}
	if len(invocations) != 0 {
		t.Fatalf("agent_invocations count = %d, want 0", len(invocations))
	}

	// Verify state.sqlite step_results and runs rows.
	qtRow := findStepResult(t, database, run.ID, types.StepQuickTest)
	if qtRow.Status != types.StepStatusFailed {
		t.Fatalf("quick_test status = %q, want %q", qtRow.Status, types.StepStatusFailed)
	}
	if qtRow.DurationMS == nil {
		t.Fatal("quick_test duration_ms is nil, want recorded duration")
	}
	if qtRow.Error == nil || !strings.Contains(*qtRow.Error, "TestBroken expected 42 got 0") {
		t.Fatalf("quick_test error = %v, want failing test excerpt", qtRow.Error)
	}
	if qtRow.FailureCause != nil {
		t.Fatalf("quick_test failure_cause = %q, want nil (code failure, not transient infra)", *qtRow.FailureCause)
	}

	reviewRow := findStepResult(t, database, run.ID, types.StepReview)
	if reviewRow.Status != types.StepStatusPending {
		t.Fatalf("review status = %q, want %q (never started)", reviewRow.Status, types.StepStatusPending)
	}

	storedRun, err := database.GetRun(run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if storedRun.Status != types.RunFailed {
		t.Fatalf("run status = %q, want %q", storedRun.Status, types.RunFailed)
	}
	if storedRun.Error == nil || !strings.Contains(*storedRun.Error, "TestBroken expected 42 got 0") {
		t.Fatalf("runs.error = %v, want actionable failing test summary", storedRun.Error)
	}
}

func TestQuickTestStep_PassingCommandProceedsToReview(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	reviewSpy := &spyStep{name: types.StepReview}
	testSpy := &spyStep{name: types.StepTest}
	cfg := &config.Config{
		Agent: types.AgentClaude,
		Commands: config.Commands{
			QuickTest: `printf 'PASS quick tests\n'`,
		},
	}

	executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
		&QuickTestStep{},
		reviewSpy,
		testSpy,
	})

	if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	if got := reviewSpy.calls.Load(); got != 1 {
		t.Fatalf("review step calls = %d, want 1", got)
	}
	if got := testSpy.calls.Load(); got != 1 {
		t.Fatalf("test step calls = %d, want 1", got)
	}

	qtRow := findStepResult(t, database, run.ID, types.StepQuickTest)
	if qtRow.Status != types.StepStatusCompleted {
		t.Fatalf("quick_test status = %q, want %q", qtRow.Status, types.StepStatusCompleted)
	}
	if qtRow.DurationMS == nil {
		t.Fatal("quick_test duration_ms is nil, want recorded duration")
	}
}

func TestQuickTestStep_UnconfiguredNonGoRepoSkipsCleanly(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := createCustomGitRepo(t,
		map[string]string{"README.md": "hello\n"},
		map[string]string{"notes.txt": "updated\n"},
	)

	reviewSpy := &spyStep{name: types.StepReview}
	cfg := &config.Config{Agent: types.AgentClaude}

	executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
		&QuickTestStep{},
		reviewSpy,
	})

	if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	if got := reviewSpy.calls.Load(); got != 1 {
		t.Fatalf("review step calls = %d, want 1", got)
	}

	qtRow := findStepResult(t, database, run.ID, types.StepQuickTest)
	if qtRow.Status != types.StepStatusSkipped {
		t.Fatalf("quick_test status = %q, want %q", qtRow.Status, types.StepStatusSkipped)
	}
}

func TestQuickTestStep_DocsOnlyChangeInGoRepoSkipsCleanly(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := createCustomGitRepo(t,
		map[string]string{
			"go.mod":          "module example.com/demo\n\ngo 1.22\n",
			"pkg/a/a.go":      "package a\nfunc Val() int { return 1 }\n",
			"pkg/a/a_test.go": "package a\nimport \"testing\"\nfunc TestFail(t *testing.T) { t.Fatal(\"should not run on docs-only change\") }\n",
			"docs/guide.md":   "# Guide\n",
		},
		map[string]string{
			"docs/guide.md": "# Guide\n\nUpdated prose.\n",
			"README.md":     "Docs only.\n",
		},
	)

	reviewSpy := &spyStep{name: types.StepReview}
	cfg := &config.Config{Agent: types.AgentClaude}

	executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
		&QuickTestStep{},
		reviewSpy,
	})

	if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
		t.Fatalf("Execute() unexpected error on docs-only change: %v", err)
	}
	if got := reviewSpy.calls.Load(); got != 1 {
		t.Fatalf("review step calls = %d, want 1", got)
	}
	qtRow := findStepResult(t, database, run.ID, types.StepQuickTest)
	if qtRow.Status != types.StepStatusSkipped {
		t.Fatalf("quick_test status = %q, want %q", qtRow.Status, types.StepStatusSkipped)
	}
}

func TestQuickTestStep_ChangedFilesEnvScoping(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := createCustomGitRepo(t,
		map[string]string{
			"unchanged.txt":     "base\n",
			"pkg/unchanged.txt": "base\n",
		},
		map[string]string{
			"alpha.txt":    "new\n",
			"sub/beta.txt": "new\n",
		},
	)

	outFile := filepath.Join(t.TempDir(), "captured-env.txt")
	cmd := `printf 'BASE_REF=%s\nBASE_SHA=%s\nHEAD_SHA=%s\nFILES:\n%s\n' "$NM_BASE_REF" "$NM_BASE_SHA" "$NM_HEAD_SHA" "$NM_CHANGED_FILES" > "` + outFile + `"`

	reviewSpy := &spyStep{name: types.StepReview}
	cfg := &config.Config{
		Agent:    types.AgentClaude,
		Commands: config.Commands{QuickTest: cmd},
	}

	executor, _, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
		&QuickTestStep{},
		reviewSpy,
	})

	if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
		t.Fatalf("Execute() unexpected error: %v", err)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	got := string(raw)
	want := "BASE_REF=main\nBASE_SHA=" + baseSHA + "\nHEAD_SHA=" + headSHA + "\nFILES:\nalpha.txt\nsub/beta.txt\n"
	if got != want {
		t.Fatalf("captured env =\n%q\nwant:\n%q", got, want)
	}
	if strings.Contains(got, "unchanged.txt") {
		t.Fatalf("NM_CHANGED_FILES leaked unchanged base files: %q", got)
	}
}

func TestQuickTestStep_SkipTestAndSkipQuickTest(t *testing.T) {
	t.Parallel()

	t.Run("skip test also skips quick_test", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		reviewSpy := &spyStep{name: types.StepReview}
		testSpy := &spyStep{name: types.StepTest}
		cfg := &config.Config{
			Agent:    types.AgentClaude,
			Commands: config.Commands{QuickTest: "exit 1"},
		}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
			testSpy,
		})
		executor.SetSkippedSteps([]types.StepName{types.StepTest})

		if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if reviewSpy.calls.Load() != 1 {
			t.Fatalf("review calls = %d, want 1", reviewSpy.calls.Load())
		}
		if testSpy.calls.Load() != 0 {
			t.Fatalf("test calls = %d, want 0", testSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusSkipped {
			t.Fatalf("quick_test status = %q, want skipped", row.Status)
		}
		if row := findStepResult(t, database, run.ID, types.StepTest); row.Status != types.StepStatusSkipped {
			t.Fatalf("test status = %q, want skipped", row.Status)
		}
	})

	t.Run("skip quick_test keeps test running", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		reviewSpy := &spyStep{name: types.StepReview}
		testSpy := &spyStep{name: types.StepTest}
		cfg := &config.Config{
			Agent:    types.AgentClaude,
			Commands: config.Commands{QuickTest: "exit 1"},
		}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
			testSpy,
		})
		executor.SetSkippedSteps([]types.StepName{types.StepQuickTest})

		if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if reviewSpy.calls.Load() != 1 {
			t.Fatalf("review calls = %d, want 1", reviewSpy.calls.Load())
		}
		if testSpy.calls.Load() != 1 {
			t.Fatalf("test calls = %d, want 1", testSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusSkipped {
			t.Fatalf("quick_test status = %q, want skipped", row.Status)
		}
	})

	t.Run("test.quick_test false disables quick_test", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{
			Agent:    types.AgentClaude,
			Commands: config.Commands{QuickTest: "exit 1"},
			Test:     config.Test{DisableQuickTest: true},
		}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if reviewSpy.calls.Load() != 1 {
			t.Fatalf("review calls = %d, want 1", reviewSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusSkipped {
			t.Fatalf("quick_test status = %q, want skipped", row.Status)
		}
	})
}

func TestQuickTestStep_BuiltInGoFallbackScopesToChangedPackagesOnly(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary not on PATH")
	}

	t.Run("passing changed package succeeds even when untouched package fails", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := createCustomGitRepo(t,
			map[string]string{
				"go.mod": "module example.com/scoped\n\ngo 1.22\n",
				"pkg/changed/changed.go": `package changed
func Add(a, b int) int { return a + b }
`,
				"pkg/changed/changed_test.go": `package changed
import "testing"
func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 { t.Fatal("wrong sum") }
}
`,
				"pkg/untouched/untouched.go": `package untouched
func Broken() int { return 0 }
`,
				"pkg/untouched/untouched_test.go": `package untouched
import "testing"
func TestUntouchedFails(t *testing.T) {
	t.Fatal("untouched package must not run in quick_test")
}
`,
			},
			map[string]string{
				"pkg/changed/changed.go": `package changed
func Add(a, b int) int { return a + b } // touched
`,
			},
		)

		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{Agent: types.AgentClaude}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if reviewSpy.calls.Load() != 1 {
			t.Fatalf("review calls = %d, want 1", reviewSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusCompleted {
			t.Fatalf("quick_test status = %q, want completed", row.Status)
		}
	})

	t.Run("failing changed package stops strictly before review", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := createCustomGitRepo(t,
			map[string]string{
				"go.mod": "module example.com/scoped\n\ngo 1.22\n",
				"pkg/changed/changed.go": `package changed
func Add(a, b int) int { return a + b }
`,
				"pkg/changed/changed_test.go": `package changed
import "testing"
func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 { t.Fatalf("got %d, want 5", got) }
}
`,
			},
			map[string]string{
				"pkg/changed/changed.go": `package changed
func Add(a, b int) int { return a - b }
`,
			},
		)

		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{Agent: types.AgentClaude}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		err := executor.Execute(context.Background(), run, repo, dir)
		if err == nil {
			t.Fatal("Execute() succeeded, want failure from changed Go package test")
		}
		if !strings.Contains(err.Error(), "TestAdd") || !strings.Contains(err.Error(), "go test ./pkg/changed") {
			t.Fatalf("Execute() error = %q, want command and TestAdd failure", err.Error())
		}
		if reviewSpy.calls.Load() != 0 {
			t.Fatalf("review calls = %d, want 0", reviewSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusFailed {
			t.Fatalf("quick_test status = %q, want failed", row.Status)
		}
	})

	t.Run("untrusted branch adding go.mod to non-Go repo does not execute built-in fallback", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := createCustomGitRepo(t,
			map[string]string{"README.md": "plain repo\n"},
			map[string]string{
				"go.mod": "module example.com/injected\n\ngo 1.22\n",
				"a_test.go": `package main
import "testing"
func TestInjected(t *testing.T) { t.Fatal("must not run when go.mod was not in base") }
`,
			},
		)

		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{Agent: types.AgentClaude}
		executor, database, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		if err := executor.Execute(context.Background(), run, repo, dir); err != nil {
			t.Fatalf("Execute() unexpected error: %v", err)
		}
		if reviewSpy.calls.Load() != 1 {
			t.Fatalf("review calls = %d, want 1", reviewSpy.calls.Load())
		}
		if row := findStepResult(t, database, run.ID, types.StepQuickTest); row.Status != types.StepStatusSkipped {
			t.Fatalf("quick_test status = %q, want skipped", row.Status)
		}
	})
}

func TestQuickTestStep_MachineLocalOverrideAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("repository override additional runs when repo quick_test is unset", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{
			Agent: types.AgentClaude,
			CommandOverrides: map[string]config.CommandOverride{
				"quick_test": {
					Additional: []string{`printf 'local quick check red\n' && exit 2`},
				},
			},
		}

		executor, _, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		err := executor.Execute(context.Background(), run, repo, dir)
		if err == nil {
			t.Fatal("Execute() succeeded, want failure from machine-local quick_test check")
		}
		if !strings.Contains(err.Error(), "exit code 2") || !strings.Contains(err.Error(), "local quick check red") {
			t.Fatalf("Execute() error = %q, want exit code 2 and check output", err.Error())
		}
		if reviewSpy.calls.Load() != 0 {
			t.Fatalf("review calls = %d, want 0", reviewSpy.calls.Load())
		}
	})

	t.Run("repository override additional keeps the built-in Go fallback", func(t *testing.T) {
		t.Parallel()
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("go binary not on PATH")
		}
		dir, baseSHA, headSHA := createCustomGitRepo(t,
			map[string]string{"go.mod": "module example.com/additive\n\ngo 1.22\n"},
			map[string]string{"a_test.go": "package a\nimport \"testing\"\nfunc TestRed(t *testing.T) { t.Fatal(\"red\") }\n"},
		)
		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{
			Agent: types.AgentClaude,
			CommandOverrides: map[string]config.CommandOverride{
				"quick_test": {Additional: []string{"exit 0"}},
			},
		}

		executor, _, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		err := executor.Execute(context.Background(), run, repo, dir)
		if err == nil || !strings.Contains(err.Error(), "TestRed") {
			t.Fatalf("Execute() error = %v, want built-in Go quick test failure", err)
		}
		if reviewSpy.calls.Load() != 0 {
			t.Fatalf("review calls = %d, want 0", reviewSpy.calls.Load())
		}
	})

	t.Run("timeout stops quick_test before review", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		reviewSpy := &spyStep{name: types.StepReview}
		cfg := &config.Config{
			Agent:            types.AgentClaude,
			QuickTestTimeout: 200 * time.Millisecond,
			Commands:         config.Commands{QuickTest: "sleep 30"},
		}

		executor, _, run, repo, _ := setupQuickTestExecutorRun(t, dir, baseSHA, headSHA, cfg, []pipeline.Step{
			&QuickTestStep{},
			reviewSpy,
		})

		err := executor.Execute(context.Background(), run, repo, dir)
		if err == nil {
			t.Fatal("Execute() succeeded, want timeout failure")
		}
		if !strings.Contains(err.Error(), "timed out after 200ms") {
			t.Fatalf("Execute() error = %q, want timeout message", err.Error())
		}
		if reviewSpy.calls.Load() != 0 {
			t.Fatalf("review calls = %d, want 0", reviewSpy.calls.Load())
		}
	})
}

func TestChangedGoPackages_FiltersExcludedAndNestedModules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	writeFile := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/root\n\ngo 1.22\n")
	writeFile("main.go", "package main\n")
	writeFile("pkg/ok/ok.go", "package ok\n")
	writeFile("pkg/ok/ok_test.go", "package ok\n")
	writeFile("pkg/ok/testdata/fixture.go", "package testdata\n")
	writeFile("vendor/dep/dep.go", "package dep\n")
	writeFile("internal/e2e/suite_test.go", "//go:build e2e\n\npackage e2e\n")
	writeFile("submod/go.mod", "module example.com/sub\n\ngo 1.22\n")
	writeFile("submod/sub.go", "package submod\n")

	changed := []string{
		"README.md",
		"main.go",
		"pkg/ok/ok.go",
		"pkg/ok/ok_test.go",
		"pkg/ok/testdata/fixture.go",
		"pkg/deleted/gone.go",
		"vendor/dep/dep.go",
		"internal/e2e/suite_test.go",
		"submod/sub.go",
	}

	got := changedGoPackages(dir, changed)
	want := []string{"./", "./pkg/ok"}
	if !slices.Equal(got, want) {
		t.Fatalf("changedGoPackages() = %v, want %v", got, want)
	}
}

func TestQuickTestErrorExcerpt_BoundsOversizedOutput(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("line of verbose test output\n", 200) + "FAIL: TestImportantFailure\n"
	excerpt := quickTestErrorExcerpt(big)
	if !strings.Contains(excerpt, "FAIL: TestImportantFailure") {
		t.Fatalf("excerpt missing tail failure line: %q", excerpt)
	}
	if !strings.Contains(excerpt, "no-mistakes axi logs --step quick_test --full") {
		t.Fatalf("excerpt missing full-log pointer: %q", excerpt)
	}
	if len(excerpt) > quickTestFailureExcerptMaxBytes+200 {
		t.Fatalf("excerpt too large: %d bytes", len(excerpt))
	}
}
