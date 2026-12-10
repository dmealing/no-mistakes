package triage

import (
	"fmt"
	"strconv"
)

// ReviewClass is which first review a change gets: the cheap one, or the
// strong one that costs about three times as much at the same size.
type ReviewClass string

const (
	ReviewCheap  ReviewClass = "cheap"
	ReviewStrong ReviewClass = "strong"
)

// StrongReviewLimit is the effective strong-review line threshold: lines when
// positive (the global strong_review_lines), else DefaultStrongReviewLines.
func StrongReviewLimit(lines int) int {
	if lines > 0 {
		return lines
	}
	return DefaultStrongReviewLines
}

// ReviewFor is the review class of a change whose effective tier (after the
// repository's own script and the risk-path lift) is tier: strong on any risk
// path, or for CODE over the strong-review threshold (StrongReviewLimit of
// strongLines; 0 is the default); cheap otherwise. It is the one owner of
// that rule; the agent wrapper reads it from the `review:` line of `axi
// triage`.
func ReviewFor(tier Tier, c Change, strongLines int) ReviewClass {
	if tier == TierRisk || len(c.RiskPaths) > 0 {
		return ReviewStrong
	}
	if tier == TierCode && c.ProductionLines > StrongReviewLimit(strongLines) {
		return ReviewStrong
	}
	return ReviewCheap
}

// GateSkipLines is the most production lines a cheap-review CODE change may
// have and still need no gate run.
const GateSkipLines = 100

// GateFor is the `gate:` value of a triage report: skip when the change is a
// DOCS or TEST tier, or CODE with a cheap review, at most GateSkipLines
// production lines and no dependency manifest or lockfile; run otherwise. A
// risk path makes the review strong, so it always runs. It is advice for the
// caller's ship rule; triage never skips the gate itself.
func GateFor(tier Tier, c Change, strongLines int) string {
	switch {
	case tier == TierDocs, tier == TierTest:
		return "skip"
	case tier == TierCode && ReviewFor(tier, c, strongLines) == ReviewCheap && c.ProductionLines <= GateSkipLines && !touchesDependencies(c):
		return "skip"
	}
	return "run"
}

func touchesDependencies(c Change) bool {
	for _, f := range c.Files {
		if IsDependencyManifest(f) {
			return true
		}
	}
	return false
}

// ReviewLine is the `review:` value of a triage report: the class, why, and
// how much room the change leaves before the next limit.
func ReviewLine(tier Tier, c Change, strongLines int) string {
	lines := c.ProductionLines
	if ReviewFor(tier, c, strongLines) == ReviewCheap {
		limit := StrongReviewLimit(strongLines)
		if lines > limit {
			return fmt.Sprintf("cheap - %s tier; %s production lines", tier, GroupDigits(lines))
		}
		return fmt.Sprintf("cheap - %s of %s production lines, no risk path; room for %s more", GroupDigits(lines), GroupDigits(limit), GroupDigits(limit-lines))
	}
	why := ""
	if len(c.RiskPaths) > 0 {
		why = fmt.Sprintf("risk path %s (1 of %d); ", c.RiskPaths[0], len(c.RiskPaths))
	}
	size := GroupDigits(lines) + " production lines"
	switch {
	case lines > MaxBundleLines:
		return fmt.Sprintf("strong - %s%s; over the %s-line bundle limit", why, size, GroupDigits(MaxBundleLines))
	case lines > StrongBundleLines:
		return fmt.Sprintf("strong - %s%s; past %s, room to %s", why, size, GroupDigits(StrongBundleLines), GroupDigits(MaxBundleLines))
	default:
		return fmt.Sprintf("strong - %s%s; room to %s", why, size, GroupDigits(StrongBundleLines))
	}
}

// GroupDigits writes n with thousands separators: 1240 -> "1,240".
func GroupDigits(n int) string {
	s := strconv.Itoa(n)
	neg := ""
	if n < 0 {
		neg, s = "-", s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return neg + s
}
