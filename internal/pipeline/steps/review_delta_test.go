package steps

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// A post-fix re-review is held to the fix's delta, not the whole branch: the
// files the fix changed plus the files open findings name. The previous
// round's verified coverage of every other reviewable file carries forward, so
// the rereview neither pays to re-read files that round already certified nor
// parks on "review coverage is incomplete" for them. Anything that cannot be
// proven falls back to the full re-review.

const deltaSectionMarker = "Post-fix re-review (delta-scoped):"

const deltaRoundOneFinding = `{"id":"f1","severity":"warning","file":"feature.txt","line":1,"description":"bug in feature","action":"auto-fix"}`

func deltaFindingsJSON(items []string, reviewed []string) string {
	encoded, _ := json.Marshal(reviewed)
	return `{"findings":[` + strings.Join(items, ",") + `],"summary":"s","risk_level":"low","risk_rationale":"r","risk_scope":"source-or-external","reviewed_paths":` + string(encoded) + `}`
}

// deltaFixture is a three-file branch whose round 1 really ran through
// ReviewStep.Execute and was stored the way the executor stores it, followed by
// a fix commit that changed feature2.txt.
type deltaFixture struct {
	dir    string
	sctx   *pipeline.StepContext
	ag     *coverageScriptedAgent
	logs   *[]string
	round1 string // the stored round's findings JSON
	head1  string
	base   string // the base round 1 was scoped to
}

func newDeltaFixture(t *testing.T, round2 []coverageScript, mutate func(*deltaFixture)) *deltaFixture {
	t.Helper()
	dir, base, _ := twoFileRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "feature3.txt"), []byte("third changed file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "feature3.txt")
	gitCmd(t, dir, "commit", "-m", "third changed file")
	head1 := gitCmd(t, dir, "rev-parse", "HEAD")

	scripts := append([]coverageScript{{output: deltaFindingsJSON([]string{deltaRoundOneFinding}, []string{"feature.txt", "feature2.txt", "feature3.txt"})}}, round2...)
	ag := newCoverageScriptedAgent(t, scripts)
	sctx := newTestContextWithDBRecords(t, ag, dir, base, head1, config.Commands{})
	sctx.Config.TrustedConfigSHA = "trusted-config-1"
	sr, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	sctx.StepResultID = sr.ID
	logs := []string{}
	sctx.Log = func(msg string) { logs = append(logs, msg) }

	first, err := (&ReviewStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("round 1 Execute() error = %v", err)
	}
	if !first.NeedsApproval {
		t.Fatal("round 1 must park on its finding")
	}
	recorded, err := types.ParseFindingsJSON(first.Findings)
	if err != nil || recorded.ReviewCoverageScope == nil {
		t.Fatalf("round 1 recorded no coverage scope: %v", err)
	}
	f := &deltaFixture{dir: dir, sctx: sctx, ag: ag, logs: &logs, round1: first.Findings, head1: head1, base: recorded.ReviewCoverageScope.BaseSHA}
	if mutate != nil {
		mutate(f)
	}
	if f.round1 != "" {
		if _, err := sctx.DB.InsertReviewStepRound(sr.ID, 1, "initial", &f.round1, nil, head1, 1); err != nil {
			t.Fatal(err)
		}
	}

	// The fixer's commit: it touched feature2.txt only.
	if err := os.WriteFile(filepath.Join(dir, "feature2.txt"), []byte("feature two code, fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "commit", "-am", "fix")
	sctx.Run.HeadSHA = gitCmd(t, dir, "rev-parse", "HEAD")
	sctx.PriorRounds = 1
	sctx.Fixing = true
	sctx.SkipFixExecution = true
	sctx.PreviousFindings = `{"findings":[` + deltaRoundOneFinding + `]}`
	logs = logs[:0]
	return f
}

func checklistPaths(t *testing.T, prompt string) []string {
	t.Helper()
	_, tail, ok := strings.Cut(prompt, "\nChanged files this review is held to (")
	if !ok {
		t.Fatal("review prompt has no coverage checklist")
	}
	_, tail, _ = strings.Cut(tail, "\n")
	var paths []string
	for _, line := range strings.Split(tail, "\n") {
		if strings.HasPrefix(line, "- A complete review pass ") {
			return paths
		}
		paths = append(paths, strings.TrimPrefix(line, "- "))
	}
	t.Fatal("unterminated coverage checklist")
	return nil
}

func TestReviewStep_DeltaRereviewCarriesUnchangedCertifiedFiles(t *testing.T) {
	t.Parallel()
	f := newDeltaFixture(t, []coverageScript{
		// The rereview reads only what it was asked to and finds it clean.
		{output: coverageFindingJSON([]string{"feature.txt", "feature2.txt"})},
	}, nil)

	outcome, err := (&ReviewStep{}).Execute(f.sctx)
	if err != nil {
		t.Fatalf("rereview Execute() error = %v", err)
	}
	if len(f.ag.calls) != 2 {
		t.Fatalf("agent calls = %d, want 2 (no coverage completion turn)", len(f.ag.calls))
	}
	prompt := f.ag.calls[1].Prompt
	if got := checklistPaths(t, prompt); strings.Join(got, ",") != "feature.txt,feature2.txt" {
		t.Fatalf("delta checklist = %v, want the fixed file and the finding's file only", got)
	}
	if !strings.Contains(prompt, deltaSectionMarker) || !strings.Contains(prompt, "git diff "+f.head1) {
		t.Fatalf("the rereview must be told to verify the fix commit; prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "do not re-read those files to certify them again") {
		t.Fatal("the rereview must be told not to re-read certified unchanged files")
	}
	if outcome.NeedsApproval || !outcome.ReviewCoverageComplete {
		t.Fatalf("a clean delta rereview must certify the head: %+v", outcome)
	}
	if got := strings.Join(outcome.ReviewedPaths, ","); got != "feature.txt,feature2.txt,feature3.txt" {
		t.Fatalf("ReviewedPaths = %s, want the reviewer's record plus the carried file", got)
	}
	if !strings.Contains(strings.Join(*f.logs, "\n"), "delta re-review: carrying round coverage for 1 unchanged file(s)") {
		t.Fatalf("the carry must be logged; logs:\n%s", strings.Join(*f.logs, "\n"))
	}
}

// Completeness on a delta round is judged against the asked files plus the
// carried ones: an asked file the reviewer skipped still parks, named, and the
// carried file is never reported unverified.
func TestReviewStep_DeltaRereviewStillParksOnAnUncoveredAskedFile(t *testing.T) {
	t.Parallel()
	f := newDeltaFixture(t, []coverageScript{
		{output: coverageFindingJSON([]string{"feature.txt"})},
	}, nil)
	f.sctx.Config.Review.CoverageFirstRoundOnly = true

	outcome, err := (&ReviewStep{}).Execute(f.sctx)
	if err != nil {
		t.Fatalf("rereview Execute() error = %v", err)
	}
	if !outcome.NeedsApproval || outcome.ReviewCoverageComplete {
		t.Fatalf("an uncovered asked file must park: %+v", outcome)
	}
	var park string
	for _, line := range *f.logs {
		if strings.Contains(line, "unverified") {
			park = line
		}
	}
	if !strings.Contains(park, "feature2.txt") || strings.Contains(park, "feature3.txt") {
		t.Fatalf("the park must name only the uncovered asked file; got %q", park)
	}
}

func TestReviewStep_DeltaRereviewFallsBackToAFullReReview(t *testing.T) {
	t.Parallel()
	tamper := func(edit func(*types.Findings)) func(*deltaFixture) {
		return func(f *deltaFixture) {
			parsed, err := types.ParseFindingsJSON(f.round1)
			if err != nil {
				panic(err)
			}
			edit(&parsed)
			encoded, err := types.MarshalFindingsJSON(parsed)
			if err != nil {
				panic(err)
			}
			f.round1 = encoded
		}
	}
	for name, tc := range map[string]struct {
		mutate func(*deltaFixture)
		after  func(*pipeline.StepContext)
		reason string
	}{
		"missing round-1 record":  {mutate: func(f *deltaFixture) { f.round1 = "" }, reason: "no previous review round"},
		"record without coverage": {mutate: tamper(func(p *types.Findings) { p.ReviewedPaths = nil }), reason: "recorded no coverage"},
		"invalid coverage entry":  {mutate: tamper(func(p *types.Findings) { p.ReviewedPaths = append(p.ReviewedPaths, " ") }), reason: "invalid entry"},
		"base moved":              {mutate: tamper(func(p *types.Findings) { p.ReviewCoverageScope.BaseSHA = strings.Repeat("b", 40) }), reason: "base moved"},
		"run base moved":          {mutate: tamper(func(p *types.Findings) { p.ReviewCoverageScope.RunBaseSHA = strings.Repeat("b", 40) }), reason: "base moved"},
		"another run's record":    {mutate: tamper(func(p *types.Findings) { p.ReviewCoverageScope.RunID = "run-other" }), reason: "another run or step"},
		"head not an ancestor":    {mutate: tamper(func(p *types.Findings) { p.ReviewCoverageScope.HeadSHA = strings.Repeat("c", 40) }), reason: "does not descend"},
		"trusted config changed":  {after: func(s *pipeline.StepContext) { s.Config.TrustedConfigSHA = "trusted-config-2" }, reason: "trusted config changed"},
		"untrusted config":        {after: func(s *pipeline.StepContext) { s.Config.TrustedConfigSHA = "" }, reason: "no trusted config"},
		"unanchored open finding": {after: func(s *pipeline.StepContext) {
			s.PreviousFindings = `{"findings":[` + deltaRoundOneFinding + `,{"id":"f2","severity":"warning","description":"no file","action":"auto-fix"}]}`
		}, reason: "no file anchor"},
		"answer round": {after: func(s *pipeline.StepContext) { s.FinalizingAnswers = true }, reason: "answer round"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newDeltaFixture(t, []coverageScript{
				{output: coverageFindingJSON([]string{"feature.txt", "feature2.txt", "feature3.txt"})},
			}, tc.mutate)
			if tc.after != nil {
				tc.after(f.sctx)
			}
			outcome, err := (&ReviewStep{}).Execute(f.sctx)
			if err != nil {
				t.Fatalf("rereview Execute() error = %v", err)
			}
			prompt := f.ag.calls[1].Prompt
			if got := checklistPaths(t, prompt); len(got) != 3 {
				t.Fatalf("full re-review checklist = %v, want every reviewable file", got)
			}
			if strings.Contains(prompt, deltaSectionMarker) {
				t.Fatal("a fallback must not carry the delta section")
			}
			logs := strings.Join(*f.logs, "\n")
			if !strings.Contains(logs, "full re-review: ") || !strings.Contains(logs, tc.reason) {
				t.Fatalf("the fallback must be logged with %q; logs:\n%s", tc.reason, logs)
			}
			if outcome.NeedsApproval || !outcome.ReviewCoverageComplete {
				t.Fatalf("a fully covered clean re-review still certifies: %+v", outcome)
			}
		})
	}
}

// A round that is not a fix round is never delta-scoped and logs nothing
// about it.
func TestPlanDeltaRereview_OnlyAFixRoundIsDeltaScoped(t *testing.T) {
	t.Parallel()
	sctx := &pipeline.StepContext{}
	if plan, reason := planDeltaRereview(sctx, "base", []string{"a"}); plan != nil || reason != "" {
		t.Fatalf("plan = %+v, reason = %q; want neither", plan, reason)
	}
}

// Files carrying an open finding, files the fix touched, and files the
// previous round never covered are asked; only certified, untouched,
// unanchored files are carried.
func TestPlanDeltaRereview_AsksEveryFileItCannotCarry(t *testing.T) {
	t.Parallel()
	f := newDeltaFixture(t, nil, func(f *deltaFixture) {
		parsed, err := types.ParseFindingsJSON(f.round1)
		if err != nil {
			t.Fatal(err)
		}
		// Round 1 never covered feature3.txt.
		parsed.ReviewedPaths = []string{"feature.txt", "./feature2.txt"}
		encoded, _ := types.MarshalFindingsJSON(parsed)
		f.round1 = encoded
	})
	reviewable := []string{"feature.txt", "feature2.txt", "feature3.txt"}
	plan, reason := planDeltaRereview(f.sctx, f.base, reviewable)
	if plan != nil {
		t.Fatalf("nothing is carryable (finding, fix, uncovered), want a fallback; plan = %+v", plan)
	}
	if !strings.Contains(reason, "every reviewable file changed or carries an open finding") {
		t.Fatalf("reason = %q", reason)
	}

	d := &deltaRereview{carried: []string{"a.go", "b.go"}, asked: []string{"c.go"}}
	d.dropTouched([]string{"./b.go"})
	if strings.Join(d.carried, ",") != "a.go" || strings.Join(d.asked, ",") != "c.go,b.go" {
		t.Fatalf("dropTouched: carried %v asked %v", d.carried, d.asked)
	}
}
