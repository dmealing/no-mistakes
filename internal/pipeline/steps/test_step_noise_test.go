package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// countingTestCommand returns a configured test command that records each
// run in a counter file outside the worktree, prints "attempt-N", and exits
// with exitFor(N) - so a test can tell a fresh re-run from stale output.
func countingTestCommand(t *testing.T, exits ...int) (string, func() int) {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "count")
	var cases strings.Builder
	for i, code := range exits {
		fmt.Fprintf(&cases, "%d) code=%d ;; ", i+1, code)
	}
	last := exits[len(exits)-1]
	cmd := fmt.Sprintf(`n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q; echo attempt-$n; case $n in %s*) code=%d ;; esac; exit $code`, counter, counter, cases.String(), last)
	read := func() int {
		raw, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		var n int
		fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &n)
		return n
	}
	return cmd, read
}

func testCommandFindings(t *testing.T, raw string) []types.Finding {
	t.Helper()
	findings, err := types.ParseFindingsJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var out []types.Finding
	for _, item := range findings.Items {
		if item.Category == types.FindingCategoryTestCommand {
			out = append(out, item)
		}
	}
	return out
}

func hasDescription(t *testing.T, raw, substr string) bool {
	t.Helper()
	findings, err := types.ParseFindingsJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range findings.Items {
		if strings.Contains(item.Description, substr) {
			return true
		}
	}
	return false
}

// The evidence turn repairs the failing suite and its change is committed:
// the configured command is re-run on the committed head, and its green
// result replaces the stale pre-repair failure instead of parking on it.
func TestTestStep_ReverifiesConfiguredCommandAfterEvidenceCommit(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			if err := os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("ok\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: "test -f fixed.txt"})

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.ExitCode != 0 || outcome.NeedsApproval {
		t.Fatalf("outcome = exit %d, needs approval %t, want a passing step; findings = %s", outcome.ExitCode, outcome.NeedsApproval, outcome.Findings)
	}
	if got := testCommandFindings(t, outcome.Findings); len(got) != 0 {
		t.Fatalf("stale test-command finding kept after a green re-run: %+v", got)
	}
	if !hasDescription(t, outcome.Findings, "passed when re-run on the committed head") {
		t.Fatalf("the cleared baseline failure must be recorded as a note: %s", outcome.Findings)
	}
	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	// The scenarios ran before the edit, so the tested head stays the one
	// they ran against; the re-run proves the suite, not the live evidence.
	if findings.TestedHeadSHA != headSHA {
		t.Fatalf("tested head = %s, want the pre-edit head %s", findings.TestedHeadSHA, headSHA)
	}
}

// A re-run that still fails replaces the stale baseline with the fresh
// failure, once, and keeps the non-zero exit code.
func TestTestStep_ReverifiesConfiguredCommandStillFailingKeepsExitCode(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	cmd, runs := countingTestCommand(t, 1, 2)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			if err := os.WriteFile(filepath.Join(dir, "attempt.txt"), []byte("tried\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: cmd})

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 2 {
		t.Fatalf("configured command ran %d times, want 2 (baseline and re-run)", runs())
	}
	if outcome.ExitCode != 2 || !outcome.NeedsApproval {
		t.Fatalf("outcome = exit %d, needs approval %t, want the re-run's failure (exit 2) to park", outcome.ExitCode, outcome.NeedsApproval)
	}
	got := testCommandFindings(t, outcome.Findings)
	if len(got) != 1 || got[0].Action != types.ActionAutoFix {
		t.Fatalf("want exactly one auto-fix test-command finding, got %+v", got)
	}
	findings, _ := types.ParseFindingsJSON(outcome.Findings)
	if !strings.Contains(findings.Summary, "attempt-2") || strings.Contains(findings.Summary, "attempt-1") {
		t.Fatalf("summary must carry the fresh re-run output, not the stale baseline: %q", findings.Summary)
	}
}

// With no evidence-turn commit the baseline describes the head the gate
// publishes, so it is not re-run.
func TestTestStep_FailingBaselineWithoutACommitIsNotRerun(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	cmd, runs := countingTestCommand(t, 1)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: cmd})

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if runs() != 1 {
		t.Fatalf("configured command ran %d times, want 1", runs())
	}
	if outcome.ExitCode != 1 || !outcome.NeedsApproval {
		t.Fatalf("outcome = exit %d, needs approval %t, want the failure to park", outcome.ExitCode, outcome.NeedsApproval)
	}
	if got := testCommandFindings(t, outcome.Findings); len(got) != 1 || got[0].Action != types.ActionAutoFix {
		t.Fatalf("a failing configured command must be one auto-fix finding so auto_fix.test can repair it, got %+v", got)
	}
}

// test.retry_on_failure retries once on the unchanged head, and only for an
// infrastructure or signal exit code; an ordinary failure is a result.
func TestTestStep_RetryOnFailureOnlyForInfrastructureExitCodes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		retry    int
		exits    []int
		wantRuns int
		wantExit int
		wantNote bool
	}{
		{"SIGKILL then pass recovers", 1, []int{137, 0}, 2, 0, true},
		{"timeout then pass recovers", 1, []int{124, 0}, 2, 0, true},
		{"SIGTERM twice stays red", 1, []int{143, 143}, 2, 143, false},
		{"ordinary failure is never retried", 1, []int{1, 0}, 1, 1, false},
		{"retry off by default", 0, []int{137, 0}, 1, 137, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			gitCmd(t, dir, "checkout", "--detach", headSHA)
			cmd, runs := countingTestCommand(t, tc.exits...)
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: cmd})
			sctx.Config.Test.RetryOnFailure = tc.retry

			outcome, err := (&TestStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if runs() != tc.wantRuns {
				t.Fatalf("configured command ran %d times, want %d", runs(), tc.wantRuns)
			}
			if outcome.ExitCode != tc.wantExit {
				t.Fatalf("exit code = %d, want %d; findings = %s", outcome.ExitCode, tc.wantExit, outcome.Findings)
			}
			if outcome.NeedsApproval != (tc.wantExit != 0) {
				t.Fatalf("needs approval = %t, want %t", outcome.NeedsApproval, tc.wantExit != 0)
			}
			if got := hasDescription(t, outcome.Findings, "passed when retried once on the unchanged head"); got != tc.wantNote {
				t.Fatalf("retry note present = %t, want %t: %s", got, tc.wantNote, outcome.Findings)
			}
		})
	}
}

const inconclusiveFindingsJSON = `{"findings":[],"summary":"","tested":["read the diff"],"testing_summary":"the suite passed; the live surface needs paid spend","artifacts":[],
	"scenarios":[{"name":"user asks the assistant a question","result":"untested","live":false,"evidence":"","reason":"needs a paid model call the workspace cannot make"}],
	"verdict":"inconclusive"}`

// test.inconclusive_policy: warn completes an inconclusive verdict as a note
// only when the configured suite passed and nothing else is wrong; the
// default, park, and every other case keep parking.
func TestTestStep_InconclusivePolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		policy       string
		testCmd      string
		wantApproval bool
	}{
		{"warn with a passing suite completes", config.TestInconclusiveWarn, "exit 0", false},
		{"park is the default", "", "exit 0", true},
		{"explicit park parks", config.TestInconclusivePark, "exit 0", true},
		{"warn with a failing suite parks", config.TestInconclusiveWarn, "exit 1", true},
		{"warn without a configured suite parks", config.TestInconclusiveWarn, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			gitCmd(t, dir, "checkout", "--detach", headSHA)
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					return &agent.Result{Output: json.RawMessage(inconclusiveFindingsJSON)}, nil
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: tc.testCmd})
			sctx.Config.Test.InconclusivePolicy = tc.policy

			outcome, err := (&TestStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if outcome.NeedsApproval != tc.wantApproval {
				t.Fatalf("needs approval = %t, want %t; findings = %s", outcome.NeedsApproval, tc.wantApproval, outcome.Findings)
			}
			findings, err := types.ParseFindingsJSON(outcome.Findings)
			if err != nil {
				t.Fatal(err)
			}
			if findings.Verdict != types.TestVerdictInconclusive {
				t.Fatalf("verdict = %q, want it kept as inconclusive for the PR and attestation", findings.Verdict)
			}
			found := false
			for _, item := range findings.Items {
				if item.Category != types.FindingCategoryTestVerdict {
					continue
				}
				found = true
				wantNote := !tc.wantApproval
				if isNote := item.Severity == types.FindingSeverityInfo && item.Action == types.ActionNoOp; isNote != wantNote {
					t.Fatalf("verdict finding = %+v, want note=%t", item, wantNote)
				}
			}
			if !found {
				t.Fatalf("the inconclusive verdict must always be recorded: %s", outcome.Findings)
			}
		})
	}
}

// The evidence prompt forbids the three structural noise sources the fleet
// review found: untested-restating findings, already-fixed findings, and a
// pre-fix reproduction recorded as a failed scenario.
func TestTestStep_EvidencePromptForbidsStructuralNoise(t *testing.T) {
	t.Parallel()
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
	for _, want := range []string{
		"Never add a finding that only restates that scenarios were untested",
		"Never report a finding for a problem you already fixed and verified in this turn",
		"never record such a pre-fix reproduction as a \"fail\" scenario",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("evidence prompt is missing %q", want)
		}
	}
}

// A configured linter failure is objective, so auto_fix.lint can repair it.
func TestLintStep_CommandFailureFindingIsAutoFixable(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{Lint: "exit 2"})
	outcome, err := (&LintStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.NeedsApproval || !outcome.AutoFixable || outcome.ExitCode != 2 {
		t.Fatalf("outcome = %+v, want a parked, auto-fixable failure", outcome)
	}
	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings.Items) != 1 || len(types.AutoFixableFindings(findings).Items) != 1 {
		t.Fatalf("linter failure must be one auto-fix finding, got %s", outcome.Findings)
	}
}

// Document parks only on a blocking finding: an informational note or a
// no-op warning stays on the step without parking, and an error always parks.
func TestDocumentStep_NoOpFindingsDoNotPark(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		output       string
		wantApproval bool
	}{
		{"info no-op", `{"findings":[{"severity":"info","description":"README already covers this","action":"no-op"}],"summary":"nothing to change"}`, false},
		{"warning no-op", `{"findings":[{"severity":"warning","description":"consider a follow-up","action":"no-op"}],"summary":"nothing to change"}`, false},
		{"error no-op still parks", `{"findings":[{"severity":"error","description":"docs contradict the code","action":"no-op"}],"summary":"conflict"}`, true},
		{"warning ask-user parks", `{"findings":[{"severity":"warning","description":"needs a decision","action":"ask-user"}],"summary":"conflict"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, baseSHA, headSHA := setupGitRepo(t)
			ag := &mockAgent{
				name: "test",
				runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
					return &agent.Result{Output: json.RawMessage(tc.output)}, nil
				},
			}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
			outcome, err := (&DocumentStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if outcome.NeedsApproval != tc.wantApproval {
				t.Fatalf("needs approval = %t, want %t; findings = %s", outcome.NeedsApproval, tc.wantApproval, outcome.Findings)
			}
			findings, _ := types.ParseFindingsJSON(outcome.Findings)
			if len(findings.Items) != 1 {
				t.Fatalf("the finding must stay recorded on the step: %s", outcome.Findings)
			}
		})
	}
}

// A blocking finding carried from an earlier round counts as "something else
// blocks", so warn must not turn the inconclusive verdict into a note.
func TestTestStep_InconclusiveWarnKeepsVerdictBlockingWithCarriedFinding(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)
	ag := &mockAgent{
		name: "test",
		runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
			return &agent.Result{Output: json.RawMessage(inconclusiveFindingsJSON)}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: "exit 0"})
	sctx.Config.Test.InconclusivePolicy = config.TestInconclusiveWarn
	sctx.Fixing = true
	sctx.AutoFixRound = true
	sctx.PreviousFindings = `{"findings":[{"id":"test-2","severity":"error","action":"auto-fix","description":"broken"}],"summary":"broken"}`
	sctx.DeferredFindings = `{"findings":[{"id":"test-3","severity":"warning","action":"ask-user","description":"confirm this check should exist"}],"summary":"broken"}`

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := types.ParseFindingsJSON(outcome.Findings)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range findings.Items {
		if item.Category != types.FindingCategoryTestVerdict {
			continue
		}
		if item.Severity != types.FindingSeverityWarning || item.Action != types.ActionAskUser {
			t.Fatalf("verdict finding = %+v, want a blocking ask-user warning", item)
		}
		return
	}
	t.Fatalf("the inconclusive verdict must be recorded: %s", outcome.Findings)
}
