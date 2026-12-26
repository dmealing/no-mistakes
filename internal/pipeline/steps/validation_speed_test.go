package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// Tightening review-fix to a quick check must never weaken or skip the
// dedicated Test step that follows it: after a review fix commits changes, the
// subsequent Test step still executes the full commands.test suite on the
// committed head with NO_MISTAKES_GATE=1.
func TestReviewFixFollowedByTestStepRunsFullTestCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test script uses POSIX sh")
	}
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	logPath := filepath.Join(t.TempDir(), "executed-tests.log")
	testScript := fmt.Sprintf(
		`printf "gate=%%s head=%%s suite=unit-a,unit-b,integration-c\n" "$NO_MISTAKES_GATE" "$(git rev-parse HEAD)" >> %q && test -f review-fixed.txt`,
		logPath,
	)

	reviewCalls := 0
	reviewAg := &mockAgent{
		name: "claude",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			reviewCalls++
			if reviewCalls == 1 {
				if err := os.WriteFile(filepath.Join(dir, "review-fixed.txt"), []byte("fixed by review\n"), 0o644); err != nil {
					return nil, err
				}
				return &agent.Result{Output: json.RawMessage(`{"summary":"apply review fix"}`)}, nil
			}
			findings := Findings{
				Items:         []Finding{},
				Summary:       "all clear",
				RiskLevel:     "low",
				RiskRationale: "all clear",
				RiskScope:     types.FindingsRiskScopeSourceOrExternal,
				ReviewedPaths: fullReviewCoverage(t, dir, baseSHA),
			}
			j, _ := json.Marshal(findings)
			return &agent.Result{Output: j}, nil
		},
	}

	sctx := newTestContextWithDBRecords(t, reviewAg, dir, baseSHA, headSHA, config.Commands{Test: testScript})
	sctx.Config.Test.SkipLiveEvidence = true
	sctx.Fixing = true
	sctx.PreviousFindings = `{"findings":[{"id":"review-1","severity":"error","file":"main.go","description":"fix bug","action":"auto-fix"}],"summary":"1 issue"}`

	reviewOutcome, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("ReviewStep.Execute: %v", err)
	}
	if reviewOutcome.NeedsApproval {
		t.Fatalf("expected clean rereview after fix, got NeedsApproval=true: %s", reviewOutcome.Findings)
	}
	fixedHead := sctx.Run.HeadSHA
	if fixedHead == headSHA {
		t.Fatalf("expected review fix to advance head past %s", headSHA)
	}

	// Now run the Test step against the review-fixed head.
	sctx.Fixing = false
	sctx.PreviousFindings = ""
	testOutcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("TestStep.Execute: %v", err)
	}
	if testOutcome.NeedsApproval || testOutcome.ExitCode != 0 {
		t.Fatalf("TestStep outcome = %+v, want passing", testOutcome)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read test execution log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected commands.test to run once after review fix, ran %d times:\n%s", len(lines), string(logBytes))
	}
	wantLine := fmt.Sprintf("gate=1 head=%s suite=unit-a,unit-b,integration-c", fixedHead)
	if lines[0] != wantLine {
		t.Fatalf("commands.test log = %q, want %q", lines[0], wantLine)
	}
}

// When commands.test fails with an ordinary test failure (exit 1), the test
// agent is instructed to fix and verify ONLY the failing test(s) (never
// re-running the full command or spawning concurrent/background runs), runs
// with CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1, and after committing the fix
// no-mistakes reruns the full commands.test command exactly once.
func TestTestStep_OrdinaryFailureScopesAgentAndRerunsFullCommandOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test script uses POSIX sh")
	}
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	counterPath := filepath.Join(t.TempDir(), "runs.log")
	testCmd := fmt.Sprintf(
		`printf "run gate=%%s head=%%s\n" "$NO_MISTAKES_GATE" "$(git rev-parse HEAD)" >> %q; test -f fixed.marker`,
		counterPath,
	)

	ag := &mockAgent{
		name: "claude",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			if err := os.WriteFile(filepath.Join(dir, "fixed.marker"), []byte("fixed\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(passingScenarioFindingsJSON)}, nil
		},
	}

	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.CIMode = config.CIModeLocal
	sctx.Config.Test.SkipLiveEvidence = true

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("TestStep.Execute: %v", err)
	}
	if outcome.NeedsApproval || outcome.ExitCode != 0 {
		t.Fatalf("outcome = %+v, want green step after single full rerun", outcome)
	}
	if len(ag.calls) != 1 {
		t.Fatalf("agent calls = %d, want 1", len(ag.calls))
	}

	call := ag.calls[0]
	for _, want := range []string{
		"failed with an ordinary test failure",
		"verify ONLY the specific failing test(s)",
		"at most 2 minutes",
		"Do NOT run `" + testCmd + "`, the full repository test script, or the complete repository test suite, and do NOT spawn concurrent or background test runs.",
		"Stop and hand back as soon as the targeted failing test passes: no-mistakes will commit your fix and re-run `" + testCmd + "` once",
	} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("test agent prompt missing %q, got:\n%s", want, call.Prompt)
		}
	}
	if !slices.Contains(call.Env, agent.ClaudeDisableBackgroundTasksEnvVar+"=1") {
		t.Errorf("test agent env = %v, want %s=1", call.Env, agent.ClaudeDisableBackgroundTasksEnvVar)
	}

	rawLog, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("read counter log: %v", err)
	}
	runs := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(runs) != 2 {
		t.Fatalf("commands.test ran %d times, want 2 (1 initial failure + 1 full rerun after fix):\n%s", len(runs), string(rawLog))
	}
	if !strings.Contains(runs[0], "gate=1 head="+headSHA) {
		t.Errorf("initial baseline run = %q, want gate=1 at head %s", runs[0], headSHA)
	}
	if !strings.Contains(runs[1], "gate=1 head="+sctx.Run.HeadSHA) || sctx.Run.HeadSHA == headSHA {
		t.Errorf("post-fix rerun = %q, want gate=1 at committed fix head %s (advanced from %s)", runs[1], sctx.Run.HeadSHA, headSHA)
	}
}

// In explicit test fix mode (sctx.Fixing = true) with a configured commands.test,
// the repair agent receives the targeted-only prompt and background-task guard,
// and no-mistakes runs the full commands.test once after committing the fix.
func TestTestStep_FixModeWithConfiguredTestCommandSetsBackgroundGuardAndRerunsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test script uses POSIX sh")
	}
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	gitCmd(t, dir, "checkout", "--detach", headSHA)

	counterPath := filepath.Join(t.TempDir(), "fix-runs.log")
	testCmd := fmt.Sprintf(`printf "run head=%%s\n" "$(git rev-parse HEAD)" >> %q; test -f fixed.marker`, counterPath)

	ag := &mockAgent{
		name: "claude",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			if err := os.WriteFile(filepath.Join(dir, "fixed.marker"), []byte("fixed\n"), 0o644); err != nil {
				return nil, err
			}
			return &agent.Result{Output: json.RawMessage(`{"summary":"fix failing test"}`)}, nil
		},
	}

	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Test: testCmd})
	sctx.Config.CIMode = config.CIModeLocal
	sctx.Config.Test.SkipLiveEvidence = true
	sctx.Fixing = true
	sctx.PreviousFindings = `{"findings":[{"id":"test-1","severity":"error","description":"tests failed with exit code 1","action":"auto-fix"}],"summary":"FAIL: OpenPromisesJudgePageTest"}`

	outcome, err := (&TestStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("TestStep.Execute: %v", err)
	}
	if outcome.NeedsApproval || outcome.ExitCode != 0 {
		t.Fatalf("outcome = %+v, want passing", outcome)
	}
	if len(ag.calls) != 1 {
		t.Fatalf("agent calls = %d, want 1 (fix turn only with SkipLiveEvidence=true and passing rerun)", len(ag.calls))
	}

	call := ag.calls[0]
	for _, want := range []string{
		"Verify ONLY the specific failing test(s)",
		"at most 2 minutes",
		"Do NOT run `" + testCmd + "`, the full repository test script, or concurrent/background test runs.",
		"no-mistakes will commit your fix and re-run `" + testCmd + "` once.",
	} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("test fix prompt missing %q, got:\n%s", want, call.Prompt)
		}
	}
	if !slices.Contains(call.Env, agent.ClaudeDisableBackgroundTasksEnvVar+"=1") {
		t.Errorf("test fix env = %v, want %s=1", call.Env, agent.ClaudeDisableBackgroundTasksEnvVar)
	}

	rawLog, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("read counter log: %v", err)
	}
	runs := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(runs) != 1 {
		t.Fatalf("commands.test ran %d times, want 1 post-fix rerun:\n%s", len(runs), string(rawLog))
	}
	if !strings.Contains(runs[0], "head="+sctx.Run.HeadSHA) || sctx.Run.HeadSHA == headSHA {
		t.Errorf("post-fix rerun = %q, want committed fix head %s", runs[0], sctx.Run.HeadSHA)
	}
}
