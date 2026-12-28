package pipeline

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// ExtraFixRoundAuthorization carries a supervisor's explicit authorization for
// one additional Review fix round after review.max_fix_rounds is reached.
type ExtraFixRoundAuthorization struct {
	AuthorizedBy string
	Reason       string
}

// HasReviewFixRoundLimit identifies an exhausted Review budget. Automatic
// resolvers must leave this gate for an explicit decision, never approve it.
func HasReviewFixRoundLimit(raw string) bool {
	return hasFindingID(raw, types.FindingIDReviewFixRoundsExhausted)
}

func reviewFixRoundCount(rounds []*db.StepRound) int {
	count := 0
	for _, round := range rounds {
		if round.IsFixRound() {
			count++
		}
	}
	return count
}

func (e *Executor) reviewFixRoundLimit(stepID string) (int, error) {
	_, limit, err := e.reviewFixRoundBudget(stepID)
	return limit, err
}

func (e *Executor) reviewFixRoundBudget(stepID string) (string, int, error) {
	step, err := e.db.GetStepResult(stepID)
	if err != nil {
		return "", 0, err
	}
	if step == nil {
		return "", 0, fmt.Errorf("Review step not found")
	}
	// An active step from before the feature was unbounded. A config edit
	// must not retroactively impose a limit on it during recovery.
	if step.ReviewMaxFixRounds == nil {
		return step.RunID, 0, nil
	}
	if *step.ReviewMaxFixRounds < 0 {
		return "", 0, fmt.Errorf("invalid pinned Review fix-round limit")
	}
	return step.RunID, *step.ReviewMaxFixRounds, nil
}

func reviewFixRoundLimitMessage(used, limit int) string {
	return reviewFixRoundLimitMessageWithExtra(used, limit, false)
}

func reviewFixRoundLimitMessageWithExtra(used, limit int, extraUsed bool) string {
	if extraUsed {
		total := limit + 1
		if used > total {
			total = used
		}
		return fmt.Sprintf("fix_rounds_exhausted: Review used %d/%d fix rounds (%d configured + 1 supervisor-authorized extra round); no further fix rounds allowed; the gate remains parked with its remaining findings", used, total, limit)
	}
	return fmt.Sprintf("fix_rounds_exhausted: Review used %d/%d fix rounds; the gate remains parked with its remaining findings", used, limit)
}

// ExtraFixRoundCommandTemplate is the exact supervisor-authorized extra fix
// round command shown in help text and new-run hints.
const ExtraFixRoundCommandTemplate = `no-mistakes axi respond --run <run-id> --action fix --allow-extra-fix-round --authorized-by <who> --reason "<why>" --findings <id1,id2>`

func extraFixRoundCommandHelp() string {
	return "Authorize one scoped extra fix round: `" + ExtraFixRoundCommandTemplate + "`"
}

func reviewFixRoundLimitRefusal(used, limit int, gateFindings string, extraUsed bool) *RespondRefusal {
	choices := "explicitly approve, skip, or abort"
	protected := "Approve is also rejected because this gate holds a protected-path refusal: skip this step or abort the run."
	if HasIntentConformanceRefusal(gateFindings) {
		choices = "correct the intent with `--action correct-intent` or abort (the intent-conformance finding rejects approve and skip)"
		protected = "Approve and Skip are also rejected because this gate holds a protected-path refusal and an intent-conformance finding: abort the run."
	}
	help := "Inspect the remaining findings and " + choices + ", or have a supervisor authorize one scoped extra fix round: `" + ExtraFixRoundCommandTemplate + "`. A new run gets a new budget; changing config does not extend this run."
	if extraUsed {
		help = "The one supervisor-authorized extra fix round for this run has already been used. Inspect the remaining findings and " + choices + ". A new run gets a new budget; changing config does not extend this run."
	}
	if HasProtectedPathRefusal(gateFindings) {
		help = protected + " A new run gets a new budget; changing config does not extend this run."
	}
	return &RespondRefusal{Message: reviewFixRoundLimitMessageWithExtra(used, limit, extraUsed), Help: help}
}

func validateExtraFixRoundRequest(step types.StepName, action types.ApprovalAction, origin types.ResponseOrigin, extra *ExtraFixRoundAuthorization, findingIDs []string, addedFindings []types.Finding) error {
	if extra == nil {
		return nil
	}
	if step != types.StepReview || action != types.ActionFix {
		return fmt.Errorf("an extra fix round applies only to a parked Review fix response")
	}
	if origin == types.ResponseOriginAutoYes {
		return &RespondRefusal{
			Message: "an extra Review fix round cannot be requested automatically; it requires explicit supervisor authorization",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	if strings.TrimSpace(extra.AuthorizedBy) == "" {
		return &RespondRefusal{
			Message: "an extra Review fix round requires --authorized-by naming who authorized it",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	if strings.TrimSpace(extra.Reason) == "" {
		return &RespondRefusal{
			Message: "an extra Review fix round requires --reason explaining why it is authorized",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	if len(addedFindings) > 0 {
		return &RespondRefusal{
			Message: "an extra Review fix round cannot add new findings; name existing open finding IDs in --findings",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	if len(uniqueNonEmpty(findingIDs)) == 0 {
		return &RespondRefusal{
			Message: "an extra Review fix round requires --findings naming at least one open finding ID to fix",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	return nil
}

// splitExtraFixResponse validates a supervisor-authorized extra fix round
// against the parked Review gate. Unlike an ordinary fix response, callers
// name only the specific open finding IDs to fix in --findings; remaining
// non-named open findings stay unselected/ignored and remain recorded for the
// PR text without requiring the caller to enumerate them (or pipeline notices)
// in --ignore.
func splitExtraFixResponse(gateFindingsJSON string, rounds []*db.StepRound, findingIDs, ignoreFindingIDs []string) (RespondDispositions, error) {
	if strings.TrimSpace(gateFindingsJSON) == "" {
		return RespondDispositions{}, &RespondRefusal{
			Message: "the gate has no open findings to fix in an extra fix round",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	parsed, err := types.ParseFindingsJSON(gateFindingsJSON)
	if err != nil {
		return RespondDispositions{}, &RespondRefusal{
			Message: "the gate's findings could not be read, so the response was not recorded",
			Help:    fixResponseUnreadableHelp,
		}
	}
	gateOrder := make([]string, 0, len(parsed.Items))
	gateByID := make(map[string]types.Finding, len(parsed.Items))
	inGate := make(map[string]bool, len(parsed.Items))
	for _, item := range parsed.Items {
		if item.ID == "" || inGate[item.ID] {
			continue
		}
		inGate[item.ID] = true
		gateByID[item.ID] = item
		gateOrder = append(gateOrder, item.ID)
	}

	fixed := uniqueNonEmpty(findingIDs)
	if len(fixed) == 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message: "an extra Review fix round requires --findings naming at least one open finding ID to fix",
			Help:    extraFixRoundCommandHelp(),
		}
	}
	ignored := uniqueNonEmpty(ignoreFindingIDs)

	if unknown := idsOutside(fixed, inGate); len(unknown) > 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message: fmt.Sprintf("%s not shown at this gate", strings.Join(unknown, ",")),
			Help:    extraFixRoundCommandHelp(),
		}
	}
	var nonFixable []string
	for _, id := range fixed {
		item := gateByID[id]
		if IsReservedFindingID(id) || item.Category == types.FindingCategoryReviewQuestion {
			nonFixable = append(nonFixable, id)
		}
	}
	if len(nonFixable) > 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message: fmt.Sprintf("%s cannot be selected for an extra fix round: name open review finding IDs", strings.Join(nonFixable, ",")),
			Help:    extraFixRoundCommandHelp(),
		}
	}
	if unknown := idsOutside(ignored, inGate); len(unknown) > 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message: fmt.Sprintf("%s not shown at this gate", strings.Join(unknown, ",")),
			Help:    extraFixRoundCommandHelp(),
		}
	}

	fixSet := make(map[string]bool, len(fixed))
	for _, id := range fixed {
		fixSet[id] = true
	}
	ignoreSet := make(map[string]bool, len(ignored))
	for _, id := range ignored {
		ignoreSet[id] = true
	}
	var both []string
	for _, id := range gateOrder {
		if fixSet[id] && ignoreSet[id] {
			both = append(both, id)
		}
	}
	if len(both) > 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message: fmt.Sprintf("%s listed in both --findings and --ignore", strings.Join(both, ",")),
			Help:    extraFixRoundCommandHelp(),
		}
	}

	chosenToFix := earlierChosenToFixIDs(rounds, gateFindingsJSON)
	var reversals []string
	for _, id := range gateOrder {
		if ignoreSet[id] && chosenToFix[id] {
			reversals = append(reversals, id)
		}
	}
	if len(reversals) > 0 {
		return RespondDispositions{}, &RespondRefusal{
			Message:            fmt.Sprintf("%s already chosen to fix in an earlier round of this step", strings.Join(reversals, ",")),
			DeclinedEarlierFix: reversals,
			Help:               fixResponseRevertHelp,
		}
	}

	decided := earlierUserDecisionIDs(rounds, gateFindingsJSON)
	allIgnored := append([]string(nil), ignored...)
	for _, id := range gateOrder {
		if fixSet[id] || ignoreSet[id] || decided[id] {
			continue
		}
		item := gateByID[id]
		if IsReservedFindingID(id) || item.Category == types.FindingCategoryReviewQuestion {
			continue
		}
		allIgnored = append(allIgnored, id)
	}

	dispositions := RespondDispositions{
		Fixed:   idsInPayloadOrder(fixed, gateOrder),
		Ignored: idsInPayloadOrder(allIgnored, gateOrder),
	}
	for _, id := range gateOrder {
		if decided[id] && !fixSet[id] && !ignoreSet[id] {
			dispositions.Kept = append(dispositions.Kept, id)
		}
	}
	return dispositions, nil
}

// RunEndedAtReviewRoundLimit reports whether a terminal run reached the Review
// fix-round limit with findings remaining (either aborted/failed at
// fix_rounds_exhausted or completed after review-fix-rounds-exhausted or
// round_cap at the pinned max_fix_rounds limit). Clean final reviews with zero
// remaining findings return false.
func RunEndedAtReviewRoundLimit(database *db.DB, run *db.Run) bool {
	if database == nil || run == nil || !run.Status.Terminal() {
		return false
	}
	steps, err := database.GetStepsByRun(run.ID)
	if err != nil {
		return false
	}
	for _, sr := range steps {
		if sr == nil || sr.StepName != types.StepReview {
			continue
		}
		if sr.FindingsJSON != nil && HasReviewFixRoundLimit(*sr.FindingsJSON) {
			return true
		}
		rounds, err := database.GetRoundsByStep(sr.RoundsStepID())
		if err != nil || len(rounds) == 0 {
			return false
		}
		latest := rounds[len(rounds)-1]
		if latest.FindingsJSON != nil && HasReviewFixRoundLimit(*latest.FindingsJSON) {
			return true
		}
		if sr.ReviewMaxFixRounds != nil && *sr.ReviewMaxFixRounds > 0 && reviewFixRoundCount(rounds) >= *sr.ReviewMaxFixRounds {
			if sr.FindingsJSON != nil && findingsCount(*sr.FindingsJSON) > 0 {
				return true
			}
			if latest.FindingsJSON != nil && findingsCount(*latest.FindingsJSON) > 0 {
				return true
			}
		}
		return false
	}
	return false
}

func appendReviewFixRoundLimit(raw string, used, limit int) (string, error) {
	return appendReviewFixRoundLimitWithExtra(raw, used, limit, false)
}

func appendReviewFixRoundLimitWithExtra(raw string, used, limit int, extraUsed bool) (string, error) {
	findings, err := types.ParseFindingsJSON(raw)
	if err != nil {
		return "", err
	}
	findings.Items = append(findings.Items, types.Finding{
		ID:          types.FindingIDReviewFixRoundsExhausted,
		Severity:    "warning",
		Action:      types.ActionAskUser,
		Description: reviewFixRoundLimitMessageWithExtra(used, limit, extraUsed),
	})
	return types.MarshalFindingsJSON(findings)
}

// reviewRoundCapReached reports whether a Review step has spent the global
// review.round_cap (0 = off): cap review rounds means at most cap-1 fix
// rounds, so the round after the last allowed fix is the final one. Answer,
// coverage-continuation, and intent rounds are not fix rounds and never
// count.
func reviewRoundCapReached(roundCap, fixRounds int) bool {
	return roundCap > 0 && fixRounds >= roundCap-1
}

// reviewRoundCapNotesAllowed reports whether a capped Review round may
// complete with its remaining findings recorded as notes. It never may while
// any remaining finding is an error or needs a person (ask-user, including an
// open question, an intent-conformance finding, a protected-path refusal, and
// the review.max_fix_rounds notice), or while the round's coverage record is
// incomplete: those keep parking at the existing gate, so the cap never
// silently passes an error or an unverified file.
func reviewRoundCapNotesAllowed(findingsJSON string, coverageComplete bool) bool {
	return coverageComplete && findingsCount(findingsJSON) > 0 &&
		!hasErrorFindingsJSON(findingsJSON) && !hasAskUserFindingsJSON(findingsJSON)
}

func reviewRoundCapNotesMessage(roundCap, remaining int) string {
	return fmt.Sprintf("review round cap reached (%d %s, review.round_cap): %d remaining %s left unresolved as %s (no further fix round)",
		roundCap, pluralize(roundCap, "round", "rounds"), remaining, pluralize(remaining, "finding", "findings"), pluralize(remaining, "note", "notes"))
}

// appendReviewRoundCapNotes marks the findings a capped Review completes on.
func appendReviewRoundCapNotes(raw string, roundCap int) (string, error) {
	findings, err := types.ParseFindingsJSON(raw)
	if err != nil {
		return "", err
	}
	findings.Items = append(findings.Items, types.Finding{
		ID:          types.FindingIDReviewRoundCapNotes,
		Severity:    types.FindingSeverityInfo,
		Action:      types.ActionNoOp,
		Description: reviewRoundCapNotesMessage(roundCap, len(findings.Items)),
	})
	return types.MarshalFindingsJSON(findings)
}
