package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	toon "github.com/toon-format/toon-go"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/triage"
	"github.com/spf13/cobra"
)

// triageHeldFields is the hold list as one check sees it: the other fixes of
// the project waiting (`held:`), the ones that fit this branch, and this
// branch's own hold.
func triageHeldFields(res triage.Result, now time.Time, bundle config.Bundle) []toon.Field {
	var fields []toon.Field
	if res.HeldErr != nil {
		return []toon.Field{{Key: "held", Value: "unknown: " + res.HeldErr.Error()}}
	}
	if len(res.Held) > 0 {
		parts := make([]string, 0, len(res.Held))
		for _, h := range res.Held {
			parts = append(parts, triage.HeldSummary(h, now, bundle.MaxWait))
		}
		fields = append(fields, toon.Field{Key: "held", Value: fmt.Sprintf("%d %s waiting - %s", len(res.Held), pluralWord(len(res.Held), "fix", "fixes"), strings.Join(parts, ", "))})
	}
	if len(res.Fitting) > 0 && res.Change != nil {
		fits := make([]string, 0, len(res.Fitting))
		total := res.Change.ProductionLines
		for _, h := range res.Fitting {
			fits = append(fits, fmt.Sprintf("%s: %s in common, %s review, %s + %s = %s of %s production lines",
				h.Branch, strings.Join(commonDirs(h.Dirs, res.Change.Dirs), " "), h.Review,
				triage.GroupDigits(total), triage.GroupDigits(h.ProductionLines),
				triage.GroupDigits(total+h.ProductionLines), triage.GroupDigits(bundle.MaxProductionLines)))
			total += h.ProductionLines
		}
		fields = append(fields, toon.Field{Key: "held_fits", Value: fits})
	}
	if h := res.OwnHold; h != nil {
		self := "this branch is held: " + triage.HeldSummary(*h, now, bundle.MaxWait)
		if h.Note != "" {
			self += "; note: " + h.Note
		}
		fields = append(fields, toon.Field{Key: "held_self", Value: self})
	}
	return fields
}

// triageHeldHelp says what to do about the hold list.
func triageHeldHelp(res triage.Result, now time.Time, max time.Duration, skipGate bool) []string {
	var help []string
	if !skipGate && len(res.Fitting) > 0 {
		help = append(help, "A held fix fits this branch: merge its branch into this one so one run validates both (its hold drops out when this run starts), or override the held-sibling stop with a reason.")
	}
	overdue := false
	for _, h := range res.Held {
		overdue = overdue || h.Overdue(now, max)
	}
	if res.OwnHold != nil && res.OwnHold.Overdue(now, max) {
		overdue = true
	}
	if overdue {
		help = append(help, fmt.Sprintf("A hold is overdue (held over bundle.max_wait, %s): fold it into a run now, or run it alone; `no-mistakes axi triage --release` on its branch takes it off the list.", max))
	}
	return help
}

func commonDirs(a, b []string) []string {
	var out []string
	for _, x := range a {
		for _, y := range b {
			if x == y {
				out = append(out, x)
				break
			}
		}
	}
	return out
}

// runAxiTriageHold puts the current branch on the hold list. It starts no
// run and touches no repository: it measures the change exactly as the check
// does and appends one entry.
func runAxiTriageHold(cmd *cobra.Command, opts triageOptions, note string) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	if env.p == nil {
		return emitError(cmd, 2, "cannot locate the no-mistakes home for the hold list")
	}
	branch := triage.ShortBranch(env.branch)
	if branch == "" {
		return emitError(cmd, 2, "detached HEAD: check out the fix's branch to hold it")
	}
	if env.key == "" {
		return emitError(cmd, 2, "cannot name this repository's project (no registered upstream and no origin remote)")
	}
	if env.d != nil && env.repo != nil {
		if runs, err := env.d.GetActiveRuns(); err == nil {
			for _, run := range runs {
				if run.RepoID == env.repo.ID && triage.ShortBranch(run.Branch) == branch {
					return emitError(cmd, 2, fmt.Sprintf("%s is already in validation (run %s): there is nothing to hold", branch, run.ID))
				}
			}
		}
	}
	head, err := git.Run(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return emitError(cmd, 2, fmt.Sprintf("resolve HEAD: %v", err))
	}
	base, baseRef := triageBase(ctx, root, head, opts.base, opts.baseBranch, env.repo)
	if base == "" {
		return emitError(cmd, 2, "cannot find a base to measure the change from",
			"Pass --base <commit> or --base-branch <branch>, or fetch origin")
	}
	tierFor, _, _ := triageTierFor(ctx, root, opts.base != "")
	res := triage.Check(ctx, triage.Input{
		Dir: root, Head: head, Branch: branch, Base: base, BaseRef: baseRef, TierFor: tierFor,
		Paths: env.p, DB: env.d, Repo: env.repo, ProjectKey: env.key, Bundle: env.bundle,
	})
	if res.ChangeErr != nil {
		return emitError(cmd, 2, fmt.Sprintf("classify the change: %v", res.ChangeErr))
	}
	if len(res.Change.Files) == 0 {
		return emitError(cmd, 2, fmt.Sprintf("no committed changes vs %s: nothing to hold", shortSHA(base)))
	}
	h := triage.BundleHold{
		Repository:      env.key,
		Branch:          branch,
		Head:            head,
		ProductionLines: res.Change.ProductionLines,
		Tasks:           res.Change.Tasks,
		Dirs:            res.Change.Dirs,
		Review:          res.Review,
		Note:            strings.TrimSpace(note),
	}
	if env.repo != nil {
		h.RepoID = env.repo.ID
	}
	h, err = triage.PutBundleHold(env.p.Root(), h)
	if err != nil {
		return emitError(cmd, 1, fmt.Sprintf("write the hold list %s: %v", triage.BundleHoldsPath(env.p.Root()), err))
	}
	res.OwnHold = &h
	now := time.Now()
	fields := []toon.Field{
		{Key: "hold", Value: toon.NewObject(
			toon.Field{Key: "branch", Value: h.Branch},
			toon.Field{Key: "head", Value: shortSHA(h.Head)},
			toon.Field{Key: "production_lines", Value: h.ProductionLines},
			toon.Field{Key: "dirs", Value: strings.Join(h.Dirs, " ")},
			toon.Field{Key: "review", Value: string(h.Review)},
			toon.Field{Key: "held_for", Value: triage.FormatAge(h.Age(now))},
		)},
	}
	fields = append(fields, triageHeldFields(res, now, env.bundle)...)
	help := []string{
		"Held: no run was started. A later `axi triage` or `axi run` on a branch of this project names this fix when it fits there.",
		"The hold drops out when this branch enters validation or its head is merged; `no-mistakes axi triage --release` removes it sooner.",
	}
	if len(res.Fitting) > 0 {
		help = append(help, "A held fix already fits this one: merge the two branches and run them together instead of waiting.")
	}
	fields = append(fields, toon.Field{Key: "help", Value: help})
	emitDoc(cmd, fields...)
	return nil
}

// runAxiTriageRelease takes the current branch off the hold list.
func runAxiTriageRelease(cmd *cobra.Command) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	branch := triage.ShortBranch(env.branch)
	if env.p == nil || branch == "" || env.key == "" {
		return emitError(cmd, 2, "cannot name this branch's hold (detached HEAD, no project, or no no-mistakes home)")
	}
	found, err := triage.ReleaseBundleHold(env.p.Root(), env.key, branch)
	if err != nil {
		return emitError(cmd, 1, fmt.Sprintf("write the hold list %s: %v", triage.BundleHoldsPath(env.p.Root()), err))
	}
	if !found {
		emitDoc(cmd, toon.Field{Key: "released", Value: fmt.Sprintf("none: %s is not on the hold list", branch)})
		return nil
	}
	emitDoc(cmd, toon.Field{Key: "released", Value: branch})
	return nil
}

type triageHoldRow struct {
	Repository string `toon:"repository"`
	Branch     string `toon:"branch"`
	Lines      int    `toon:"lines"`
	Review     string `toon:"review"`
	Dirs       string `toon:"dirs"`
	Age        string `toon:"age"`
	MaxWait    string `toon:"max_wait"`
	State      string `toon:"state"`
	Note       string `toon:"note"`
}

// runAxiTriageHolds lists every hold on the machine, oldest first, with its
// age, so a supervisor can read overdue holds the way it reads parked runs.
// It needs no checkout.
func runAxiTriageHolds(cmd *cobra.Command) error {
	ctx := cmd.Context()
	p, err := paths.New()
	if err != nil {
		return emitError(cmd, 2, fmt.Sprintf("locate the no-mistakes home: %v", err))
	}
	var d *db.DB
	var repo *db.Repo
	if opened, err := db.OpenReadOnly(p.DB()); err == nil {
		d = opened
		defer d.Close()
		repo, _ = findRepo(d)
	}
	cfg, err := config.LoadGlobal(p.ConfigFile())
	if err != nil {
		return emitError(cmd, 2, fmt.Sprintf("read the global config: %v", err))
	}
	bundles := projectBundles(cfg, d)
	live, _, err := triage.LiveBundleHolds(ctx, checkoutHoldsOptions(ctx, triage.LiveHoldsOptions{Root: p.Root(), DB: d, Persist: true}, repo))
	if err != nil {
		return emitError(cmd, 1, fmt.Sprintf("read the hold list %s: %v", triage.BundleHoldsPath(p.Root()), err))
	}
	if len(live) == 0 {
		emitDoc(cmd, toon.Field{Key: "holds", Value: "none"})
		return nil
	}
	now := time.Now()
	rows := make([]triageHoldRow, 0, len(live))
	overdue := 0
	for _, h := range live {
		state, max := "held", bundles(h.Repository).MaxWait
		if h.Overdue(now, max) {
			state = "hold overdue"
			overdue++
		}
		rows = append(rows, triageHoldRow{
			Repository: h.Repository, Branch: h.Branch, Lines: h.ProductionLines, Review: string(h.Review),
			Dirs: strings.Join(h.Dirs, " "), Age: triage.FormatAge(h.Age(now)), MaxWait: max.String(), State: state, Note: h.Note,
		})
	}
	fields := []toon.Field{
		{Key: "holds", Value: rows},
		{Key: "overdue", Value: overdue},
	}
	if overdue > 0 {
		fields = append(fields, toon.Field{Key: "help", Value: []string{"An overdue hold is a fix nobody folded in: dispatch it into a run of its project, or run it alone."}})
	}
	emitDoc(cmd, fields...)
	return nil
}

// projectBundles resolves a project key to its bundle limits. A hold carries
// only the key, so the override is found through the registered repository's
// own remote, or the HTTPS spelling of the key when none is registered.
func projectBundles(cfg *config.GlobalConfig, d *db.DB) func(key string) config.Bundle {
	remotes := map[string]string{}
	if d != nil {
		if repos, err := d.GetRepos(); err == nil {
			for _, r := range repos {
				remotes[triage.ProjectKey(r.UpstreamURL)] = r.UpstreamURL
			}
		}
	}
	return func(key string) config.Bundle {
		remote := remotes[key]
		if remote == "" {
			remote = "https://" + key
		}
		return cfg.BundleForRemote(remote)
	}
}

// overdueHoldsField is `axi status`'s `hold_overdue:` line: this project's
// holds older than bundle.max_wait. It only reads; nil when there are none.
func overdueHoldsField(ctx context.Context, env *axiEnv) *toon.Field {
	if env == nil || env.p == nil {
		return nil
	}
	if env.repo == nil {
		return nil
	}
	key := triage.ProjectKey(env.repo.UpstreamURL)
	if key == "" {
		return nil
	}
	max := env.cfg.BundleForRemote(env.repo.UpstreamURL).MaxWait
	live, _, err := triage.LiveBundleHolds(ctx, checkoutHoldsOptions(ctx, triage.LiveHoldsOptions{Root: env.p.Root(), DB: env.d}, env.repo))
	if err != nil {
		return nil
	}
	now := time.Now()
	var overdue []string
	for _, h := range live {
		if h.Repository == key && h.Overdue(now, max) {
			overdue = append(overdue, triage.HeldSummary(h, now, max))
		}
	}
	if len(overdue) == 0 {
		return nil
	}
	return &toon.Field{Key: "hold_overdue", Value: overdue}
}

// checkoutHoldsOptions adds the caller's checkout, its project key and base
// ref to opts the way the check resolves them, so a hold of this project whose
// head is merged into the base drops out of every view, not only the check's,
// even when no registered repository proves it. Outside a checkout, or with
// no nameable project, opts is returned unchanged.
func checkoutHoldsOptions(ctx context.Context, opts triage.LiveHoldsOptions, repo *db.Repo) triage.LiveHoldsOptions {
	root, err := git.FindGitRoot(".")
	if err != nil {
		return opts
	}
	key := ""
	if repo != nil {
		key = triage.ProjectKey(repo.UpstreamURL)
	}
	if key == "" {
		if remote, err := git.Run(ctx, root, "remote", "get-url", "origin"); err == nil {
			key = triage.ProjectKey(remote)
		}
	}
	if key == "" {
		return opts
	}
	opts.Dir, opts.Key, opts.BaseRef = root, key, triageBaseRef(ctx, root, "", repo)
	return opts
}
