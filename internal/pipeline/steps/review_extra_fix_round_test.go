package steps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// TestReviewStep_ExtraFixRoundScopesFixerDeltaRereviewAndPRLeftovers verifies
// that a supervisor-authorized extra fix round:
//   - passes ONLY the named finding to the fixer prompt,
//   - scopes the delta re-review strictly to the named finding's file and
//     files touched by the fix (carrying untouched certified files even when
//     they hold unselected leftover findings), and
//   - leaves unselected leftover findings intact in the PR summary rendering.
func TestReviewStep_ExtraFixRoundScopesFixerDeltaRereviewAndPRLeftovers(t *testing.T) {
	t.Parallel()
	dir, base, _ := twoFileRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "feature3.txt"), []byte("third file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "feature3.txt")
	gitCmd(t, dir, "commit", "-m", "add feature3")
	head1 := gitCmd(t, dir, "rev-parse", "HEAD")

	f1 := `{"id":"R1","severity":"error","file":"feature.txt","line":1,"description":"critical bug in feature1","action":"auto-fix"}`
	f2 := `{"id":"R2","severity":"warning","file":"feature2.txt","line":1,"description":"leftover warning in feature2","action":"auto-fix"}`
	round1Output := deltaFindingsJSON([]string{f1, f2}, []string{"feature.txt", "feature2.txt", "feature3.txt"})

	scripts := []coverageScript{
		// Call 1: round 1 initial review -> finds R1 (feature.txt) and R2 (feature2.txt).
		{output: round1Output},
		// Call 2: extra fix round fixer turn -> edits feature.txt only.
		{output: `{"summary":"fixed R1 in feature.txt"}`},
		// Call 3: extra fix round delta re-review -> inspects ONLY feature.txt.
		{output: coverageFindingJSON([]string{"feature.txt"})},
	}
	ag := newCoverageScriptedAgent(t, scripts)
	sctx := newTestContextWithDBRecords(t, ag, dir, base, head1, config.Commands{})
	sctx.Config.TrustedConfigSHA = "trusted-config-1"
	sr, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	sctx.StepResultID = sr.ID

	first, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("round 1 Execute: %v", err)
	}
	r1, err := sctx.DB.InsertReviewStepRound(sr.ID, 1, "initial", &first.Findings, nil, head1, 1)
	if err != nil {
		t.Fatal(err)
	}
	sel := `["R1"]`
	userFindings := `{"findings":[` + f1 + `]}`
	if err := sctx.DB.SetStepRoundUserDecision(r1.ID, &sel, db.RoundSelectionSourceUser, &userFindings, types.ResponseOriginInteractive); err != nil {
		t.Fatal(err)
	}

	// Simulate the fixer's edit to feature.txt only (leaving feature2.txt and feature3.txt untouched).
	if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature one fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "commit", "-am", "extra fix for R1")
	sctx.Run.HeadSHA = gitCmd(t, dir, "rev-parse", "HEAD")
	sctx.PriorRounds = 1
	sctx.Fixing = true
	sctx.SkipFixExecution = false
	sctx.PreviousFindings = `{"findings":[` + f1 + `]}`
	sctx.DeferredFindings = `{"findings":[` + f2 + `]}`
	sctx.ExtraFixRound = &db.ReviewExtraFixRound{
		RunID:        sctx.Run.ID,
		StepResultID: sr.ID,
		AuthorizedBy: "supervisor",
		Reason:       "fix critical bug R1",
		FindingIDs:   []string{"R1"},
	}

	outcome, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("extra fix round Execute: %v", err)
	}
	if len(ag.calls) != 3 {
		t.Fatalf("agent calls = %d, want 3 (initial review, extra fixer, delta rereview)", len(ag.calls))
	}

	// 1. Fixer prompt's findings-to-address section receives ONLY R1 (not R2),
	// carries the extra-fix scope clause, and records R2 under user_chose_to_ignore.
	fixPrompt := ag.calls[1].Prompt
	_, toAddress, ok := strings.Cut(fixPrompt, "Previous review findings to address:")
	if !ok {
		t.Fatalf("fixer prompt missing findings-to-address section:\n%s", fixPrompt)
	}
	if !strings.Contains(toAddress, "critical bug in feature1") {
		t.Fatalf("fixer findings-to-address missing named finding R1:\n%s", toAddress)
	}
	if strings.Contains(toAddress, "leftover warning in feature2") {
		t.Fatalf("fixer findings-to-address leaked unselected leftover R2:\n%s", toAddress)
	}
	if !strings.Contains(fixPrompt, "user_chose_to_ignore") {
		t.Fatalf("fixer prompt round history should mark unselected R2 as user_chose_to_ignore:\n%s", fixPrompt)
	}
	if !strings.Contains(fixPrompt, "Supervisor-authorized extra fix round: fix ONLY the named finding(s) below (R1)") {
		t.Fatalf("fixer prompt missing extra-fix scope instruction:\n%s", fixPrompt)
	}

	// 2. Delta re-review checklist asks ONLY feature.txt (carries feature2.txt
	// despite leftover R2, and carries feature3.txt).
	rereviewPrompt := ag.calls[2].Prompt
	if got := checklistPaths(t, rereviewPrompt); strings.Join(got, ",") != "feature.txt" {
		t.Fatalf("delta checklist = %v, want [feature.txt] only (not leftover feature2.txt)", got)
	}
	if !strings.Contains(rereviewPrompt, "supervisor-authorized extra fix round scoped strictly to finding(s) R1") {
		t.Fatalf("rereview prompt missing extra-fix delta scope:\n%s", rereviewPrompt)
	}
	if outcome.NeedsApproval || !outcome.ReviewCoverageComplete {
		t.Fatalf("clean delta rereview must certify coverage: %+v", outcome)
	}
	if got := strings.Join(outcome.ReviewedPaths, ","); got != "feature.txt,feature2.txt,feature3.txt" {
		t.Fatalf("ReviewedPaths = %s, want feature.txt,feature2.txt,feature3.txt", got)
	}

	// 3. Leftover finding R2 recorded on the completed step renders in PR text.
	leftoverJSON := `{"findings":[` + f2 + `]}`
	completedStep := &db.StepResult{
		ID:           sr.ID,
		StepName:     types.StepReview,
		Status:       types.StepStatusCompleted,
		FindingsJSON: &leftoverJSON,
	}
	fixSummary := changesAppliedSummary
	rounds := map[string][]*db.StepRound{
		sr.ID: {
			{Round: 1, Trigger: "initial", FindingsJSON: &first.Findings},
			{Round: 2, Trigger: "auto_fix", FixSummary: &fixSummary, FindingsJSON: &leftoverJSON},
		},
	}
	prSummary, _ := BuildPipelineSummary([]*db.StepResult{completedStep}, rounds, sctx.Run.HeadSHA)
	if !strings.Contains(prSummary, "leftover warning in feature2") {
		t.Fatalf("PR summary missing leftover finding R2:\n%s", prSummary)
	}
}
