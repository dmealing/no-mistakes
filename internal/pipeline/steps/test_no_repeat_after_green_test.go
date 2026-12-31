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
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// portableHeadLoggingFileCheckCommand logs the current HEAD commit on each run
// and succeeds only when fileName exists in the worktree.
func portableHeadLoggingFileCheckCommand(t *testing.T, fileName string) (string, func() []string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "heads.log")
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = fmt.Sprintf(`git rev-parse HEAD >> "%s" && if exist "%s" (exit /b 0) else (exit /b 1)`, logPath, fileName)
	} else {
		cmd = fmt.Sprintf(`git rev-parse HEAD >> %q && test -f %q`, logPath, fileName)
	}
	return cmd, func() []string {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			return nil
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return nil
		}
		lines := strings.Split(trimmed, "\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
		}
		return lines
	}
}

// Replay of the real incident:
//  1. Round 1: configured test command fails on commit A.
//  2. Evidence agent repairs the test and marks its finding repaired_in_turn.
//  3. Tool commits that repair as commit B.
//  4. Tool re-runs the full command on commit B and it passes.
//  5. The repaired finding becomes a no-op note, so Test finishes green with
//     no fix round, no fix agent invocation, and only one pass on commit B.
//  6. TestedHeadSHA stays at A (live validation stays strict), while
//     BaselinePassedHeadSHA records B.
func TestTestStep_ReplayEvidenceRepairCompletesWithoutFixRoundOrRepeat(t *testing.T) {
	t.Parallel()
	dir, baseSHA, commitA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", commitA)

	testCmd, headsRun := portableHeadLoggingFileCheckCommand(t, "fixed.txt")
	var mu sync.Mutex
	var agentCalls int
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			mu.Lock()
			agentCalls++
			call := agentCalls
			mu.Unlock()
			if call != 1 {
				return nil, fmt.Errorf("unexpected extra agent call %d; no fix round should start", call)
			}
			if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("repaired\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(`{
				"summary": "repaired failing test in this turn",
				"findings": [{
					"severity": "error",
					"file": "fixed.txt",
					"action": "auto-fix",
					"repaired_in_turn": true,
					"description": "unit test failed on missing fixture; repaired in this turn"
				}],
				"tested": ["targeted check"],
				"testing_summary": "repaired failing test and re-verified targeted check",
				"artifacts": [],
				"scenarios": [{"name": "core behavior works", "result": "pass", "live": true, "evidence": "targeted check ok", "reason": ""}],
				"verdict": "go"
			}`)}, nil
		},
	}

	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})
	sctx.Config.AutoFix.Test = 2

	exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.Execute(ctx, sctx.Run, sctx.Repo, dir); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %s, want %s", run.Status, types.RunCompleted)
	}
	commitB := run.HeadSHA
	if commitB == commitA {
		t.Fatal("expected evidence turn repair to advance HEAD from A to B")
	}

	mu.Lock()
	gotAgentCalls := agentCalls
	mu.Unlock()
	if gotAgentCalls != 1 {
		t.Fatalf("agent ran %d times, want 1 (evidence turn only, no fix agent)", gotAgentCalls)
	}

	gotHeads := headsRun()
	if len(gotHeads) != 2 || gotHeads[0] != commitA || gotHeads[1] != commitB {
		t.Fatalf("configured test command ran on heads %q, want [%s (fail), %s (single pass)]", gotHeads, commitA, commitB)
	}

	steps, err := sctx.DB.GetStepsByRun(sctx.Run.ID)
	if err != nil || len(steps) != 1 || steps[0].FindingsJSON == nil {
		t.Fatalf("unexpected step results: %+v (%v)", steps, err)
	}
	rounds, err := sctx.DB.GetRoundsByStep(steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rounds) != 1 {
		t.Fatalf("step ran %d rounds, want 1 (no fix round)", len(rounds))
	}

	findings, err := types.ParseFindingsJSON(*steps[0].FindingsJSON)
	if err != nil {
		t.Fatal(err)
	}
	if findings.TestedHeadSHA != commitA {
		t.Fatalf("TestedHeadSHA = %q, want pre-edit commit A %q", findings.TestedHeadSHA, commitA)
	}
	if findings.BaselinePassedHeadSHA != commitB {
		t.Fatalf("BaselinePassedHeadSHA = %q, want committed passing head B %q", findings.BaselinePassedHeadSHA, commitB)
	}
	// Live-validation attestation stays strict: because TestedHeadSHA is A
	// rather than B, live_validation must be omitted for head B.
	if lv := attestedLiveValidation(steps, map[string][]*db.StepRound{steps[0].ID: rounds}, commitB); lv != nil {
		t.Fatalf("attestedLiveValidation(B) = %+v, want nil because scenarios ran at A", lv)
	}

	var foundRepairedNote bool
	for _, item := range findings.Items {
		if strings.Contains(item.Description, "unit test failed on missing fixture") {
			foundRepairedNote = true
			if item.Severity != types.FindingSeverityInfo || item.Action != types.ActionNoOp || !item.RepairedInTurn {
				t.Fatalf("repaired finding = %+v, want info/no-op with RepairedInTurn=true", item)
			}
		}
		if types.FindingBlocks(item) {
			t.Fatalf("unexpected blocking finding on green round: %+v", item)
		}
	}
	if !foundRepairedNote {
		t.Fatalf("repaired finding note missing from findings: %s", *steps[0].FindingsJSON)
	}
}

// Even when round 1 still parks on an unrepaired finding (for example an
// auto-fix finding whose description says "already fixed" without setting
// repaired_in_turn, which must never be guessed from prose), round 1 records
// BaselinePassedHeadSHA == B beside TestedHeadSHA == A. When round 2's fix
// agent changes nothing on clean commit B, reusablePassingTestBaseline reuses
// round 1's passing run on B and never repeats the configured test command.
func TestTestStep_ReusableBaselineAfterEvidenceCommitRerun(t *testing.T) {
	t.Parallel()
	dir, baseSHA, commitA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", commitA)

	testCmd, headsRun := portableHeadLoggingFileCheckCommand(t, "fixed.txt")
	var mu sync.Mutex
	var calls int
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			mu.Lock()
			calls++
			call := calls
			mu.Unlock()
			switch call {
			case 1:
				// Round 1 evidence turn: repairs fixed.txt, but omits
				// repaired_in_turn despite wording in the description. Must
				// NOT guess from description prose, so round 1 parks.
				if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("repaired\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{
					"summary": "repaired test",
					"findings": [{
						"severity": "error",
						"action": "auto-fix",
						"description": "already fixed and committed in this turn"
					}],
					"tested": ["targeted check"],
					"testing_summary": "fixed test",
					"artifacts": [],
					"scenarios": [{"name": "core behavior", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
					"verdict": "go"
				}`)}, nil
			case 2:
				// Round 2 fix turn: sees fix already committed on B, makes no changes.
				return &agent.Result{Output: json.RawMessage(`{"summary":"fix already committed on HEAD"}`)}, nil
			default:
				// Round 2 evidence turn: clean pass on B.
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			}
		},
	}

	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})
	sctx.Config.AutoFix.Test = 2

	exec := pipeline.NewExecutor(sctx.DB, paths.WithRoot(t.TempDir()), sctx.Config, ag, []pipeline.Step{&TestStep{}}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.Execute(ctx, sctx.Run, sctx.Repo, dir); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %s, want %s", run.Status, types.RunCompleted)
	}
	commitB := run.HeadSHA
	if commitB == commitA {
		t.Fatal("expected HEAD to advance from A to B")
	}

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("agent ran %d times, want 3 (round 1 evidence, round 2 no-op fix, round 2 evidence)", gotCalls)
	}

	// Exactly two executions of commands.test: fail on A, pass on B. Never
	// repeated on B in round 2.
	gotHeads := headsRun()
	if len(gotHeads) != 2 || gotHeads[0] != commitA || gotHeads[1] != commitB {
		t.Fatalf("configured test command ran on heads %q, want [%s, %s] (no repeat on B)", gotHeads, commitA, commitB)
	}
}

// Legacy round records without BaselinePassedHeadSHA behave as before: a
// record carrying the evidence-commit rerun note still does NOT skip because
// its TestedHeadSHA names the pre-commit head where the command failed.
func TestTestStep_LegacyRecordWithoutBaselinePassedHeadBehavesAsToday(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	testCmd, runs := portableCountingCommand(t, 0)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(`{"summary":"no changes"}`)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.Test.SkipLiveEvidence = true

	seedStepRound(t, sctx, 1, "initial", types.Findings{
		Summary:       "passed on rerun",
		Tested:        []string{testCmd},
		TestedHeadSHA: headSHA,
		// BaselinePassedHeadSHA intentionally empty (legacy record).
		Items: []types.Finding{{
			Severity:    types.FindingSeverityInfo,
			Action:      types.ActionNoOp,
			Description: "configured test command failed (exit code 1) " + evidenceCommitBaselineRerunNoteSuffix,
		}},
	})
	sctx.Fixing = true
	sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","action":"auto-fix","description":"still open"}]}`

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 1 {
		t.Fatalf("configured test command ran %d times, want 1 for legacy record with rerun note", runs())
	}
	if outcome.NeedsApproval || outcome.ExitCode != 0 {
		t.Fatalf("outcome = %+v, want pass after running suite", outcome)
	}
}

// When the evidence agent commits B and claims repaired_in_turn=true, but the
// full configured command is still red on B, the finding MUST keep blocking.
func TestTestStep_RepairedInTurnBlocksWhenSuiteStillRedOnCommittedHead(t *testing.T) {
	t.Parallel()
	dir, baseSHA, commitA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", commitA)

	testCmd, headsRun := portableHeadLoggingFileCheckCommand(t, "never_created.txt")
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			if err := os.WriteFile(filepath.Join(dir, "attempt.txt"), []byte("incomplete fix\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(`{
				"summary": "attempted repair",
				"findings": [{
					"severity": "error",
					"action": "auto-fix",
					"repaired_in_turn": true,
					"description": "claimed repair but suite still fails"
				}],
				"tested": ["targeted check"],
				"testing_summary": "attempted fix",
				"artifacts": [],
				"scenarios": [{"name": "core behavior", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
				"verdict": "go"
			}`)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.NeedsApproval || outcome.ExitCode == 0 {
		t.Fatalf("outcome = %+v, want blocking failure when suite stays red on B", outcome)
	}
	commitB := sctx.Run.HeadSHA
	if commitB == commitA {
		t.Fatal("expected HEAD to advance to B")
	}
	gotHeads := headsRun()
	if len(gotHeads) != 2 || gotHeads[0] != commitA || gotHeads[1] != commitB {
		t.Fatalf("configured test command ran on heads %q, want [%s, %s]", gotHeads, commitA, commitB)
	}

	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	if findings.BaselinePassedHeadSHA != "" {
		t.Fatalf("BaselinePassedHeadSHA = %q, want empty when suite failed on B", findings.BaselinePassedHeadSHA)
	}
	var found bool
	for _, item := range findings.Items {
		if strings.Contains(item.Description, "claimed repair but suite still fails") {
			found = true
			if item.Severity != types.FindingSeverityError || item.Action != types.ActionAutoFix || item.RepairedInTurn {
				t.Fatalf("unverified finding = %+v, want blocking error/auto-fix with RepairedInTurn=false", item)
			}
		}
	}
	if !found {
		t.Fatalf("claimed finding missing from outcome: %s", outcome.Findings)
	}
}

// Claiming repaired_in_turn=true without a real repair commit verified by the
// full configured test command on that commit MUST block.
func TestTestStep_RepairedInTurnBlocksWithoutVerifiedCommit(t *testing.T) {
	t.Parallel()

	t.Run("baseline passed on A but nothing was committed", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)

		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				return &agent.Result{Output: json.RawMessage(`{
					"summary": "claimed fix with no commit",
					"findings": [{
						"severity": "error",
						"action": "auto-fix",
						"repaired_in_turn": true,
						"description": "claimed repair with no worktree change"
					}],
					"tested": ["check"],
					"testing_summary": "checked",
					"artifacts": [],
					"scenarios": [{"name": "core", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
					"verdict": "go"
				}`)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: "exit 0"})
		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if !outcome.NeedsApproval {
			t.Fatalf("expected finding to block when nothing was committed: %s", outcome.Findings)
		}
		findings, err := types.ParseFindingsJSON(outcome.Findings)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings.Items) != 1 || findings.Items[0].Action != types.ActionAutoFix || findings.Items[0].Severity != types.FindingSeverityError || findings.Items[0].RepairedInTurn {
			t.Fatalf("finding = %+v, want blocking error/auto-fix with RepairedInTurn=false", findings.Items)
		}
	})

	t.Run("baseline failed on A and nothing was committed", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)

		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				return &agent.Result{Output: json.RawMessage(`{
					"summary": "claimed fix with no commit",
					"findings": [{
						"severity": "warning",
						"action": "auto-fix",
						"repaired_in_turn": true,
						"description": "claimed repair while failing with no commit"
					}],
					"tested": ["check"],
					"testing_summary": "checked",
					"artifacts": [],
					"scenarios": [{"name": "core", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
					"verdict": "go"
				}`)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: "exit 1"})
		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if !outcome.NeedsApproval || outcome.ExitCode != 1 {
			t.Fatalf("outcome = %+v, want blocking failure", outcome)
		}
		findings, err := types.ParseFindingsJSON(outcome.Findings)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, item := range findings.Items {
			if strings.Contains(item.Description, "claimed repair while failing with no commit") {
				found = true
				if item.Action != types.ActionAutoFix || item.Severity != types.FindingSeverityWarning || item.RepairedInTurn {
					t.Fatalf("finding = %+v, want blocking warning/auto-fix with RepairedInTurn=false", item)
				}
			}
		}
		if !found {
			t.Fatalf("expected finding in outcome: %s", outcome.Findings)
		}
	})

	t.Run("baseline passed on A then evidence turn committed B without rerunning suite on B", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)

		testCmd, runs := portableCountingCommand(t, 0)
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("edit\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{
					"summary": "edited after passing baseline",
					"findings": [{
						"severity": "error",
						"action": "auto-fix",
						"repaired_in_turn": true,
						"description": "repaired live issue after passing baseline"
					}],
					"tested": ["check"],
					"testing_summary": "checked",
					"artifacts": [],
					"scenarios": [{"name": "core", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
					"verdict": "go"
				}`)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})
		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if runs() != 1 {
			t.Fatalf("configured command ran %d times, want 1 (only on A)", runs())
		}
		if sctx.Run.HeadSHA == commitA {
			t.Fatal("expected evidence turn edit to commit B")
		}
		if !outcome.NeedsApproval {
			t.Fatalf("finding must block because full suite never ran on commit B: %s", outcome.Findings)
		}
		findings, err := types.ParseFindingsJSON(outcome.Findings)
		if err != nil {
			t.Fatal(err)
		}
		if findings.BaselinePassedHeadSHA != commitA {
			t.Fatalf("BaselinePassedHeadSHA = %q, want commit A %q", findings.BaselinePassedHeadSHA, commitA)
		}
		if len(findings.Items) != 1 || findings.Items[0].Action != types.ActionAutoFix || findings.Items[0].RepairedInTurn {
			t.Fatalf("finding = %+v, want blocking auto-fix with RepairedInTurn=false", findings.Items)
		}
	})

	t.Run("empty commit made by agent does not satisfy repair commit requirement", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)

		marker := filepath.Join(t.TempDir(), "ran.flag")
		var testCmd string
		if runtime.GOOS == "windows" {
			testCmd = fmt.Sprintf(`if exist "%s" (exit /b 0) else (echo ran> "%s" && exit /b 1)`, marker, marker)
		} else {
			testCmd = fmt.Sprintf(`if [ -f %q ]; then exit 0; else printf ran > %q && exit 1; fi`, marker, marker)
		}
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				gitCmd(t, dir, "commit", "--allow-empty", "-m", "empty repair")
				return &agent.Result{Output: json.RawMessage(`{
					"summary": "empty commit claim",
					"findings": [{
						"severity": "error",
						"action": "auto-fix",
						"repaired_in_turn": true,
						"description": "claimed repair with empty commit"
					}],
					"tested": ["check"],
					"testing_summary": "checked",
					"artifacts": [],
					"scenarios": [{"name": "core", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
					"verdict": "go"
				}`)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})
		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		if !outcome.NeedsApproval {
			t.Fatalf("empty commit must not soften repaired_in_turn finding: %s", outcome.Findings)
		}
		findings, err := types.ParseFindingsJSON(outcome.Findings)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, item := range findings.Items {
			if strings.Contains(item.Description, "claimed repair with empty commit") {
				found = true
				if item.Severity != types.FindingSeverityError || item.Action != types.ActionAutoFix || item.RepairedInTurn {
					t.Fatalf("finding = %+v, want blocking error/auto-fix with RepairedInTurn=false", item)
				}
			}
		}
		if !found {
			t.Fatalf("expected finding in outcome: %s", outcome.Findings)
		}
	})
}

// After a passing rerun on commit B (TestedHeadSHA=A, BaselinePassedHeadSHA=B),
// moving to a new commit C or having a dirty working tree on B MUST still run
// the configured test command.
func TestTestStep_BaselinePassedHeadDoesNotSkipWhenCommitMovedOrTreeDirty(t *testing.T) {
	t.Parallel()

	t.Run("commit moved after B", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)
		if err := os.WriteFile(filepath.Join(dir, "repair.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitCmd(t, dir, "add", "repair.txt")
		gitCmd(t, dir, "commit", "-m", "commit B")
		commitB := strings.TrimSpace(gitCmd(t, dir, "rev-parse", "HEAD"))

		testCmd, headsRun := portableHeadLoggingFileCheckCommand(t, "repair.txt")
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				// Fix agent advances HEAD from B to C.
				if err := os.WriteFile(filepath.Join(dir, "more.txt"), []byte("c\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{"summary":"commit C"}`)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitB, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:               "passed on B",
			Tested:                []string{testCmd},
			TestedHeadSHA:         commitA,
			BaselinePassedHeadSHA: commitB,
			Items: []types.Finding{{
				Severity:    types.FindingSeverityInfo,
				Action:      types.ActionNoOp,
				Description: "configured test command failed (exit code 1) " + evidenceCommitBaselineRerunNoteSuffix,
			}},
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","action":"auto-fix","description":"follow-up"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		commitC := sctx.Run.HeadSHA
		if commitC == commitB {
			t.Fatal("expected HEAD to move from B to C")
		}
		gotHeads := headsRun()
		if len(gotHeads) != 1 || gotHeads[0] != commitC {
			t.Fatalf("configured test command ran on heads %q, want [%s]", gotHeads, commitC)
		}
		if outcome.NeedsApproval || outcome.ExitCode != 0 {
			t.Fatalf("outcome = %+v, want green pass on C", outcome)
		}
	})

	t.Run("dirty working tree on B", func(t *testing.T) {
		t.Parallel()
		dir, baseSHA, commitA := setupGitRepo(t)
		gitCmd(t, dir, "checkout", "--detach", commitA)
		if err := os.WriteFile(filepath.Join(dir, "repair.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitCmd(t, dir, "add", "repair.txt")
		gitCmd(t, dir, "commit", "-m", "commit B")
		commitB := strings.TrimSpace(gitCmd(t, dir, "rev-parse", "HEAD"))

		// Leave uncommitted file on B and use validation-only fix path.
		if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		testCmd, headsRun := portableHeadLoggingFileCheckCommand(t, "repair.txt")
		ag := &mockAgent{
			name: "test",
			runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
				return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
			},
		}
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitB, config.Commands{Test: testCmd})
		sctx.Config.Test.SkipLiveEvidence = true
		seedStepRound(t, sctx, 1, "initial", types.Findings{
			Summary:               "passed on B",
			Tested:                []string{testCmd},
			TestedHeadSHA:         commitA,
			BaselinePassedHeadSHA: commitB,
			Items: []types.Finding{{
				Severity:    types.FindingSeverityInfo,
				Action:      types.ActionNoOp,
				Description: "configured test command failed (exit code 1) " + evidenceCommitBaselineRerunNoteSuffix,
			}},
		})
		sctx.Fixing = true
		sctx.PreviousFindings = `{"findings":[{"id":"test-agent-timeout","severity":"warning","action":"ask-user","description":"budget cut"}]}`

		outcome, err := (&TestStep{}).Execute(sctx)
		if err != nil {
			t.Fatal(err)
		}
		gotHeads := headsRun()
		if len(gotHeads) != 1 || gotHeads[0] != commitB {
			t.Fatalf("configured test command ran on heads %q, want [%s] on dirty tree", gotHeads, commitB)
		}
		if outcome.NeedsApproval || outcome.ExitCode != 0 {
			t.Fatalf("outcome = %+v, want pass after running suite on dirty tree", outcome)
		}
	})
}

// An ask-user finding is NEVER turned into a no-op note by repaired_in_turn,
// whether it sits beside a repaired auto-fix finding or carries
// repaired_in_turn=true itself.
func TestTestStep_AskUserNeverSoftenedByRepairedInTurn(t *testing.T) {
	t.Parallel()
	const (
		repairedDesc = "repaired test failure in this turn"
		askBeside    = "should this edge case return an error or fall back"
		askSelfFlag  = "product policy question mislabelled as repaired"
	)

	for _, tc := range []struct {
		name           string
		findingsJSON   string
		wantAskDesc    string
		wantRepairedOk bool
	}{
		{
			name: "ask-user beside a repaired finding still asks",
			findingsJSON: `[
				{"severity":"error","action":"auto-fix","repaired_in_turn":true,"description":"` + repairedDesc + `"},
				{"severity":"warning","action":"ask-user","description":"` + askBeside + `"}
			]`,
			wantAskDesc:    askBeside,
			wantRepairedOk: true,
		},
		{
			name: "ask-user itself marked repaired_in_turn still asks",
			findingsJSON: `[
				{"severity":"warning","action":"ask-user","repaired_in_turn":true,"description":"` + askSelfFlag + `"}
			]`,
			wantAskDesc:    askSelfFlag,
			wantRepairedOk: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, commitA := setupGitRepo(t)
			gitCmd(t, dir, "checkout", "--detach", commitA)

			testCmd, _ := portableHeadLoggingFileCheckCommand(t, "fixed.txt")
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("repaired\n"), 0o644); err != nil {
						return nil, err
					}
					return &agent.Result{Output: json.RawMessage(`{
						"summary": "repaired test with open question",
						"findings": ` + tc.findingsJSON + `,
						"tested": ["targeted check"],
						"testing_summary": "repaired test, one question remains",
						"artifacts": [],
						"scenarios": [{"name": "core behavior", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
						"verdict": "go"
					}`)}, nil
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, commitA, config.Commands{Test: testCmd})
			outcome, err := (&TestStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if !outcome.NeedsApproval || outcome.ExitCode != 0 {
				t.Fatalf("outcome = %+v, want parked gate with exit 0", outcome)
			}
			findings, err := types.ParseFindingsJSON(outcome.Findings)
			if err != nil {
				t.Fatal(err)
			}
			if findings.BaselinePassedHeadSHA != sctx.Run.HeadSHA {
				t.Fatalf("BaselinePassedHeadSHA = %q, want %q", findings.BaselinePassedHeadSHA, sctx.Run.HeadSHA)
			}
			var sawAsk, sawRepaired bool
			for _, item := range findings.Items {
				if item.Description == tc.wantAskDesc {
					sawAsk = true
					if item.Action != types.ActionAskUser || item.Severity != types.FindingSeverityWarning || item.RepairedInTurn {
						t.Fatalf("ask-user finding = %+v, want warning/ask-user with RepairedInTurn=false", item)
					}
				}
				if item.Description == repairedDesc {
					sawRepaired = true
					if item.Severity != types.FindingSeverityInfo || item.Action != types.ActionNoOp || !item.RepairedInTurn {
						t.Fatalf("repaired finding = %+v, want info/no-op with RepairedInTurn=true", item)
					}
				}
			}
			if !sawAsk {
				t.Fatalf("ask-user finding %q missing from %s", tc.wantAskDesc, outcome.Findings)
			}
			if tc.wantRepairedOk && !sawRepaired {
				t.Fatalf("repaired finding %q missing from %s", repairedDesc, outcome.Findings)
			}
		})
	}
}

// Agent output must never be able to spoof BaselinePassedHeadSHA.
func TestTestStep_AgentCannotSpoofBaselinePassedHeadSHA(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(`{
				"findings": [],
				"summary": "ok",
				"tested": ["check"],
				"testing_summary": "checked",
				"artifacts": [],
				"scenarios": [{"name": "core", "result": "pass", "live": true, "evidence": "ok", "reason": ""}],
				"verdict": "go",
				"baseline_passed_head_sha": "` + headSHA + `"
			}`)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: "exit 1"})
	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	if findings.BaselinePassedHeadSHA != "" {
		t.Fatalf("BaselinePassedHeadSHA = %q, want empty when agent tried to spoof it on a failing run", findings.BaselinePassedHeadSHA)
	}
}

// Verify the schema and evidence prompt expose the single new field.
func TestTestStep_EvidenceSchemaAndPromptExposeRepairedInTurn(t *testing.T) {
	t.Parallel()
	var parsed struct {
		Properties struct {
			Findings struct {
				Items struct {
					Properties map[string]struct {
						Type string `json:"type"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"findings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(testFindingsSchema, &parsed); err != nil {
		t.Fatal(err)
	}
	field, ok := parsed.Properties.Findings.Items.Properties["repaired_in_turn"]
	if !ok || field.Type != "boolean" {
		t.Fatalf("testFindingsSchema repaired_in_turn = %+v (ok=%t), want boolean property", field, ok)
	}

	dir, baseSHA, headSHA := setupGitRepo(t)
	var prompt string
	ag := &mockAgent{
		name: "test",
		runFn: func(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
			prompt = opts.Prompt
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: "exit 0"})
	if _, err := (&TestStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, `"repaired_in_turn": true`) {
		t.Fatalf("evidence prompt does not mention repaired_in_turn")
	}
}
