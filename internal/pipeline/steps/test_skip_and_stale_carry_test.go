package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// portableCountingCommand appends one line to a counter file outside the
// worktree on each invocation and exits with exitCode.
func portableCountingCommand(t *testing.T, exitCode int) (string, func() int) {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "runs.log")
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = fmt.Sprintf(`echo run>> "%s" && exit /b %d`, counter, exitCode)
	} else {
		cmd = fmt.Sprintf(`printf 'run\n' >> %q && exit %d`, counter, exitCode)
	}
	return cmd, func() int {
		raw, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}
}

// portableCountingFileCheckCommand increments a counter file outside the
// worktree and succeeds only when fileName exists in the worktree.
func portableCountingFileCheckCommand(t *testing.T, fileName string) (string, func() int) {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "runs.log")
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = fmt.Sprintf(`echo run>> "%s" && if exist "%s" (exit /b 0) else (exit /b 1)`, counter, fileName)
	} else {
		cmd = fmt.Sprintf(`printf 'run\n' >> %q && test -f %q`, counter, fileName)
	}
	return cmd, func() int {
		raw, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}
}

func seedStepRound(t *testing.T, sctx *pipeline.StepContext, round int, trigger string, findings types.Findings) {
	t.Helper()
	if sctx.StepResultID == "" {
		sr, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepTest)
		if err != nil {
			t.Fatal(err)
		}
		sctx.StepResultID = sr.ID
	}
	raw, err := types.MarshalFindingsJSON(findings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(sctx.StepResultID, round, trigger, &raw, nil, 10); err != nil {
		t.Fatal(err)
	}
}

// Passing round 1 at HEAD X followed by a no-op fix round with a clean tree
// skips re-running commands.test and completes with TestedHeadSHA == X.
func TestTestStep_SkipsConfiguredCommandOnUnchangedPassingHead_SkipLiveEvidence(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, runs := portableCountingCommand(t, 0)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			// Fix agent makes no changes.
			return &agent.Result{Output: json.RawMessage(`{"summary":"no code change needed"}`)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.Test.SkipLiveEvidence = true
	var logs []string
	sctx.Log = func(line string) { logs = append(logs, line) }

	seedStepRound(t, sctx, 1, "initial", types.Findings{
		Summary:       "configured test command passed",
		Tested:        []string{testCmd},
		TestedHeadSHA: headSHA,
		Verdict:       types.TestVerdictNoGo,
		Items: []types.Finding{{
			ID:          "test-1",
			Severity:    types.FindingSeverityError,
			Category:    types.FindingCategoryTestVerdict,
			Action:      types.ActionAutoFix,
			Description: "live validation verdict: no-go",
		}},
	})

	sctx.Fixing = true
	sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","category":"test-verdict","action":"auto-fix","description":"live validation verdict: no-go"}]}`

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 0 {
		t.Fatalf("configured test command ran %d times on unchanged passing HEAD, want 0", runs())
	}
	if outcome.NeedsApproval || outcome.ExitCode != 0 {
		t.Fatalf("outcome = %+v, want clean pass", outcome)
	}
	if outcome.FixSummary != NoChangesAppliedSummary {
		t.Fatalf("FixSummary = %q, want %q", outcome.FixSummary, NoChangesAppliedSummary)
	}
	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	if findings.TestedHeadSHA != headSHA {
		t.Fatalf("TestedHeadSHA = %q, want %q", findings.TestedHeadSHA, headSHA)
	}
	if len(findings.Tested) != 1 || findings.Tested[0] != testCmd {
		t.Fatalf("Tested = %q, want [%q]", findings.Tested, testCmd)
	}
	wantLog := fmt.Sprintf("skipping configured test command: HEAD %s already passed in round 1 with clean working tree", shortObjectID(headSHA))
	if !containsLog(logs, wantLog) {
		t.Fatalf("logs = %q, want %q", logs, wantLog)
	}
}

// End-to-end through the executor with live evidence enabled: round 1 passes
// commands.test on HEAD X and parks with an auto-fixable no-go; round 2's
// fixer makes no changes with a clean tree -> commands.test is NOT executed a
// second time and the step finishes green with TestedHeadSHA == X.
func TestTestStep_SkipsConfiguredCommandOnUnchangedPassingHead_ExecutorLiveEvidence(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, runs := portableCountingCommand(t, 0)
	var mu sync.Mutex
	var calls int
	var evidencePrompts []string
	ag := &mockAgent{
		name: "test",
		runFn: func(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			switch call {
			case 1:
				// Round 1 evidence turn: baseline passed, live scenario failed.
				mu.Lock()
				evidencePrompts = append(evidencePrompts, opts.Prompt)
				mu.Unlock()
				return &agent.Result{Output: json.RawMessage(`{"summary":"scenario failed","findings":[],"tested":["manual"],"testing_summary":"scenario failed","artifacts":[],"scenarios":[{"name":"check flow","result":"fail","live":true,"evidence":"out","reason":""}],"verdict":"no-go"}`)}, nil
			case 2:
				// Round 2 fix turn: makes no changes.
				return &agent.Result{Output: json.RawMessage(`{"summary":"no changes required"}`)}, nil
			default:
				// Round 2 evidence turn: passes.
				mu.Lock()
				evidencePrompts = append(evidencePrompts, opts.Prompt)
				mu.Unlock()
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			}
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.AutoFix.Test = 2
	sctx.Config.CIMode = config.CIModeLocal

	exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, nil)
	if err := exec.Execute(context.Background(), sctx.Run, sctx.Repo, dir); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if runs() != 1 {
		t.Fatalf("configured test command ran %d times, want 1 (skipped on unchanged passing HEAD in round 2)", runs())
	}
	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %s, want %s", run.Status, types.RunCompleted)
	}
	steps, err := sctx.DB.GetStepsByRun(sctx.Run.ID)
	if err != nil || len(steps) != 1 || steps[0].FindingsJSON == nil {
		t.Fatalf("unexpected step results: %+v (%v)", steps, err)
	}
	findings, err := types.ParseFindingsJSON(*steps[0].FindingsJSON)
	if err != nil {
		t.Fatal(err)
	}
	if findings.TestedHeadSHA != headSHA {
		t.Fatalf("TestedHeadSHA = %q, want %q", findings.TestedHeadSHA, headSHA)
	}
	// In local CI mode, reusing the passing baseline still tells the evidence
	// turn that commands.test already supplied broad regression at this head.
	if len(evidencePrompts) != 2 || !strings.Contains(evidencePrompts[1], "already ran and passed at this target commit") {
		t.Fatalf("round 2 evidence prompt should reflect the reused passing baseline; got %d prompts", len(evidencePrompts))
	}
}

// Real failure safety test for Fix 1: when round 1 FAILED commands.test at
// HEAD X, a no-op fix round at the same HEAD X MUST still run commands.test
// and the real failure MUST still stop/park the run.
func TestTestStep_DoesNotSkipConfiguredCommandAfterFailedRoundOnSameHead(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, runs := portableCountingCommand(t, 1)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(`{"summary":"could not fix"}`)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.Test.SkipLiveEvidence = true

	// Round 1 failed commands.test on headSHA.
	seedStepRound(t, sctx, 1, "initial", types.Findings{
		Summary:       "configured test command failed",
		Tested:        []string{testCmd},
		TestedHeadSHA: headSHA,
		Items: []types.Finding{{
			ID:          "test-1",
			Severity:    types.FindingSeverityError,
			Category:    types.FindingCategoryTestCommand,
			Action:      types.ActionAutoFix,
			Description: "configured test command failed with exit code 1",
		}},
	})

	// Round 2: fix agent makes no changes on the same headSHA; evidence turn
	// runs because baseline fails.
	calls := 0
	ag.runFn = func(context.Context, agent.RunOpts) (*agent.Result, error) {
		calls++
		if calls == 1 {
			return &agent.Result{Output: json.RawMessage(`{"summary":"no changes applied"}`)}, nil
		}
		return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
	}
	sctx.Fixing = true
	sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","category":"test-command","action":"auto-fix","description":"configured test command failed with exit code 1"}]}`

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 1 {
		t.Fatalf("configured test command ran %d times, want 1 (must not skip after a failed round)", runs())
	}
	if !outcome.NeedsApproval || outcome.ExitCode != 1 {
		t.Fatalf("outcome = %+v, want failing test command to stop/park the run", outcome)
	}
}

// Safety tests for Fix 1: never skip commands.test when HEAD changed, when
// the working tree is dirty, when testCmd changed, or when a newer round
// failed on the same HEAD.
func TestTestStep_DoesNotSkipConfiguredCommandWhenConditionsNotMet(t *testing.T) {
	t.Parallel()

	t.Run("HEAD changed and new commit fails", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", headSHA)

		// Fails once broken.txt is committed by the fix agent.
		counter := filepath.Join(t.TempDir(), "runs.log")
		var testCmd string
		if runtime.GOOS == "windows" {
			testCmd = fmt.Sprintf(`echo run>> "%s" && if exist "broken.txt" (exit /b 1) else (exit /b 0)`, counter)
		} else {
			testCmd = fmt.Sprintf(`printf 'run\n' >> %q && test ! -f broken.txt`, counter)
		}
		runs := func() int {
			raw, err := os.ReadFile(counter)
			if err != nil || strings.TrimSpace(string(raw)) == "" {
				return 0
			}
			return len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
		}

		calls := 0
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				calls++
				if calls == 1 {
					if err := os.WriteFile(filepath.Join(dir, "broken.txt"), []byte("break\n"), 0o644); err != nil {
						return nil, err
					}
					return &agent.Result{Output: json.RawMessage(`{"summary":"edit code"}`)}, nil
				}
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:       "passed",
			Tested:        []string{testCmd},
			TestedHeadSHA: headSHA,
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","action":"auto-fix","description":"fix"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if sctx.Run.HeadSHA == headSHA {
			t.Fatal("expected HEAD to advance after fix commit")
		}
		if runs() != 1 {
			t.Fatalf("configured test command ran %d times, want 1 after HEAD changed", runs())
		}
		if !outcome.NeedsApproval || outcome.ExitCode != 1 {
			t.Fatalf("outcome = %+v, want failing test on new HEAD to stop the run", outcome)
		}
	})

	t.Run("dirty working tree fails tests", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", headSHA)

		counter := filepath.Join(t.TempDir(), "runs.log")
		var testCmd string
		if runtime.GOOS == "windows" {
			testCmd = fmt.Sprintf(`echo run>> "%s" && if exist "dirty.txt" (exit /b 1) else (exit /b 0)`, counter)
		} else {
			testCmd = fmt.Sprintf(`printf 'run\n' >> %q && test ! -f dirty.txt`, counter)
		}
		runs := func() int {
			raw, err := os.ReadFile(counter)
			if err != nil || strings.TrimSpace(string(raw)) == "" {
				return 0
			}
			return len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
		}

		// Leave an uncommitted file in the worktree and take the
		// validation-only fix path (onlyTestBudgetCutFindings) so HEAD stays
		// at headSHA while the tree is dirty.
		if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		var logs []string
		sctx.Log = func(line string) { logs = append(logs, line) }
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:       "passed",
			Tested:        []string{testCmd},
			TestedHeadSHA: headSHA,
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-agent-timeout","severity":"warning","action":"ask-user","description":"budget cut"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if containsLog(logs, "skipping configured test command") {
			t.Fatalf("must not skip configured test command on dirty working tree; logs = %q", logs)
		}
		if runs() < 1 {
			t.Fatalf("configured test command ran %d times, want >= 1 on dirty working tree", runs())
		}
		if !outcome.NeedsApproval || outcome.ExitCode != 1 {
			t.Fatalf("outcome = %+v, want failing test on dirty tree to stop the run", outcome)
		}
	})

	t.Run("configured testCmd changed", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", headSHA)

		testCmd, runs := portableCountingCommand(t, 1)
		calls := 0
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				calls++
				if calls == 1 {
					return &agent.Result{Output: json.RawMessage(`{"summary":"no changes"}`)}, nil
				}
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		// Round 1 ran a DIFFERENT test command.
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:       "passed",
			Tested:        []string{"go test ./different/pkg"},
			TestedHeadSHA: headSHA,
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","action":"auto-fix","description":"fix"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if runs() != 1 {
			t.Fatalf("configured test command ran %d times, want 1 when testCmd changed", runs())
		}
		if !outcome.NeedsApproval || outcome.ExitCode != 1 {
			t.Fatalf("outcome = %+v, want failing changed testCmd to stop the run", outcome)
		}
	})

	t.Run("newer round failed after earlier pass on same HEAD", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, headSHA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", headSHA)

		testCmd, runs := portableCountingCommand(t, 1)
		calls := 0
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				calls++
				if calls == 1 {
					return &agent.Result{Output: json.RawMessage(`{"summary":"no changes"}`)}, nil
				}
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:       "passed",
			Tested:        []string{testCmd},
			TestedHeadSHA: headSHA,
		})
		seedStepRound(t, sctx, 2, "auto_fix", types.Findings{
			Summary:       "failed",
			Tested:        []string{testCmd},
			TestedHeadSHA: headSHA,
			Items: []types.Finding{{
				ID:          "test-1",
				Severity:    types.FindingSeverityError,
				Category:    types.FindingCategoryTestCommand,
				Action:      types.ActionAutoFix,
				Description: "configured test command failed with exit code 1",
			}},
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","category":"test-command","action":"auto-fix","description":"configured test command failed with exit code 1"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if runs() != 1 {
			t.Fatalf("configured test command ran %d times, want 1 (must not reach back past round 2 failure)", runs())
		}
		if !outcome.NeedsApproval || outcome.ExitCode != 1 {
			t.Fatalf("outcome = %+v, want failing test command to stop the run", outcome)
		}
	})
}

// Fix 2: failed round 1 with an unselected ask-user question, followed by
// auto-fix round 2 where commands.test passes -> stale ask-user finding from
// the failed round is NOT carried forward, so the passing test step completes
// without parking (both with live_evidence=false and with live evidence on).
func TestTestStep_DropsStaleAskUserFromFailedBaselineOnPassingRound(t *testing.T) {
	t.Parallel()
	const staleQuestion = "The baseline failure was not identified; please advise how to proceed"

	for _, tc := range []struct {
		name             string
		skipLiveEvidence bool
	}{
		{"live_evidence=false", true},
		{"live_evidence=true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			gitCmd(t, dir, "checkout", "--detach", headSHA)

			testCmd, runs := portableCountingFileCheckCommand(t, "fixed.txt")
			var mu sync.Mutex
			calls := 0
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					mu.Lock()
					calls++
					call := calls
					mu.Unlock()
					switch call {
					case 1:
						// Round 1 evidence turn after baseline failed: emits
						// a stale ask-user warning about the baseline failure.
						return &agent.Result{Output: json.RawMessage(`{"summary":"baseline failed","findings":[{"severity":"warning","action":"ask-user","description":"` + staleQuestion + `"}],"tested":["inspect failure"],"testing_summary":"baseline failed","artifacts":[],"scenarios":[{"name":"run suite","result":"fail","live":true,"evidence":"exit 1","reason":""}],"verdict":"no-go"}`)}, nil
					case 2:
						// Round 2 fix turn: fixes the failing baseline test.
						if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("fixed\n"), 0o644); err != nil {
							return nil, err
						}
						return &agent.Result{Output: json.RawMessage(`{"summary":"fix failing test"}`)}, nil
					default:
						// Round 2 evidence turn (only when live_evidence=true).
						return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
					}
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
			sctx.Config.AutoFix.Test = 2
			sctx.Config.Test.SkipLiveEvidence = tc.skipLiveEvidence

			parked := make(chan string, 1)
			exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, func(event ipc.Event) {
				if event.Type == ipc.EventStepCompleted && event.Status != nil && (*event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview)) && event.Findings != nil {
					select {
					case parked <- *event.Findings:
					default:
					}
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := exec.Execute(ctx, sctx.Run, sctx.Repo, dir); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			select {
			case gate := <-parked:
				t.Fatalf("passing test round parked on stale failed-round ask-user finding: %s", gate)
			default:
			}
			if runs() != 2 {
				t.Fatalf("configured test command ran %d times, want 2 (round 1 fail, round 2 pass)", runs())
			}
			run, err := sctx.DB.GetRun(sctx.Run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status != types.RunCompleted {
				t.Fatalf("run status = %s, want %s", run.Status, types.RunCompleted)
			}
			steps, err := sctx.DB.GetStepsByRun(sctx.Run.ID)
			if err != nil || len(steps) != 1 || steps[0].FindingsJSON == nil {
				t.Fatalf("unexpected step results: %+v (%v)", steps, err)
			}
			if got := descriptionCount(t, *steps[0].FindingsJSON, staleQuestion); got != 0 {
				t.Fatalf("stale ask-user finding still present %d times in passing round: %s", got, *steps[0].FindingsJSON)
			}
		})
	}
}

// Real failure safety test for Fix 2: when round 1 fails commands.test with an
// ask-user finding and round 2 STILL fails commands.test, the real failure
// MUST still stop/park the run.
func TestTestStep_StillStopsWhenBaselineContinuesToFail(t *testing.T) {
	t.Parallel()
	const staleQuestion = "The baseline failure was not identified"

	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, runs := portableCountingCommand(t, 1)
	var mu sync.Mutex
	calls := 0
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			switch call {
			case 1:
				return &agent.Result{Output: json.RawMessage(`{"summary":"baseline failed","findings":[{"severity":"warning","action":"ask-user","description":"` + staleQuestion + `"}],"tested":["inspect"],"testing_summary":"baseline failed","artifacts":[],"scenarios":[{"name":"run suite","result":"fail","live":true,"evidence":"exit 1","reason":""}],"verdict":"no-go"}`)}, nil
			case 2:
				// Fixer edits code, but commands.test still exits 1.
				if err := os.WriteFile(filepath.Join(dir, "attempt.txt"), []byte("still broken\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{"summary":"attempt fix"}`)}, nil
			default:
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			}
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.AutoFix.Test = 1
	sctx.Config.Test.SkipLiveEvidence = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parked := make(chan string, 1)
	exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && (*event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview)) && event.Findings != nil {
			select {
			case parked <- *event.Findings:
			default:
			}
		}
	})
	done := make(chan error, 1)
	go func() { done <- exec.Execute(ctx, sctx.Run, sctx.Repo, dir) }()

	var gate string
	select {
	case gate = <-parked:
	case err := <-done:
		t.Fatalf("run finished without parking on a real failing test command (err=%v)", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Test step neither parked nor finished")
	}
	if runs() != 2 {
		t.Fatalf("configured test command ran %d times, want 2", runs())
	}
	if got := testCommandFindings(t, gate); len(got) != 1 {
		t.Fatalf("parked gate must carry the failing test-command finding, got %+v (gate=%s)", got, gate)
	}
	if err := exec.Respond(types.StepTest, types.ActionAbort, nil); err != nil {
		t.Fatal(err)
	}
	<-done
}

// A genuine blocking finding emitted by the CURRENT passing-baseline round
// MUST still stop/park the run, even when a stale ask-user finding from an
// earlier failed baseline round is dropped.
func TestTestStep_PassingBaselineRoundStillParksOnCurrentRoundBlockingFinding(t *testing.T) {
	t.Parallel()
	const (
		staleQuestion  = "The baseline failure was not identified"
		currentFinding = "current round observed a genuine regression on the live surface"
	)

	for _, tc := range []struct {
		name     string
		severity string
		action   string
	}{
		{"current-round ask-user warning", types.FindingSeverityWarning, types.ActionAskUser},
		{"current-round error", types.FindingSeverityError, types.ActionAutoFix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			gitCmd(t, dir, "checkout", "--detach", headSHA)

			testCmd, _ := portableCountingFileCheckCommand(t, "fixed.txt")
			var mu sync.Mutex
			calls := 0
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					mu.Lock()
					calls++
					call := calls
					mu.Unlock()
					switch call {
					case 1:
						return &agent.Result{Output: json.RawMessage(`{"summary":"baseline failed","findings":[{"severity":"warning","action":"ask-user","description":"` + staleQuestion + `"}],"tested":["inspect"],"testing_summary":"baseline failed","artifacts":[],"scenarios":[{"name":"run suite","result":"fail","live":true,"evidence":"exit 1","reason":""}],"verdict":"no-go"}`)}, nil
					case 2:
						if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("fixed\n"), 0o644); err != nil {
							return nil, err
						}
						return &agent.Result{Output: json.RawMessage(`{"summary":"fix baseline"}`)}, nil
					default:
						return &agent.Result{Output: json.RawMessage(`{"summary":"current issue","findings":[{"severity":"` + tc.severity + `","action":"` + tc.action + `","description":"` + currentFinding + `"}],"tested":["live check"],"testing_summary":"found live issue","artifacts":[],"scenarios":[{"name":"live flow","result":"pass","live":true,"evidence":"ok","reason":""}],"verdict":"go"}`)}, nil
					}
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
			sctx.Config.AutoFix.Test = 1

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			parked := make(chan string, 1)
			exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, func(event ipc.Event) {
				if event.Type == ipc.EventStepCompleted && event.Status != nil && (*event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview)) && event.Findings != nil {
					select {
					case parked <- *event.Findings:
					default:
					}
				}
			})
			done := make(chan error, 1)
			go func() { done <- exec.Execute(ctx, sctx.Run, sctx.Repo, dir) }()

			var gate string
			select {
			case gate = <-parked:
			case err := <-done:
				t.Fatalf("run finished without parking on current-round blocking finding (err=%v)", err)
			case <-time.After(30 * time.Second):
				t.Fatal("Test step neither parked nor finished")
			}
			if got := descriptionCount(t, gate, currentFinding); got != 1 {
				t.Fatalf("current-round blocking finding count = %d, want 1; gate = %s", got, gate)
			}
			if got := descriptionCount(t, gate, staleQuestion); got != 0 {
				t.Fatalf("stale failed-round ask-user finding count = %d, want 0; gate = %s", got, gate)
			}
			if err := exec.Respond(types.StepTest, types.ActionAbort, nil); err != nil {
				t.Fatal(err)
			}
			<-done
		})
	}
}

// An ask-user finding raised on a round where commands.test ALREADY PASSED is
// not a stale baseline-failure question and MUST still be carried into the
// next passing round so a human decides it.
func TestTestStep_PassingBaselineRoundKeepsAskUserFromPriorPassingBaselineRound(t *testing.T) {
	t.Parallel()
	const passingBaselineQuestion = "confirm whether this edge case is intended behavior"

	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, _ := portableCountingCommand(t, 0)
	var mu sync.Mutex
	calls := 0
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			switch call {
			case 1:
				return &agent.Result{Output: json.RawMessage(`{"summary":"live issue","findings":[{"severity":"warning","action":"ask-user","description":"` + passingBaselineQuestion + `"}],"tested":["live"],"testing_summary":"failed live scenario","artifacts":[],"scenarios":[{"name":"live flow","result":"fail","live":true,"evidence":"out","reason":""}],"verdict":"no-go"}`)}, nil
			case 2:
				if err := os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{"summary":"fix live scenario"}`)}, nil
			default:
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			}
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.AutoFix.Test = 2

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parked := make(chan string, 1)
	exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && (*event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview)) && event.Findings != nil {
			select {
			case parked <- *event.Findings:
			default:
			}
		}
	})
	done := make(chan error, 1)
	go func() { done <- exec.Execute(ctx, sctx.Run, sctx.Repo, dir) }()

	var gate string
	select {
	case gate = <-parked:
	case err := <-done:
		t.Fatalf("run finished without parking on ask-user finding from prior passing-baseline round (err=%v)", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Test step neither parked nor finished")
	}
	if got := descriptionCount(t, gate, passingBaselineQuestion); got != 1 {
		t.Fatalf("passing-baseline ask-user finding count = %d, want 1; gate = %s", got, gate)
	}
	if err := exec.Respond(types.StepTest, types.ActionAbort, nil); err != nil {
		t.Fatal(err)
	}
	<-done
}
