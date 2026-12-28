package pipeline

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const twoFindingsJSON = `{"findings":[` +
	`{"id":"R1","severity":"error","file":"a.go","line":10,"description":"nil deref in Foo","action":"auto-fix"},` +
	`{"id":"R2","severity":"warning","file":"b.go","line":20,"description":"leftover edge case in Bar","action":"auto-fix"}` +
	`]}`

func TestExecutor_ExtraFixRoundAllowedOnceScopedAndPersistsAudit(t *testing.T) {
	database, p, run, repo := setupTest(t)
	cfg := &config.Config{
		Review:  config.Review{MaxFixRounds: 1},
		AutoFix: config.AutoFix{Review: 1},
	}
	parks := make(chan string, 4)
	var extraFixPrevious, extraFixDeferred string
	var extraFixAudit *db.ReviewExtraFixRound
	calls := 0
	step := &adaptiveCallStep{name: types.StepReview, fn: func(sctx *StepContext) (*StepOutcome, error) {
		calls++
		switch calls {
		case 1:
			// Initial review reports R1 (a.go) and R2 (b.go).
			return &StepOutcome{
				NeedsApproval:          true,
				AutoFixable:            true,
				Findings:               twoFindingsJSON,
				ReviewedPaths:          []string{"a.go", "b.go"},
				ReviewablePaths:        []string{"a.go", "b.go"},
				ReviewCoverageComplete: true,
				ReviewApprovedHeadSHA:  "head-1",
			}, nil
		case 2:
			// Automatic fix round 1 leaves both unresolved, exhausting max_fix_rounds=1.
			return &StepOutcome{
				NeedsApproval:          true,
				AutoFixable:            true,
				Findings:               twoFindingsJSON,
				ReviewedPaths:          []string{"a.go", "b.go"},
				ReviewablePaths:        []string{"a.go", "b.go"},
				ReviewCoverageComplete: true,
				ReviewApprovedHeadSHA:  "head-2",
			}, nil
		case 3:
			// Supervisor-authorized extra fix round: must receive ONLY R1.
			extraFixPrevious = sctx.PreviousFindings
			extraFixDeferred = sctx.DeferredFindings
			extraFixAudit = sctx.ExtraFixRound
			// Delta re-review covers a.go cleanly and carries b.go; R1 clears,
			// while unselected leftover R2 MUST NOT be silently cleared by carried b.go!
			return &StepOutcome{
				NeedsApproval:          false,
				AutoFixable:            false,
				Findings:               `{"findings":[]}`,
				ReviewedPaths:          []string{"a.go", "b.go"},
				ReviewablePaths:        []string{"a.go", "b.go"},
				ReviewCoverageComplete: true,
				ReviewApprovedHeadSHA:  "head-3",
				FixSummary:             "changes applied",
			}, nil
		default:
			return nil, fmt.Errorf("unexpected Review call %d", calls)
		}
	}}
	exec := NewExecutor(database, p, cfg, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil &&
			(*event.Status == string(types.StepStatusAwaitingApproval) || *event.Status == string(types.StepStatusFixReview)) {
			parks <- *event.Findings
		}
	})
	done, _ := startExecutor(t, exec, run, repo, t.TempDir())

	// Park 1: after automatic fix round 1 exhausted review.max_fix_rounds=1.
	parked := waitReviewBudgetPark(t, parks, done)
	if !HasReviewFixRoundLimit(parked) {
		t.Fatalf("expected review-fix-rounds-exhausted marker, got %s", parked)
	}

	// Ordinary --action fix is still refused.
	if _, err := exec.RespondWithOverrides(types.StepReview, types.ActionFix, []string{"R1"}, []string{"R2", types.FindingIDReviewFixRoundsExhausted}, nil, nil, ""); err == nil || !strings.Contains(err.Error(), "fix_rounds_exhausted") {
		t.Fatalf("ordinary fix should remain refused, got %v", err)
	}

	// Supervisor authorizes ONE extra fix round naming ONLY R1.
	disp, err := exec.RespondWithOverrides(
		types.StepReview,
		types.ActionFix,
		[]string{"R1"},
		nil,
		nil,
		nil,
		"",
		ResponseOptions{
			Origin: types.ResponseOriginInteractive,
			ExtraFixRound: &ExtraFixRoundAuthorization{
				AuthorizedBy: "lead-supervisor",
				Reason:       "fix critical nil deref R1 before merge",
			},
		},
	)
	if err != nil {
		t.Fatalf("extra fix round should be accepted once: %v", err)
	}
	if !reflect.DeepEqual(disp.Fixed, []string{"R1"}) || !reflect.DeepEqual(disp.Ignored, []string{"R2"}) {
		t.Fatalf("dispositions = %+v, want Fixed=[R1], Ignored=[R2]", disp)
	}
	if disp.ExtraFixRound == nil || disp.ExtraFixRound.AuthorizedBy != "lead-supervisor" || disp.ExtraFixRound.Reason != "fix critical nil deref R1 before merge" || !reflect.DeepEqual(disp.ExtraFixRound.FindingIDs, []string{"R1"}) {
		t.Fatalf("echoed ExtraFixRound = %+v", disp.ExtraFixRound)
	}

	// Park 2: after the extra fix round cleared R1, leftover R2 stays open and parks.
	parkedAfterExtra := waitReviewBudgetPark(t, parks, done)
	if strings.Contains(parkedAfterExtra, "nil deref in Foo") {
		t.Fatalf("R1 should have cleared after verified extra fix round: %s", parkedAfterExtra)
	}
	if !strings.Contains(parkedAfterExtra, "leftover edge case in Bar") {
		t.Fatalf("unselected leftover R2 was dropped instead of remaining for PR text: %s", parkedAfterExtra)
	}
	if !HasReviewFixRoundLimit(parkedAfterExtra) {
		t.Fatalf("expected budget-exhausted notice after extra round: %s", parkedAfterExtra)
	}

	// Verify fixer received ONLY R1, with R2 deferred, and audit attached.
	if !strings.Contains(extraFixPrevious, "nil deref in Foo") || strings.Contains(extraFixPrevious, "leftover edge case in Bar") {
		t.Fatalf("extra fix PreviousFindings = %s; want ONLY R1", extraFixPrevious)
	}
	if !strings.Contains(extraFixDeferred, "leftover edge case in Bar") {
		t.Fatalf("extra fix DeferredFindings = %s; want R2 deferred", extraFixDeferred)
	}
	if extraFixAudit == nil || extraFixAudit.AuthorizedBy != "lead-supervisor" {
		t.Fatalf("sctx.ExtraFixRound = %+v", extraFixAudit)
	}

	// Second extra fix round in the same run MUST be refused!
	_, secondErr := exec.RespondWithOverrides(
		types.StepReview,
		types.ActionFix,
		[]string{"R2"},
		nil,
		nil,
		nil,
		"",
		ResponseOptions{
			Origin: types.ResponseOriginInteractive,
			ExtraFixRound: &ExtraFixRoundAuthorization{
				AuthorizedBy: "lead-supervisor",
				Reason:       "try a second extra round",
			},
		},
	)
	var refusal *RespondRefusal
	if !errors.As(secondErr, &refusal) || !strings.Contains(refusal.Message, "extra_fix_round_already_used") {
		t.Fatalf("second extra fix round error = %v, want extra_fix_round_already_used refusal", secondErr)
	}

	// Approve finishes Review with leftover R2 preserved in step findings for PR text.
	if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)

	// Verify durable audit record in SQLite.
	audit, err := database.GetReviewExtraFixRound(run.ID)
	if err != nil || audit == nil {
		t.Fatalf("GetReviewExtraFixRound = %+v, %v", audit, err)
	}
	if audit.AuthorizedBy != "lead-supervisor" || audit.Reason != "fix critical nil deref R1 before merge" || !reflect.DeepEqual(audit.FindingIDs, []string{"R1"}) || audit.AuthorizedAt <= 0 {
		t.Fatalf("persisted audit = %+v", audit)
	}

	steps, err := database.GetStepsByRun(run.ID)
	if err != nil || len(steps) != 1 || steps[0].FindingsJSON == nil || !strings.Contains(*steps[0].FindingsJSON, "leftover edge case in Bar") {
		t.Fatalf("final step findings missing leftover R2: %+v, %v", steps, err)
	}
}

func TestExecutor_ExtraFixRoundValidationRefusals(t *testing.T) {
	database, p, run, repo := setupTest(t)
	cfg := &config.Config{
		Review:  config.Review{MaxFixRounds: 1},
		AutoFix: config.AutoFix{Review: 1},
	}
	parks := make(chan string, 4)
	step := &adaptiveCallStep{name: types.StepReview, fn: func(*StepContext) (*StepOutcome, error) {
		return &StepOutcome{NeedsApproval: true, AutoFixable: true, Findings: twoFindingsJSON}, nil
	}}
	exec := NewExecutor(database, p, cfg, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && *event.Status == string(types.StepStatusFixReview) {
			parks <- *event.Findings
		}
	})
	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	waitReviewBudgetPark(t, parks, done)

	validAuth := &ExtraFixRoundAuthorization{AuthorizedBy: "supervisor", Reason: "fix R1"}
	for _, tc := range []struct {
		name     string
		findings []string
		added    []types.Finding
		origin   types.ResponseOrigin
		auth     *ExtraFixRoundAuthorization
		wantSub  string
	}{
		{"empty findings", nil, nil, types.ResponseOriginInteractive, validAuth, "requires --findings"},
		{"blank findings", []string{"  "}, nil, types.ResponseOriginInteractive, validAuth, "requires --findings"},
		{"unknown finding ID", []string{"R99"}, nil, types.ResponseOriginInteractive, validAuth, "not shown at this gate"},
		{"reserved notice ID", []string{types.FindingIDReviewFixRoundsExhausted}, nil, types.ResponseOriginInteractive, validAuth, "cannot be selected"},
		{"missing authorizer", []string{"R1"}, nil, types.ResponseOriginInteractive, &ExtraFixRoundAuthorization{AuthorizedBy: "  ", Reason: "why"}, "requires --authorized-by"},
		{"missing reason", []string{"R1"}, nil, types.ResponseOriginInteractive, &ExtraFixRoundAuthorization{AuthorizedBy: "supervisor", Reason: "  "}, "requires --reason"},
		{"automatic origin", []string{"R1"}, nil, types.ResponseOriginAutoYes, validAuth, "cannot be requested automatically"},
		{"added finding", []string{"R1"}, []types.Finding{{Description: "extra", Action: types.ActionAutoFix}}, types.ResponseOriginInteractive, validAuth, "cannot add new findings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := exec.RespondWithOverrides(types.StepReview, types.ActionFix, tc.findings, nil, nil, tc.added, "", ResponseOptions{
				Origin:        tc.origin,
				ExtraFixRound: tc.auth,
			})
			var refusal *RespondRefusal
			if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, tc.wantSub) {
				t.Fatalf("got err = %v, want RespondRefusal containing %q", err, tc.wantSub)
			}
		})
	}

	// Gate must still be parked and no audit record written.
	if audit, err := database.GetReviewExtraFixRound(run.ID); err != nil || audit != nil {
		t.Fatalf("refused responses must not persist an audit record: %+v, %v", audit, err)
	}
	if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)
}

func TestExecutor_ExtraFixRoundRefusedBeforeBudgetExhausted(t *testing.T) {
	database, p, run, repo := setupTest(t)
	cfg := &config.Config{
		Review:  config.Review{MaxFixRounds: 1},
		AutoFix: config.AutoFix{Review: 0},
	}
	parks := make(chan string, 4)
	step := &adaptiveCallStep{name: types.StepReview, fn: func(*StepContext) (*StepOutcome, error) {
		return &StepOutcome{NeedsApproval: true, AutoFixable: true, Findings: twoFindingsJSON}, nil
	}}
	exec := NewExecutor(database, p, cfg, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
			parks <- *event.Findings
		}
	})
	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	waitReviewBudgetPark(t, parks, done)

	_, err := exec.RespondWithOverrides(types.StepReview, types.ActionFix, []string{"R1"}, nil, nil, nil, "", ResponseOptions{
		Origin:        types.ResponseOriginInteractive,
		ExtraFixRound: &ExtraFixRoundAuthorization{AuthorizedBy: "supervisor", Reason: "too early"},
	})
	var refusal *RespondRefusal
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "not exhausted") {
		t.Fatalf("got err = %v, want not-exhausted refusal", err)
	}
	if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)
}

func TestExecutor_ExtraFixRoundWorksOnRecoveredGate(t *testing.T) {
	database, p, run, repo := setupTest(t)
	raw, err := appendReviewFixRoundLimit(twoFindingsJSON, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	sr, recovered := seedRecoveredReviewGate(t, database, run, raw, types.StepStatusFixReview, `["R1","R2"]`)
	if err := database.PinReviewMaxFixRounds(sr.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := database.InsertReviewStepRound(sr.ID, 2, "auto_fix", &raw, nil, "reviewed-head", 1); err != nil {
		t.Fatal(err)
	}

	var gotExtra *db.ReviewExtraFixRound
	parks := make(chan string, 4)
	step := &adaptiveCallStep{name: types.StepReview, fn: func(sctx *StepContext) (*StepOutcome, error) {
		gotExtra = sctx.ExtraFixRound
		// Clean on a.go, carried b.go; R1 clears while R2 must remain!
		return &StepOutcome{
			Findings:               `{"findings":[]}`,
			ReviewedPaths:          []string{"a.go", "b.go"},
			ReviewablePaths:        []string{"a.go", "b.go"},
			ReviewCoverageComplete: true,
			ReviewApprovedHeadSHA:  "reviewed-head-2",
		}, nil
	}}
	exec := NewExecutor(database, p, &config.Config{}, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && *event.Status == string(types.StepStatusFixReview) {
			parks <- *event.Findings
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	work := t.TempDir()
	go func() { done <- exec.Resume(ctx, recovered, repo, work) }()

	waitReviewBudgetPark(t, parks, done)
	if _, err := exec.RespondWithOverrides(types.StepReview, types.ActionFix, []string{"R1"}, nil, nil, nil, "", ResponseOptions{
		Origin:        types.ResponseOriginInteractive,
		ExtraFixRound: &ExtraFixRoundAuthorization{AuthorizedBy: "supervisor", Reason: "recover fix R1"},
	}); err != nil {
		t.Fatalf("extra fix round on recovered gate failed: %v", err)
	}
	parked := waitReviewBudgetPark(t, parks, done)
	if gotExtra == nil || gotExtra.AuthorizedBy != "supervisor" {
		t.Fatalf("resumed step did not receive ExtraFixRound: %+v", gotExtra)
	}
	if strings.Contains(parked, "nil deref in Foo") || !strings.Contains(parked, "leftover edge case in Bar") {
		t.Fatalf("recovered extra fix round must clear R1 and preserve leftover R2: %s", parked)
	}
	if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
		t.Fatal(err)
	}
	waitExecutorDone(t, done)
}

func TestRunEndedAtReviewRoundLimit(t *testing.T) {
	database, _, _, repo := setupTest(t)

	exhaustedJSON, err := appendReviewFixRoundLimit(twoFindingsJSON, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Aborted/failed at review-fix-rounds-exhausted -> true.
	abortedRun, err := database.InsertRun(repo.ID, "branch-aborted", "h1", "b1")
	if err != nil {
		t.Fatal(err)
	}
	sr1, err := database.InsertStepResult(abortedRun.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.PinReviewMaxFixRounds(sr1.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := database.SetStepFindings(sr1.ID, exhaustedJSON); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateRunStatus(abortedRun.ID, types.RunFailed); err != nil {
		t.Fatal(err)
	}
	abortedRun, _ = database.GetRun(abortedRun.ID)
	if !RunEndedAtReviewRoundLimit(database, abortedRun) {
		t.Fatal("expected aborted run at fix_rounds_exhausted to match")
	}

	// 2. Completed after review-fix-rounds-exhausted -> true.
	completedExhausted, err := database.InsertRun(repo.ID, "branch-completed-exhausted", "h2", "b1")
	if err != nil {
		t.Fatal(err)
	}
	sr2, err := database.InsertStepResult(completedExhausted.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.SetStepFindings(sr2.ID, exhaustedJSON); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateRunStatus(completedExhausted.ID, types.RunCompleted); err != nil {
		t.Fatal(err)
	}
	completedExhausted, _ = database.GetRun(completedExhausted.ID)
	if !RunEndedAtReviewRoundLimit(database, completedExhausted) {
		t.Fatal("expected completed run after review-fix-rounds-exhausted to match")
	}

	// 3. Clean final review at max_fix_rounds=1 -> false.
	cleanRun, err := database.InsertRun(repo.ID, "branch-clean", "h3", "b1")
	if err != nil {
		t.Fatal(err)
	}
	sr3, err := database.InsertStepResult(cleanRun.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.PinReviewMaxFixRounds(sr3.ID, 1); err != nil {
		t.Fatal(err)
	}
	emptyJSON := `{"findings":[]}`
	if _, err := database.InsertReviewStepRound(sr3.ID, 2, "auto_fix", &emptyJSON, nil, "h3", 1); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateRunStatus(cleanRun.ID, types.RunCompleted); err != nil {
		t.Fatal(err)
	}
	cleanRun, _ = database.GetRun(cleanRun.ID)
	if RunEndedAtReviewRoundLimit(database, cleanRun) {
		t.Fatal("clean final review must not trigger round-limit hint")
	}
}
