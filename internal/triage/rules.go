package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
)

// Rule names a reason the pre-run check stops a new run.
type Rule string

const (
	// RuleHold: a fleet-wide hold on new runs is active. It cannot be
	// overridden here; the daemon refuses the run too.
	RuleHold Rule = "hold"
	// RuleInValidationConflict: the branch conflicts with a branch of the
	// same project that is in validation, so one of the two runs is wasted.
	RuleInValidationConflict Rule = "in-validation-conflict"
	// RuleThirdBranch: two other branches of the project are already in
	// validation; this one would be the third.
	RuleThirdBranch Rule = "third-branch"
	// RuleSmallWithSibling: a small change while a sibling branch of the
	// project is in validation - it should ride with a sibling lane.
	RuleSmallWithSibling Rule = "small-change-with-sibling"
	// RuleBundleOverLimit: a pool of separate fixes over MaxBundleLines
	// production lines. A large coherent change (fewer fix commits) is never
	// stopped for its size.
	RuleBundleOverLimit Rule = "bundle-over-limit"
	// RuleHeldSibling: a fix held with `axi triage --hold` fits this branch
	// (a top-level directory in common, the same review class, and their
	// combined size inside that class's limit): fold it into this run.
	RuleHeldSibling Rule = "held-sibling"
)

// Bundle-shape thresholds. A note never stops a run; only bundle-over-limit
// does.
const (
	// justOverCheapBand is how far past the strong-review threshold the
	// "just over the cheap limit" band reaches.
	justOverCheapBand = 150
	// fixCommitsForNote and fixCommitsForStop are how many commits whose
	// subject starts with "fix" make a change a bundle of fixes.
	fixCommitsForNote = 2
	fixCommitsForStop = 3
)

// NoteRule names advice about a change's bundle shape. It never stops a run
// and never changes an exit code.
type NoteRule string

const (
	// NoteRiskPathInSmallChange: a small change whose minor part sits on a
	// risk path, which moves all of it to the strong review.
	NoteRiskPathInSmallChange NoteRule = "risk-path-in-small-change"
	// NoteJustOverCheapLimit: a bundle of fixes just over the cheap-review
	// limit, which two bundles under it would each stay within.
	NoteJustOverCheapLimit NoteRule = "just-over-cheap-limit"
)

// Note is one piece of bundle-shape advice.
type Note struct {
	Rule   NoteRule
	Detail string
}

// Stop is one rule that stops the run.
type Stop struct {
	Rule   Rule
	Detail string
}

// Overridable reports whether a stated reason may override the stop.
func (s Stop) Overridable() bool { return s.Rule != RuleHold }

// Input is what one check needs.
type Input struct {
	// Dir is the checkout; Head the commit to validate; Branch its name.
	Dir    string
	Head   string
	Branch string
	// Base is the commit or ref the change is measured from; empty leaves
	// the change unclassified (and the small-change rule unapplied).
	Base string
	// BaseRef is the ref the base branch is read from (origin/main); a
	// held fix of this project whose head is already in it has merged.
	BaseRef string
	// TierFor is the effective tier of the change (the repository's own
	// script, a risk-path lift); nil uses the built-in Change.Tier. The
	// review class the hold list matches on follows from it.
	TierFor func(Change) Tier
	// Paths, DB and Repo locate the run database and this checkout's
	// registration. DB nil skips every in-validation rule; Repo may be nil
	// for an unregistered checkout, which then matches by ProjectKey only.
	Paths      *paths.Paths
	DB         *db.DB
	Repo       *db.Repo
	ProjectKey string
	Now        time.Time
	// StrongReviewLines is the global strong_review_lines; 0 uses
	// DefaultStrongReviewLines.
	StrongReviewLines int
}

// Result is the full set of facts and the verdict.
type Result struct {
	Hold         *Hold
	Change       *Change
	ChangeErr    error
	Lanes        []Lane
	LanesErr     error
	Conflicts    []Conflict
	Unchecked    []string
	ConflictsErr error
	Stops        []Stop
	Notes        []Note
	// StrongReviewLines is the effective strong-review threshold the
	// review class was decided with.
	StrongReviewLines int
	// Tier and Review are the change's effective tier and review class
	// (set when Change is).
	Tier   Tier
	Review ReviewClass
	// Held are the other branches of this project held with
	// `axi triage --hold`, oldest first; OwnHold is this branch's own hold;
	// Fitting are the held fixes that fit this branch together, picked
	// oldest first while this branch plus the fixes picked so far stay
	// inside the class limit (HoldFits); Folded are the held fixes whose
	// head is already in this branch, which drop out when its run starts.
	Held    []BundleHold
	OwnHold *BundleHold
	Fitting []BundleHold
	Folded  []BundleHold
	HeldErr error
}

// Overridable reports whether every stop may be overridden with a reason.
func (r Result) Overridable() bool {
	for _, s := range r.Stops {
		if !s.Overridable() {
			return false
		}
	}
	return true
}

// StopRules lists the stop rules in order.
func (r Result) StopRules() []string {
	out := make([]string, 0, len(r.Stops))
	for _, s := range r.Stops {
		out = append(out, string(s.Rule))
	}
	return out
}

// Check gathers the facts that decide whether a new run may start and applies
// the stop rules. It reads the hold file, the hold list, the run database,
// and git (test merges write their objects to a throwaway directory); its one
// write drops the hold-list entries that have dropped out (LiveBundleHolds). An error
// reading one fact is recorded on the result and that rule is not applied;
// the run is never stopped on a fact that could not be read, except the hold,
// which fails closed.
func Check(ctx context.Context, in Input) Result {
	res := Result{StrongReviewLines: StrongReviewLimit(in.StrongReviewLines)}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	if in.Paths != nil {
		res.Hold, _ = ReadHold(in.Paths.Root(), now)
	}
	if in.Base != "" {
		risk, err := RiskPatterns(in.Dir)
		if err == nil {
			var c Change
			c, err = DiffChange(ctx, in.Dir, in.Base, in.Head, risk)
			if err == nil {
				res.Change = &c
			}
		}
		res.ChangeErr = err
	}
	if res.Change != nil {
		res.Tier = res.Change.Tier
		if in.TierFor != nil {
			res.Tier = in.TierFor(*res.Change)
		}
		res.Review = ReviewFor(res.Tier, *res.Change, res.StrongReviewLines)
	}
	if in.Paths != nil && in.ProjectKey != "" {
		live, _, err := LiveBundleHolds(ctx, LiveHoldsOptions{Root: in.Paths.Root(), DB: in.DB, Dir: in.Dir, Key: in.ProjectKey, BaseRef: in.BaseRef, Persist: true})
		res.HeldErr = err
		me := ShortBranch(in.Branch)
		for _, h := range live {
			if h.Repository != in.ProjectKey {
				continue
			}
			if h.Branch == me {
				own := h
				res.OwnHold = &own
				continue
			}
			if h.Head != "" && in.Head != "" && isAncestor(ctx, in.Dir, h.Head, in.Head) {
				res.Folded = append(res.Folded, h)
				continue
			}
			res.Held = append(res.Held, h)
		}
		if c := res.Change; c != nil && len(c.Files) > 0 {
			total := c.ProductionLines
			for _, h := range res.Held {
				if HoldFits(h, c.Dirs, res.Review, total) {
					res.Fitting = append(res.Fitting, h)
					total += h.ProductionLines
				}
			}
		}
	}
	if in.DB != nil && in.Paths != nil {
		res.Lanes, res.LanesErr = LanesInValidation(in.DB, in.Paths, in.ProjectKey, in.Repo, in.Branch)
		if targets, dirs := LaneTargets(res.Lanes); len(targets) > 0 {
			res.Conflicts, res.Unchecked, res.ConflictsErr = MergeConflicts(ctx, in.Dir, in.Head, targets, dirs)
		}
	}
	res.Stops = Evaluate(res)
	res.Notes = Notes(res)
	return res
}

// Evaluate applies the stop rules to gathered facts.
func Evaluate(res Result) []Stop {
	var stops []Stop
	if res.Hold != nil {
		stops = append(stops, Stop{Rule: RuleHold, Detail: "new validation runs are on hold: " + res.Hold.String()})
	}
	for _, c := range res.Conflicts {
		if c.Kind != ConflictInValidation {
			continue
		}
		stops = append(stops, Stop{Rule: RuleInValidationConflict, Detail: fmt.Sprintf("conflicts with %s in %s: fold the two branches into one, or wait until that run finishes", c.Label, strings.Join(c.Files, ", "))})
	}
	if len(res.Lanes) > MaxOtherBranchesInValidation {
		stops = append(stops, Stop{Rule: RuleThirdBranch, Detail: fmt.Sprintf("%d other branches of this project are in validation (%s): this would be branch %d; bundle it into one of them or wait", len(res.Lanes), laneNames(res.Lanes), len(res.Lanes)+1)})
	}
	if res.Change != nil && res.Change.Small() && len(res.Lanes) > 0 {
		stops = append(stops, Stop{Rule: RuleSmallWithSibling, Detail: fmt.Sprintf("small change (%d production lines, %d or fewer) while %s of this project is in validation: hold it with `axi triage --hold`, or ride with the sibling", res.Change.ProductionLines, SmallChangeLines, laneNames(res.Lanes))})
	}
	if c := res.Change; c != nil && c.ProductionLines > MaxBundleLines && c.FixCommits >= fixCommitsForStop {
		stops = append(stops, Stop{Rule: RuleBundleOverLimit, Detail: fmt.Sprintf("pool of %d separate fixes, %s production lines: pools over %s cost 1.7 times a single change that size and 22%% needed a third run; move a fix to another bundle", c.FixCommits, GroupDigits(c.ProductionLines), GroupDigits(MaxBundleLines))})
	}
	if len(res.Fitting) > 0 {
		names := make([]string, 0, len(res.Fitting))
		for _, h := range res.Fitting {
			names = append(names, fmt.Sprintf("%s (%s lines)", h.Branch, GroupDigits(h.ProductionLines)))
		}
		stops = append(stops, Stop{Rule: RuleHeldSibling, Detail: fmt.Sprintf("fold %s into this run, or override", strings.Join(names, ", "))})
	}
	return stops
}

// Notes applies the bundle-shape advice to gathered facts. Notes never stop a
// run.
func Notes(res Result) []Note {
	c := res.Change
	if c == nil {
		return nil
	}
	limit := StrongReviewLimit(res.StrongReviewLines)
	var notes []Note
	if c.ProductionLines <= SmallChangeLines && len(c.RiskPaths) > 0 && 2*c.RiskLines < c.ProductionLines && c.FixCommits >= fixCommitsForNote {
		notes = append(notes, Note{Rule: NoteRiskPathInSmallChange, Detail: fmt.Sprintf("%d lines on a risk path move all %d lines of this pool of %d separate fixes to the strong review: pool the risk-path fix with other strong-review work.", c.RiskLines, c.ProductionLines, c.FixCommits)})
	}
	if len(c.RiskPaths) == 0 && c.ProductionLines > limit && c.ProductionLines <= limit+justOverCheapBand && c.FixCommits >= fixCommitsForNote {
		notes = append(notes, Note{Rule: NoteJustOverCheapLimit, Detail: fmt.Sprintf("this pool of %d separate fixes is %s lines over the cheap-review limit: move a fix to another bundle to get under %s.", c.FixCommits, GroupDigits(c.ProductionLines-limit), GroupDigits(limit))})
	}
	return notes
}

func laneNames(lanes []Lane) string {
	names := make([]string, 0, len(lanes))
	for _, l := range lanes {
		names = append(names, l.Branch)
	}
	return strings.Join(names, ", ")
}

// OverrideLogName is the append-only record of overridden stops, one JSON
// object per line, under the no-mistakes home.
const OverrideLogName = "triage-overrides.ndjson"

// OverrideRecord is one run started over the check's stops.
type OverrideRecord struct {
	At      string   `json:"at"`
	RepoID  string   `json:"repo_id,omitempty"`
	Branch  string   `json:"branch"`
	HeadSHA string   `json:"head_sha"`
	RunID   string   `json:"run_id,omitempty"`
	Rules   []string `json:"rules"`
	Reason  string   `json:"reason"`
}

// RecordOverride appends rec to the override log under root.
func RecordOverride(root string, rec OverrideRecord) error {
	if rec.At == "" {
		rec.At = time.Now().UTC().Format(time.RFC3339)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, OverrideLogName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
