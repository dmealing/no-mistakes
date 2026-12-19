package pipeline

import (
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// TestApprovalFailure names the failure an approval at a Test gate would
// waive, or returns "" when the gate holds none: a failed configured test
// command, a no-go live-validation verdict, or any unfixed error finding. An
// unreadable payload is itself such a failure, so the rule fails closed.
//
// Approving over one of these needs a non-empty, operator-supplied reason
// and is never sent by an automatic resolver (--yes, the TUI's yolo mode,
// gate_policy: safe_auto); see testApprovalRefusal. It is not a hard refusal:
// a scoped, reasoned waiver is still a legitimate decision.
func TestApprovalFailure(step types.StepName, findingsJSON string) string {
	if step != types.StepTest || strings.TrimSpace(findingsJSON) == "" {
		return ""
	}
	findings, err := types.ParseFindingsJSON(findingsJSON)
	if err != nil {
		return "the Test gate's findings could not be read"
	}
	for _, item := range findings.Items {
		if item.Category == types.FindingCategoryTestCommand {
			return "the configured test command failed"
		}
	}
	if findings.Verdict == types.TestVerdictNoGo {
		return "the live-validation verdict is no-go"
	}
	for _, item := range findings.Items {
		if item.Severity == types.FindingSeverityError {
			if item.ID != "" {
				return fmt.Sprintf("error finding %s is unfixed", item.ID)
			}
			return "an error finding is unfixed"
		}
	}
	return ""
}

// testApprovalRefusal refuses an approval at a Test gate that would waive a
// failure (TestApprovalFailure) when it came from an automatic resolver or
// carries no reason. The gate stays parked for fix, a reasoned approval,
// skip, or abort.
func testApprovalRefusal(step types.StepName, action types.ApprovalAction, findingsJSON, approvalReason string, origin types.ResponseOrigin) *RespondRefusal {
	if action != types.ActionApprove {
		return nil
	}
	failure := TestApprovalFailure(step, findingsJSON)
	if failure == "" {
		return nil
	}
	const explicit = "approve explicitly with `no-mistakes axi respond --step test --action approve --reason \"<why this failure is waived>\"`"
	if origin == types.ResponseOriginAutoYes {
		return &RespondRefusal{
			Message: fmt.Sprintf("cannot automatically approve test: %s", failure),
			Help:    "An automatic resolver never approves over a Test failure. Use fix to repair it, or " + explicit + ", or skip or abort.",
		}
	}
	if strings.TrimSpace(approvalReason) == "" {
		return &RespondRefusal{
			Message: fmt.Sprintf("approving test over a failure needs a reason: %s", failure),
			Help:    "Use fix to repair it, or " + explicit + ", or skip or abort.",
		}
	}
	return nil
}
