package pipeline

import (
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// safeAutoFixStep reports the steps gate_policy: safe_auto grants one
// automatic fix round when their auto_fix budget is 0. Rebase and lint keep
// their own (now working) auto_fix budgets, and Document's analyzer is never
// auto-fixed.
func safeAutoFixStep(step types.StepName) bool {
	return step == types.StepReview || step == types.StepTest
}

// safeAutoCompleteStep reports the core steps whose mechanical leftovers
// gate_policy: safe_auto may record as notes. Custom gates, Rebase, Push, PR
// and CI keep their own gates.
func safeAutoCompleteStep(step types.StepName) bool {
	switch step {
	case types.StepReview, types.StepTest, types.StepDocument, types.StepLint:
		return true
	default:
		return false
	}
}

// gateNeedsHumanBeforeFix reports a gate that must park before any automatic
// fix round gate_policy: safe_auto would add: a refusal or a question only a
// person can settle. Ordinary ask-user findings do not block the round - they
// are deferred and never handed to the fixer - but these refusals mean the
// round itself is not safe to run.
func gateNeedsHumanBeforeFix(findingsJSON string) bool {
	return HasProtectedPathRefusal(findingsJSON) ||
		HasUnvalidatedWorkRefusal(findingsJSON) ||
		HasIntentConformanceRefusal(findingsJSON) ||
		HasUnansweredReviewQuestion(findingsJSON) ||
		HasUnreadableReviewQuestionHistory(findingsJSON) ||
		HasReviewFixRoundLimit(findingsJSON)
}

// safeAutoMayComplete reports whether gate_policy: safe_auto may complete a
// gate without the driving worker. It never may while the gate holds anything
// a person must decide: an error, an ask-user finding (including an open
// review question, intent-conformance finding, protected-path or
// unvalidated-work refusal, and the review.max_fix_rounds notice), a Test
// failure (a failed configured command, a no-go verdict, a non-zero exit), or
// incomplete Review coverage. An unreadable payload never completes.
func safeAutoMayComplete(step types.StepName, findingsJSON string, exitCode int, reviewCoverageComplete bool) bool {
	if !safeAutoCompleteStep(step) || exitCode != 0 || findingsCount(findingsJSON) == 0 {
		return false
	}
	if _, err := types.ParseFindingsJSON(findingsJSON); err != nil {
		return false
	}
	if step == types.StepReview && !reviewCoverageComplete {
		return false
	}
	if hasErrorFindingsJSON(findingsJSON) || hasAskUserFindingsJSON(findingsJSON) {
		return false
	}
	if gateNeedsHumanBeforeFix(findingsJSON) || TestApprovalFailure(step, findingsJSON) != "" {
		return false
	}
	return true
}

func gatePolicyNotesMessage(remaining int) string {
	return fmt.Sprintf("gate_policy safe_auto: %d remaining %s left unresolved as %s (no error, ask-user finding, refusal, or Test failure remained; completed without the driving worker)",
		remaining, pluralize(remaining, "finding", "findings"), pluralize(remaining, "note", "notes"))
}

// appendGatePolicyNotes marks the findings a safe_auto gate completes on.
func appendGatePolicyNotes(raw string) (string, error) {
	findings, err := types.ParseFindingsJSON(raw)
	if err != nil {
		return "", err
	}
	findings.Items = append(findings.Items, types.Finding{
		ID:          types.FindingIDGatePolicyNotes,
		Severity:    types.FindingSeverityInfo,
		Action:      types.ActionNoOp,
		Description: gatePolicyNotesMessage(len(findings.Items)),
	})
	return types.MarshalFindingsJSON(findings)
}
