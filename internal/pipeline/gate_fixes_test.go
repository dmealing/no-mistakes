package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// parkEvents collects the findings of every gate park (awaiting_approval or
// fix_review) the executor publishes.
func parkEvents(parks chan<- string) func(ipc.Event) {
	return func(event ipc.Event) {
		if event.Type != ipc.EventStepCompleted || event.Status == nil || event.Findings == nil {
			return
		}
		if *event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview) {
			parks <- *event.Findings
		}
	}
}

// When review.max_fix_rounds and review.round_cap bind on the same round, a
// clean leftover (no error, no ask-user finding, complete coverage) completes
// with the cap's notes instead of the budget notice forcing a park; an error
// or an ask-user finding still parks with the notice.
func TestExecutor_ReviewMaxFixRoundsAutoCompletesCleanLeftovers(t *testing.T) {
	t.Run("clean leftover completes with notes", func(t *testing.T) {
		database, p, run, repo := setupTest(t)
		cfg := &config.Config{Review: config.Review{RoundCap: 2, MaxFixRounds: 1}, AutoFix: config.AutoFix{Review: 1}}
		calls := 0
		exec := NewExecutor(database, p, cfg, nil, []Step{roundCapStep(roundCapWarning, true, &calls)}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := exec.Execute(ctx, run, repo, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if calls != 2 {
			t.Fatalf("review rounds = %d, want 2", calls)
		}
		steps, err := database.GetStepsByRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if steps[0].Status != types.StepStatusCompleted || steps[0].FindingsJSON == nil {
			t.Fatalf("review should complete with its leftover recorded: %+v", steps[0])
		}
		raw := *steps[0].FindingsJSON
		if !strings.Contains(raw, types.FindingIDReviewRoundCapNotes) || HasReviewFixRoundLimit(raw) || !strings.Contains(raw, `"R1"`) {
			t.Fatalf("want the leftover kept with the cap notes and no budget notice: %s", raw)
		}
	})
	for _, tc := range []struct {
		name       string
		findings   string
		coverage   bool
		wantStatus types.StepStatus
	}{
		{"error still parks", roundCapError, true, types.StepStatusFixReview},
		{"incomplete coverage still parks", roundCapWarning, false, types.StepStatusFixReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, p, run, repo := setupTest(t)
			cfg := &config.Config{Review: config.Review{RoundCap: 2, MaxFixRounds: 1}, AutoFix: config.AutoFix{Review: 1}}
			calls := 0
			parks := make(chan string, 4)
			exec := NewExecutor(database, p, cfg, nil, []Step{roundCapStep(tc.findings, tc.coverage, &calls)}, parkEvents(parks))
			done, _ := startExecutor(t, exec, run, repo, t.TempDir())
			raw := waitReviewBudgetPark(t, parks, done)
			if !HasReviewFixRoundLimit(raw) || strings.Contains(raw, types.FindingIDReviewRoundCapNotes) {
				t.Fatalf("want a park carrying the budget notice and no cap notes: %s", raw)
			}
			if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
				t.Fatal(err)
			}
			waitExecutorDone(t, done)
		})
	}
	t.Run("ask-user parks without a fix round", func(t *testing.T) {
		database, p, run, repo := setupTest(t)
		cfg := &config.Config{Review: config.Review{RoundCap: 2, MaxFixRounds: 1}, AutoFix: config.AutoFix{Review: 1}}
		calls := 0
		parks := make(chan string, 4)
		exec := NewExecutor(database, p, cfg, nil, []Step{roundCapStep(roundCapAskUser, true, &calls)}, parkEvents(parks))
		done, _ := startExecutor(t, exec, run, repo, t.TempDir())
		raw := waitReviewBudgetPark(t, parks, done)
		if strings.Contains(raw, types.FindingIDReviewRoundCapNotes) {
			t.Fatalf("an ask-user leftover must never be noted: %s", raw)
		}
		if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
			t.Fatal(err)
		}
		waitExecutorDone(t, done)
	})
}

const mixedReviewFindings = `{"findings":[` +
	`{"id":"R1","severity":"warning","file":"main.go","description":"objective","action":"auto-fix"},` +
	`{"id":"R2","severity":"warning","file":"main.go","description":"is this wanted?","action":"ask-user"}]}`

// gate_policy: safe_auto spends one fix round on the auto-fix findings of a
// mixed gate even with auto_fix.review 0, never hands the ask-user finding to
// the fixer, and then parks once on the ask-user finding alone.
func TestExecutor_SafeAutoPolicy_FixesAutoFixOnlyAndParksOnAskUser(t *testing.T) {
	database, p, run, repo := setupTest(t)
	cfg := &config.Config{GatePolicy: config.GatePolicySafeAuto}
	calls := 0
	var fixerSaw, deferred string
	step := &adaptiveCallStep{name: types.StepReview, fn: func(sctx *StepContext) (*StepOutcome, error) {
		calls++
		findings := mixedReviewFindings
		if sctx.Fixing {
			fixerSaw, deferred = sctx.PreviousFindings, sctx.DeferredFindings
			findings = `{"findings":[{"id":"R2","severity":"warning","file":"main.go","description":"is this wanted?","action":"ask-user"}]}`
		}
		return &StepOutcome{
			NeedsApproval:          true,
			AutoFixable:            true,
			Findings:               findings,
			ReviewedPaths:          []string{"main.go"},
			ReviewablePaths:        []string{"main.go"},
			ReviewCoverageComplete: true,
		}, nil
	}}
	parks := make(chan string, 4)
	exec := NewExecutor(database, p, cfg, nil, []Step{step}, parkEvents(parks))
	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	raw := waitReviewBudgetPark(t, parks, done)
	if calls != 2 {
		t.Fatalf("review rounds before the park = %d, want 2 (review, safe_auto fix)", calls)
	}
	if !strings.Contains(fixerSaw, `"R1"`) || strings.Contains(fixerSaw, `"R2"`) {
		t.Fatalf("the fixer must receive only the auto-fix finding, got %s", fixerSaw)
	}
	if !strings.Contains(deferred, `"R2"`) {
		t.Fatalf("the ask-user finding must stay deferred, got %s", deferred)
	}
	if !strings.Contains(raw, `"R2"`) || strings.Contains(raw, types.FindingIDGatePolicyNotes) {
		t.Fatalf("the gate must park on the ask-user finding without notes: %s", raw)
	}
	if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)
}

// gate_policy: safe_auto completes a gate whose leftover is mechanical once
// its fix round is spent, recording the leftover as notes; under the default
// park policy the same gate parks for the driving worker.
func TestExecutor_SafeAutoPolicy_CompletesMechanicalLeftovers(t *testing.T) {
	t.Run("safe_auto completes with notes", func(t *testing.T) {
		database, p, run, repo := setupTest(t)
		cfg := &config.Config{GatePolicy: config.GatePolicySafeAuto}
		calls := 0
		exec := NewExecutor(database, p, cfg, nil, []Step{roundCapStep(roundCapWarning, true, &calls)}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := exec.Execute(ctx, run, repo, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if calls != 2 {
			t.Fatalf("review rounds = %d, want 2 (review, one safe_auto fix)", calls)
		}
		steps, err := database.GetStepsByRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if steps[0].Status != types.StepStatusCompleted || steps[0].FindingsJSON == nil {
			t.Fatalf("review should complete: %+v", steps[0])
		}
		raw := *steps[0].FindingsJSON
		if !strings.Contains(raw, types.FindingIDGatePolicyNotes) || !strings.Contains(raw, `"R1"`) {
			t.Fatalf("want the leftover kept with the gate_policy notes: %s", raw)
		}
	})
	t.Run("park policy parks", func(t *testing.T) {
		database, p, run, repo := setupTest(t)
		cfg := &config.Config{}
		calls := 0
		parks := make(chan string, 4)
		exec := NewExecutor(database, p, cfg, nil, []Step{roundCapStep(roundCapWarning, true, &calls)}, parkEvents(parks))
		done, _ := startExecutor(t, exec, run, repo, t.TempDir())
		raw := waitReviewBudgetPark(t, parks, done)
		if calls != 1 || strings.Contains(raw, types.FindingIDGatePolicyNotes) {
			t.Fatalf("park policy must park on round 1 without notes: calls=%d findings=%s", calls, raw)
		}
		if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
			t.Fatal(err)
		}
		waitExecutorDone(t, done)
	})
}

// Under gate_policy: safe_auto every condition that needs a person still
// parks for an explicit response: it is never fixed around or completed.
func TestExecutor_SafeAutoPolicy_NeverAutoAnswersHardParkConditions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		step     types.StepName
		findings string
		exitCode int
		coverage bool
	}{
		{"ask-user", types.StepReview, roundCapAskUser, 0, true},
		{"review question", types.StepReview, `{"findings":[{"id":"question-q1","severity":"warning","description":"keep the legacy route?","action":"ask-user","category":"review-question"}]}`, 0, true},
		{"intent conformance", types.StepReview, `{"findings":[{"id":"R1","severity":"warning","file":"main.go","description":"the change omits the retry","action":"auto-fix","category":"intent-conformance"}]}`, 0, true},
		{"protected path", types.StepReview, `{"findings":[{"id":"protected-path-refusal","severity":"warning","file":"x.lock","description":"refused","action":"auto-fix"}]}`, 0, true},
		{"review error", types.StepReview, roundCapError, 0, true},
		{"review incomplete coverage", types.StepReview, roundCapWarning, 0, false},
		{"test command failure", types.StepTest, `{"findings":[{"id":"test-1","severity":"error","category":"test-command","description":"configured test command failed","action":"auto-fix"}]}`, 1, true},
		{"test no-go", types.StepTest, `{"findings":[{"id":"test-1","severity":"error","category":"test-verdict","description":"live validation verdict: no-go","action":"auto-fix"}],"verdict":"no-go"}`, 0, true},
		{"test inconclusive", types.StepTest, `{"findings":[{"id":"test-1","severity":"warning","category":"test-verdict","description":"live validation verdict: inconclusive","action":"ask-user"}],"verdict":"inconclusive"}`, 0, true},
		{"lint still failing", types.StepLint, `{"findings":[{"id":"lint-1","severity":"warning","description":"linter found issues (exit code 2)","action":"auto-fix"}]}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, p, run, repo := setupTest(t)
			cfg := &config.Config{GatePolicy: config.GatePolicySafeAuto}
			step := &adaptiveCallStep{name: tc.step, fn: func(*StepContext) (*StepOutcome, error) {
				return &StepOutcome{
					NeedsApproval:          true,
					AutoFixable:            true,
					Findings:               tc.findings,
					ExitCode:               tc.exitCode,
					ReviewedPaths:          []string{"main.go"},
					ReviewablePaths:        []string{"main.go"},
					ReviewCoverageComplete: tc.coverage,
				}, nil
			}}
			parks := make(chan string, 4)
			exec := NewExecutor(database, p, cfg, nil, []Step{step}, parkEvents(parks))
			done, _ := startExecutor(t, exec, run, repo, t.TempDir())
			raw := waitReviewBudgetPark(t, parks, done)
			if strings.Contains(raw, types.FindingIDGatePolicyNotes) {
				t.Fatalf("a hard-park condition must never be noted: %s", raw)
			}
			if err := exec.Respond(tc.step, types.ActionAbort, nil); err == nil {
				<-done
			}
		})
	}
}

// Approving a Test gate over a failure needs an operator's reason and is
// refused from an automatic resolver; other Test approvals are unchanged.
func TestExecutor_TestApproveRequiresReasonOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		findings    string
		needsReason bool
	}{
		{"configured command failure", `{"findings":[{"id":"test-1","severity":"error","category":"test-command","description":"configured test command failed","action":"auto-fix"}]}`, true},
		{"no-go verdict", `{"findings":[{"id":"test-1","severity":"error","category":"test-verdict","description":"live validation verdict: no-go","action":"auto-fix"}],"verdict":"no-go"}`, true},
		{"unfixed error", `{"findings":[{"id":"test-2","severity":"error","description":"real regression","action":"auto-fix"}]}`, true},
		{"inconclusive needs no reason", `{"findings":[{"id":"test-1","severity":"warning","category":"test-verdict","description":"live validation verdict: inconclusive","action":"ask-user"}],"verdict":"inconclusive"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, p, run, repo := setupTest(t)
			exec := NewExecutor(database, p, nil, nil, []Step{newApprovalStep(types.StepTest, tc.findings)}, nil)
			done, _ := startExecutor(t, exec, run, repo, t.TempDir())
			waitForApprovalGate(t, exec, done)

			_, err := exec.RespondWithOverrides(types.StepTest, types.ActionApprove, nil, nil, nil, nil, "")
			if tc.needsReason {
				var refusal *RespondRefusal
				if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "needs a reason") {
					t.Fatalf("approve without a reason = %v, want a refusal naming the reason", err)
				}
				_, err = exec.RespondWithOverrides(types.StepTest, types.ActionApprove, nil, nil, nil, nil, "waived", ResponseOptions{Origin: types.ResponseOriginAutoYes})
				if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "cannot automatically approve") {
					t.Fatalf("automatic approve = %v, want a refusal", err)
				}
				if _, err := exec.RespondWithOverrides(types.StepTest, types.ActionApprove, nil, nil, nil, nil, "operator waives it: pre-existing on base", ResponseOptions{Origin: types.ResponseOriginInteractive}); err != nil {
					t.Fatalf("reasoned interactive approve = %v, want accepted", err)
				}
			} else if err != nil {
				t.Fatalf("approve without a reason = %v, want accepted", err)
			}
			waitExecutorDone(t, done)
			steps, err := database.GetStepsByRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if steps[0].Status != types.StepStatusCompleted {
				t.Fatalf("test step = %s, want completed", steps[0].Status)
			}
			if tc.needsReason && (steps[0].ApprovalReason == nil || *steps[0].ApprovalReason == "") {
				t.Fatalf("the operator's reason must be recorded: %+v", steps[0])
			}
		})
	}
}

// waitForApprovalGate waits until the executor is parked and accepting a
// response.
func waitForApprovalGate(t *testing.T, exec *Executor, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		exec.mu.Lock()
		waiting := exec.waiting
		exec.mu.Unlock()
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("executor ended instead of parking: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("executor did not park")
}

// park_stale_warning logs one gate_park_stale alert once a gate has waited
// that long, and the gate stays parked for the operator's response.
func TestExecutor_ParkStaleWarningAlertsAndNeverResolves(t *testing.T) {
	database, p, run, repo := setupTest(t)
	cfg := &config.Config{ParkStaleWarning: 50 * time.Millisecond}
	exec := NewExecutor(database, p, cfg, nil, []Step{newApprovalStep(types.StepLint, roundCapWarning)}, nil)
	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	waitForApprovalGate(t, exec, done)

	logPath := filepath.Join(p.RunLogDir(run.ID), string(types.StepLint)+".log")
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "gate_park_stale") {
			if n := strings.Count(string(raw), "gate_park_stale"); n != 1 {
				time.Sleep(100 * time.Millisecond)
				raw, _ = os.ReadFile(logPath)
				if n = strings.Count(string(raw), "gate_park_stale"); n != 1 {
					t.Fatalf("stale alert logged %d times, want once:\n%s", n, raw)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no gate_park_stale alert in the step log:\n%s", raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	exec.mu.Lock()
	waiting := exec.waiting
	exec.mu.Unlock()
	if !waiting {
		t.Fatal("the stale alert must leave the gate parked")
	}
	steps, err := database.GetStepsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if steps[0].Status != types.StepStatusAwaitingApproval {
		t.Fatalf("step = %s, want still awaiting approval", steps[0].Status)
	}
	if err := exec.Respond(types.StepLint, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)
}

// A no-op warning is informational and never blocks or parks; an error always
// blocks whatever its action, and an unset action defaults to ask-user.
func TestHasBlockingFindings_WarningNoOpDoesNotBlock(t *testing.T) {
	for _, tc := range []struct {
		finding types.Finding
		want    bool
	}{
		{types.Finding{Severity: types.FindingSeverityWarning, Action: types.ActionNoOp}, false},
		{types.Finding{Severity: types.FindingSeverityInfo, Action: types.ActionAskUser}, false},
		{types.Finding{Severity: types.FindingSeverityWarning}, true},
		{types.Finding{Severity: types.FindingSeverityWarning, Action: types.ActionAutoFix}, true},
		{types.Finding{Severity: types.FindingSeverityError, Action: types.ActionNoOp}, true},
	} {
		if got := types.FindingBlocks(tc.finding); got != tc.want {
			t.Errorf("FindingBlocks(%+v) = %t, want %t", tc.finding, got, tc.want)
		}
	}
	if hasBlockingFindingsJSON(`{"findings":[{"id":"a","severity":"warning","description":"x","action":"no-op"}]}`) {
		t.Error("a no-op warning must not block")
	}
	if !hasBlockingFindingsJSON(`{"findings":[{"id":"a","severity":"error","description":"x","action":"no-op"}]}`) {
		t.Error("an error must block whatever its action")
	}
}
