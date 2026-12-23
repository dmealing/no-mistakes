package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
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
	// RuleThirdBranch: another branch of the project is already in
	// validation (strictly one branch per project is allowed; the rule name
	// stays "third-branch" for compatibility with existing callers and
	// triage-overrides.ndjson history).
	RuleThirdBranch Rule = "third-branch"
	// RuleBundleOverLimit: a branch of several tasks with more tasks than
	// bundle.max_tasks or more production lines than
	// bundle.max_production_lines. A single task is never stopped for its size.
	RuleBundleOverLimit Rule = "bundle-over-limit"
	// RuleHeldSibling: a fix held with `axi triage --hold` fits this branch
	// (a top-level directory in common, the same review class, and their
	// combined size and task count inside the bundle limits): fold it into
	// this run.
	RuleHeldSibling Rule = "held-sibling"
)

// Bundle-shape thresholds. A note never stops a run; only bundle-over-limit
// does.
const (
	// poolForNote is how many tasks (or separate fixes) make a pool the
	// risk-path note speaks about.
	poolForNote = 2
	// fixCommitsForStop is how many separate fix commits make a branch that
	// names no task a pool for the size limit. Subjects are only a guess at
	// tasks, so they never count toward bundle.max_tasks.
	fixCommitsForStop = 3
)

// NoteRule names advice about a change's bundle shape. It never stops a run
// and never changes an exit code.
type NoteRule string

const (
	// NoteRiskPathInSmallChange: a small change whose minor part sits on a
	// risk path, which moves all of it to the strong review.
	NoteRiskPathInSmallChange NoteRule = "risk-path-in-small-change"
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
	// the change unclassified (and the bundle rules unapplied).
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
	// Bundle is the project's resolved bundle limits; the zero value means
	// the built-in ones.
	Bundle config.Bundle
	Now    time.Time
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
	// Tier and Review are the change's effective tier and review class
	// (set when Change is).
	Tier   Tier
	Review ReviewClass
	// Bundle is the limits the check applied.
	Bundle config.Bundle
	// Held are the other branches of this project held with
	// `axi triage --hold`, oldest first; OwnHold is this branch's own hold;
	// Fitting are the held fixes that fit this branch together, picked
	// oldest first while this branch plus the fixes picked so far stay
	// inside the bundle limits (HoldFits, max_tasks); Folded are the held fixes whose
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
	res := Result{Bundle: in.Bundle.OrDefault()}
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
		res.Review = ReviewFor(res.Tier, *res.Change)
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
			tasks := taskSet{}.with(me, c.Tasks)
			for _, h := range res.Held {
				together := tasks.with(h.Branch, h.Tasks)
				if len(together) <= res.Bundle.MaxTasks && HoldFits(h, c.Dirs, res.Review, total, res.Bundle.MaxProductionLines) {
					res.Fitting = append(res.Fitting, h)
					total += h.ProductionLines
					tasks = together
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
		var detail string
		if len(res.Lanes) == 1 {
			detail = fmt.Sprintf("1 other branch of this project is in validation (%s): this would be branch 2; bundle it into that branch or wait", laneNames(res.Lanes))
		} else {
			detail = fmt.Sprintf("%d other branches of this project are in validation (%s): this would be branch %d; bundle it into one of them or wait", len(res.Lanes), laneNames(res.Lanes), len(res.Lanes)+1)
		}
		stops = append(stops, Stop{Rule: RuleThirdBranch, Detail: detail})
	}
	if detail := bundleOverLimit(res.Change, res.Bundle.OrDefault()); detail != "" {
		stops = append(stops, Stop{Rule: RuleBundleOverLimit, Detail: detail})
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

// bundleOverLimit says which bundle limits a branch of several tasks is over;
// "" when it is inside them or carries one task.
func bundleOverLimit(c *Change, limits config.Bundle) string {
	if c == nil {
		return ""
	}
	n, noun := c.pool()
	if n < 2 || len(c.Tasks) == 0 && n < fixCommitsForStop {
		return ""
	}
	var over []string
	if len(c.Tasks) > limits.MaxTasks {
		over = append(over, fmt.Sprintf("over the limit of %d %s (bundle.max_tasks)", limits.MaxTasks, plural(limits.MaxTasks, "task")))
	}
	if c.ProductionLines > limits.MaxProductionLines {
		over = append(over, fmt.Sprintf("over the limit of %s production %s (bundle.max_production_lines)", GroupDigits(limits.MaxProductionLines), plural(limits.MaxProductionLines, "line")))
	}
	if len(over) == 0 {
		return ""
	}
	what, move := fmt.Sprintf("pool of %d %s", n, noun), "fix"
	if len(c.Tasks) > 0 {
		what, move = what+" ("+strings.Join(c.Tasks, ", ")+")", "task"
	}
	return fmt.Sprintf("%s, %s production %s: %s; move a %s to another bundle", what, GroupDigits(c.ProductionLines), plural(c.ProductionLines, "line"), strings.Join(over, " and "), move)
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// Notes applies the bundle-shape advice to gathered facts. Notes never stop a
// run.
func Notes(res Result) []Note {
	c := res.Change
	if c == nil {
		return nil
	}
	var notes []Note
	if n, noun := c.pool(); c.ProductionLines <= SmallChangeLines && len(c.RiskPaths) > 0 && 2*c.RiskLines < c.ProductionLines && n >= poolForNote {
		notes = append(notes, Note{Rule: NoteRiskPathInSmallChange, Detail: fmt.Sprintf("%d lines on a risk path move all %d lines of this pool of %d %s to the strong review: pool the risk-path part with other strong-review work.", c.RiskLines, c.ProductionLines, n, noun)})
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
