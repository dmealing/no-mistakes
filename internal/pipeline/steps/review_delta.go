package steps

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// deltaRereview is a post-fix re-review's scope. After a fix round the
// rereview used to be held to every reviewable file again, so it paid to
// re-read files the previous round had already certified and the fix never
// touched (later review passes cost about four times a normal one), and a
// clean rereview that skipped such a file parked on "review coverage is
// incomplete". The plan carries the previous round's verified coverage for
// every reviewable file the fix did not touch and no open finding anchors,
// and asks the reviewer to cover only the rest.
//
// Carrying is safe for the outstanding-finding rule
// (resolveVerifiedFindingsJSON) because a carried file is never one a still
// open or selected finding names: such a file is always asked, so its finding
// can only clear on the reviewer's own record. An open finding with no file
// anchor could clear on full coverage alone, so it makes the round fall back
// to a full re-review instead.
type deltaRereview struct {
	// fromHead is the head that round reviewed; the fix is fromHead..HEAD
	// plus any uncommitted worktree change.
	fromHead string
	// carried are reviewable paths certified by the source round, untouched
	// since fromHead and anchored by no open or selected finding.
	carried []string
	// asked are the reviewable paths this round's reviewer must cover.
	asked []string
}

// planDeltaRereview decides whether this Review round is a delta-scoped
// post-fix re-review. It returns nil and a reason (logged as "full
// re-review: ...") whenever the carry cannot be proven: not a fix round, an
// answer round, untrusted config, a missing, foreign, or invalid previous
// coverage record, any base movement, a previous head the current head does
// not descend from, an open finding without a file anchor, or nothing left to
// carry. Every git or DB error falls back too; none is ever turned into a
// carry. A nil plan with an empty reason means the round is not a post-fix
// re-review at all.
func planDeltaRereview(sctx *pipeline.StepContext, baseSHA string, reviewable []string) (*deltaRereview, string) {
	if !sctx.Fixing || sctx.CoverageContinuation != nil {
		return nil, ""
	}
	if sctx.FinalizingAnswers {
		return nil, "an answer round re-adjudicates its whole pass"
	}
	if sctx.Config == nil || strings.TrimSpace(sctx.Config.TrustedConfigSHA) == "" {
		return nil, "no trusted config to bind the previous round's coverage to"
	}
	if sctx.DB == nil || sctx.StepResultID == "" || sctx.Run == nil {
		return nil, "no previous review round to carry coverage from"
	}
	rounds, err := sctx.DB.GetRoundsByStep(sctx.StepResultID)
	if err != nil || len(rounds) == 0 {
		return nil, "no previous review round to carry coverage from"
	}
	source := rounds[len(rounds)-1]
	if source.FindingsJSON == nil {
		return nil, "the previous review round recorded no coverage"
	}
	prior, err := types.ParseFindingsJSON(*source.FindingsJSON)
	if err != nil {
		return nil, "the previous review round's record is unreadable"
	}
	scope := prior.ReviewCoverageScope
	if scope == nil || scope.Version != 1 || strings.TrimSpace(scope.HeadSHA) == "" || len(prior.ReviewedPaths) == 0 {
		return nil, "the previous review round recorded no coverage"
	}
	if scope.RunID != sctx.Run.ID || scope.StepResultID != sctx.StepResultID {
		return nil, "the previous coverage record belongs to another run or step"
	}
	if scope.TrustedConfigSHA != sctx.Config.TrustedConfigSHA {
		return nil, "the trusted config changed since the previous review round"
	}
	if scope.RunBaseSHA != sctx.Run.BaseSHA || scope.BaseSHA != baseSHA {
		return nil, "the base moved since the previous review round"
	}
	if hasInvalidReviewedPath(prior.ReviewedPaths) {
		return nil, "the previous coverage record holds an invalid entry"
	}
	if _, err := git.Run(sctx.Ctx, sctx.WorkDir, "merge-base", "--is-ancestor", scope.HeadSHA, "HEAD"); err != nil {
		return nil, "the current head does not descend from the head the previous round reviewed"
	}
	// On a supervisor-authorized extra fix round, the executor scopes
	// pendingVerificationIDs strictly to the named findings in
	// sctx.PreviousFindings; unselected leftover findings stay in the
	// outstanding set untouched and cannot be cleared by carried coverage, so
	// anchor only on the named findings and the files this fix actually touched.
	var anchored map[string]bool
	var ok bool
	if sctx.ExtraFixRound != nil {
		anchored, ok = openFindingFiles(Findings{}, sctx.PreviousFindings)
	} else {
		anchored, ok = openFindingFiles(prior, sctx.PreviousFindings, sctx.DeferredFindings, sctx.CarriedFindings)
	}
	if !ok {
		return nil, "an open finding has no file anchor"
	}
	// The worktree diff, like the fix round's own changed-file list, so an
	// uncommitted fixer edit counts as touched.
	out, err := git.Run(sctx.Ctx, sctx.WorkDir, "diff", "--name-only", "-z", "--no-renames", scope.HeadSHA)
	if err != nil {
		return nil, "cannot list the files the fix changed"
	}
	touched := normalizedPathSet(changedPathList(out))
	certified := normalizedPathSet(scope.Paths)
	covered := make(map[string]bool, len(prior.ReviewedPaths))
	for _, p := range prior.ReviewedPaths {
		if n := normalizeReviewedPath(p); certified[n] {
			covered[n] = true
		}
	}
	plan := &deltaRereview{fromHead: scope.HeadSHA}
	for _, p := range reviewable {
		n := normalizeReviewedPath(p)
		if n != "" && covered[n] && !touched[n] && !anchored[n] {
			plan.carried = append(plan.carried, p)
		} else {
			plan.asked = append(plan.asked, p)
		}
	}
	if len(plan.carried) == 0 {
		return nil, "every reviewable file changed or carries an open finding"
	}
	return plan, ""
}

// dropTouched moves every carried path the given change touched back to the
// asked set. A review turn's own inline fix commit is such a change: the
// carried certification predates it.
func (d *deltaRereview) dropTouched(changed []string) {
	touched := normalizedPathSet(changed)
	kept := d.carried[:0]
	for _, p := range d.carried {
		if touched[normalizeReviewedPath(p)] {
			d.asked = append(d.asked, p)
			continue
		}
		kept = append(kept, p)
	}
	d.carried = kept
}

// openFindingFiles returns the normalized files every open or selected finding
// names: the previous round's stored outstanding set plus the fix round's
// selection, its unselected remainder, and an answer round's carried set. ok
// is false when any of them cannot be read or names no file. Pipeline notices
// and review questions carry no code anchor by design and are skipped: a
// question is resolved by its answer, never by coverage.
func openFindingFiles(prior Findings, raws ...string) (map[string]bool, bool) {
	files := map[string]bool{}
	add := func(items []Finding) bool {
		for _, f := range items {
			if f.Category == types.FindingCategoryReviewQuestion || isPipelineReviewNotice(f.ID) {
				continue
			}
			n := normalizeReviewedPath(f.File)
			if n == "" {
				return false
			}
			files[n] = true
		}
		return true
	}
	if !add(prior.Items) {
		return nil, false
	}
	for _, raw := range raws {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		parsed, err := types.ParseFindingsJSON(raw)
		if err != nil || !add(parsed.Items) {
			return nil, false
		}
	}
	return files, true
}

func isPipelineReviewNotice(id string) bool {
	switch id {
	case types.FindingIDReviewFixRoundsExhausted, types.FindingIDReviewRoundCapNotes, types.FindingIDReviewCarried, types.FindingIDGatePolicyNotes, pipeline.ReviewQuestionsUnreadableFindingID:
		return true
	}
	return false
}

func normalizedPathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		if n := normalizeReviewedPath(p); n != "" {
			set[n] = true
		}
	}
	return set
}

// deltaRereviewSection tells the reviewer what the round is held to. It
// follows the coverage checklist, which on a delta round lists only the asked
// files.
func deltaRereviewSection(d *deltaRereview) string {
	return deltaRereviewSectionFor(d, nil)
}

func deltaRereviewSectionFor(d *deltaRereview, extra *db.ReviewExtraFixRound) string {
	var b strings.Builder
	b.WriteString("\nPost-fix re-review (delta-scoped):\n")
	if extra != nil {
		fmt.Fprintf(&b, "- This re-review checks a supervisor-authorized extra fix round scoped strictly to finding(s) %s.\n", strings.Join(extra.FindingIDs, ", "))
		fmt.Fprintf(&b, "- The previous review round already read and certified %d other changed file(s) that this fix (%s..HEAD, plus any uncommitted change) did not touch and that those named finding(s) do not anchor. The pipeline carries that coverage forward: do not re-read those files to certify them again, and do not re-review or re-raise unselected leftover findings outside this fix.\n", len(d.carried), d.fromHead)
		fmt.Fprintf(&b, "- Verify only this fix: read `git diff %s` and confirm the named finding(s) are resolved at every site they named, without breaking the ordinary path, a caller, or a sibling site. Judge only the file(s) listed above.\n", d.fromHead)
	} else {
		fmt.Fprintf(&b, "- The previous review round already read and certified %d other changed file(s) that the fix (%s..HEAD, plus any uncommitted change) did not touch and that no open finding names. The pipeline carries that coverage forward: do not re-read those files to certify them again.\n", len(d.carried), d.fromHead)
		fmt.Fprintf(&b, "- Verify the fix: read `git diff %s` and confirm each previous finding is resolved at every site it named, without breaking the ordinary path, a caller, or a sibling site. Then judge every file listed above, including the ones carrying open findings.\n", d.fromHead)
	}
	b.WriteString("- The full branch diff against the base commit stays available as context: open an unchanged file when tracing a caller or an invariant of a listed file needs it, and report a defect you find there as usual.\n")
	return b.String()
}
