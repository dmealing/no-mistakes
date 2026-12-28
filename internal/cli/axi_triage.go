package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	toon "github.com/toon-format/toon-go"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/triage"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/spf13/cobra"
)

// triageStopExitCode is the exit code of a check that says do not start the
// run (and of `--conflicts` when it finds one), so scripts can branch on it.
const triageStopExitCode = 3

func newAxiTriageCmd() *cobra.Command {
	var base, baseBranch, head, gated, note string
	var skipOnly, conflictsOnly, postMerge, offline, hold, release, holds, bundleConfig bool
	cmd := &cobra.Command{
		Use:   "triage",
		Short: "Pre-run check: classify the change and print one verdict (skip, go, or stop)",
		Long: "Classifies the current branch's change by the paths it touches and prints one\n" +
			"verdict: skip, go, or stop.\n\n" +
			"When gate is skip (DOCS or TEST tier), verdict is skip (exit 0) with no run\n" +
			"or pre_run field and no stops: the change needs local tests only and ships\n" +
			"without a gate run. Bundling stops do not apply to a change that needs no run.\n" +
			"`axi run` keeps its own behavior if invoked explicitly, with all stop checks\n" +
			"unchanged.\n\n" +
			"When gate is review (CODE with a cheap review, 100 production lines or fewer\n" +
			"and no dependency manifest or lockfile) or run, it prints the run command with\n" +
			"the right --skip (--skip test,lint,document for gate: review, so run the local\n" +
			"tests first), the pre-run review advice, and the bundling facts: how many\n" +
			"other branches of this project are in validation now, whether this is a\n" +
			"small change, and the tasks its commits name. It then applies the rules `axi run` also applies before starting\n" +
			"a NEW run, printing verdict: go (exit 0) when clear or verdict: stop (exit 3)\n" +
			"when any holds:\n" +
			"  hold                      a fleet-wide hold on new runs is active\n" +
			"                            (<NM_HOME>/hold, written by the local install);\n" +
			"                            it cannot be overridden\n" +
			"  in-validation-conflict    the branch conflicts with a branch of this\n" +
			"                            project that is in validation now\n" +
			"  third-branch              another branch of this project is already\n" +
			"                            in validation (strictly one branch per project)\n" +
			"  bundle-over-limit         a branch of 2+ tasks with more tasks than\n" +
			"                            bundle.max_tasks (default 3) or more production\n" +
			"                            lines than bundle.max_production_lines (default\n" +
			"                            600); one task is never stopped for its size\n" +
			"  held-sibling              a fix held with --hold fits this branch: a\n" +
			"                            top-level directory in common, the same review\n" +
			"                            class, and their combined size and task count\n" +
			"                            inside the bundle limits: fold it in\n" +
			"`axi run --triage-override REASON` starts the run anyway over every stop\n" +
			"except the hold, and records the reason in <NM_HOME>/" + triage.OverrideLogName + ".\n\n" +
			"review: says which first review the change gets: cheap (2,000 production\n" +
			"lines or fewer, no risk path; or a DOCS/TEST tier) or strong (CODE over\n" +
			"that threshold, or any risk path), and the room left: up to the threshold\n" +
			"for a cheap change, bundle.max_production_lines for a strong one. notes:\n" +
			"(advice, never a stop) flags a pool of 2+ tasks or separate fixes whose\n" +
			"minor part is on a risk path (risk-path-in-small-change). Sizes only decide\n" +
			"which tasks share a branch: one coherent change ships whole, never\n" +
			"split or trimmed to fit.\n\n" +
			"Tasks: a commit names its task with a `Task: <id>` trailer, or in its\n" +
			"subject as [<id>] (at the start, after the type prefix, or at the end; 4+\n" +
			"characters with a digit or hyphen), feat(task:<id>): or feat(ABC-123):, or\n" +
			"a final `Task: <id>`. Distinct ids are counted, not commits; an ordinary\n" +
			"scope such as feat(parser): is no task. Unmarked commits belong to the\n" +
			"marked ones; a branch with no marker is one change, except that 3+ separate\n" +
			"commits whose subject starts with fix (not fixup!/squash!/amend! or a fix\n" +
			"of review comments or feedback) are a pool for the line limit only.\n\n" +
			"Bundle limits: the `bundle` block of the global config, overridden field by\n" +
			"field by repository_overrides.<remote>.bundle. --bundle-config prints the\n" +
			"resolved max_tasks, max_production_lines, max_wait and merging_deploys for\n" +
			"this repository, with or without changes on the branch.\n\n" +
			"gate: skip for a DOCS or TEST tier; review for CODE with a cheap review, 100\n" +
			"production lines or fewer and no dependency manifest or lockfile (review only,\n" +
			"with --skip test,lint,document; run the local tests first); run otherwise.\n" +
			"When gate is skip, verdict is skip with no run command and no stops; review\n" +
			"and run both apply the stop rules and print verdict: go or verdict: stop.\n" +
			"`axi run` keeps its own behavior if invoked explicitly.\n\n" +
			"Production lines are hand-written source. Docs, tests, fixtures (fixtures/\n" +
			"or testdata/ directories), generated code, lockfiles and spec or registry\n" +
			"JSON (*.json under spec/, specs/, registry/, schema/, schemas/) never count;\n" +
			"excluded_lines reports them. Generated code is found by a generator header\n" +
			"on a comment line in the first 20 lines and 64 KiB\n" +
			"(\"// Code generated ... DO NOT EDIT.\"\n" +
			"in Go; a comment token, then \"Code generated ... DO NOT EDIT\" or\n" +
			"\"@generated\" elsewhere), a linguist-generated entry in the root\n" +
			".gitattributes, or a glob in the\n" +
			"repository's .nm-triage-generated (one per line). A risk path still makes the\n" +
			"review strong even when its lines are excluded.\n\n" +
			"As advice only, it also test-merges the branch against its base and\n" +
			"against every other open GitHub pull request (skipped by --offline).\n\n" +
			"Tiers (the strictest changed file wins):\n" +
			"  DOCS  prose / agent config only -> --skip test,lint,document\n" +
			"  TEST  tests (+ docs) only       -> --skip document\n" +
			"  CODE  anything else             -> full run (or --skip test,lint,document when gate is review)\n" +
			"  RISK  CODE on a risk path       -> full run + an independent review first\n" +
			"A repository may add risk globs in .nm-triage-risk, and its own\n" +
			"scripts/nm-triage.sh tier wins over the built-in one here and in\n" +
			"`axi run` (a risk path still lifts any tier to RISK; not consulted with\n" +
			"--base). It may print TIER: DOCS, TEST or FULL (FULL is CODE); DATA and\n" +
			"CONTENT mean DOCS. A change it calls DOCS or TEST that a risk path lifts\n" +
			"to RISK still gets the independent review, never a simplification pass.\n" +
			"When that script fails or prints no TIER: line, repo_script\n" +
			"says so and the built-in tier is used.\n\n" +
			"Hold list: --hold [--note TEXT] puts the current branch on the machine-wide\n" +
			"<NM_HOME>/" + triage.BundleHoldsName + " (project, branch, head, production lines,\n" +
			"top-level directories, review class, time) so a later run of the project can\n" +
			"fold it in; it starts no run and touches no repository. --release removes it.\n" +
			"A hold also drops out when its branch enters validation or its head is merged\n" +
			"into the base. Every check on a branch of the project prints held: with the\n" +
			"fixes waiting and the ones that fit; a hold older than bundle.max_wait\n" +
			"(default 2h) is marked hold overdue here and in axi status.\n" +
			"--holds lists every hold on the machine with its age.\n\n" +
			"--skip-only prints only the --skip value (plain text, for scripts).\n" +
			"--conflicts runs only the conflict checks: exit 0 clean, 3 conflicts, 2\n" +
			"cannot check; --head REF checks that ref instead of HEAD.\n" +
			"--post-merge [--gated SHA] judges HEAD as one merge of the base on top of\n" +
			"a head that already passed validation: exit 0 when only docs/tests were\n" +
			"hand-resolved (run the local test suite instead of a new run), 4 when a\n" +
			"new run is needed. .nm-triage-nonprod adds globs that count as\n" +
			"non-production there.",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getenv("NM_TRIAGE_NO_CONFLICTS") == "1" {
				offline = true
			}
			opts := triageOptions{base: base, baseBranch: baseBranch, head: head, gated: gated, offline: offline}
			modes := 0
			for _, on := range []bool{skipOnly, conflictsOnly, postMerge, hold, release, holds, bundleConfig} {
				if on {
					modes++
				}
			}
			if modes > 1 {
				return emitError(cmd, 2, "--skip-only, --conflicts, --post-merge, --hold, --release, --holds and --bundle-config are separate modes: pass one")
			}
			if note != "" && !hold {
				return emitError(cmd, 2, "--note goes with --hold")
			}
			switch {
			case hold:
				return runAxiTriageHold(cmd, opts, note)
			case release:
				return runAxiTriageRelease(cmd)
			case holds:
				return runAxiTriageHolds(cmd)
			case bundleConfig:
				return runAxiTriageBundleConfig(cmd)
			case postMerge:
				return runAxiTriagePostMerge(cmd, opts)
			case conflictsOnly:
				return runAxiTriageConflicts(cmd, opts)
			default:
				return runAxiTriage(cmd, opts, skipOnly)
			}
		},
	}
	cmd.Flags().StringVar(&base, "base", "", "measure the change from this commit or ref instead of the merge base with the base branch")
	cmd.Flags().StringVar(&baseBranch, "base-branch", "", "the run's base branch, as passed to `axi run --base-branch` (default: the repository's default branch)")
	cmd.Flags().BoolVar(&skipOnly, "skip-only", false, "print only the --skip value (matches the run command; empty for full runs)")
	cmd.Flags().BoolVar(&conflictsOnly, "conflicts", false, "run only the conflict checks (exit 0 clean, 3 conflicts, 2 cannot check)")
	cmd.Flags().StringVar(&head, "head", "", "with --conflicts: check this ref instead of HEAD")
	cmd.Flags().BoolVar(&postMerge, "post-merge", false, "judge HEAD as one merge of the base on top of a validated head (exit 0 no new run, 4 new run)")
	cmd.Flags().StringVar(&gated, "gated", "", "with --post-merge: the head that passed validation (default HEAD^1)")
	cmd.Flags().BoolVar(&offline, "offline", false, "do not fetch the base or query open pull requests")
	cmd.Flags().BoolVar(&hold, "hold", false, "hold the current branch's fix on the machine-wide hold list for a later run of the project to fold in (starts no run)")
	cmd.Flags().StringVar(&note, "note", "", "with --hold: a note shown with the hold")
	cmd.Flags().BoolVar(&release, "release", false, "remove the current branch from the hold list")
	cmd.Flags().BoolVar(&holds, "holds", false, "list every hold on the machine with its age, overdue ones marked")
	cmd.Flags().BoolVar(&bundleConfig, "bundle-config", false, "print only this repository's resolved bundle limits (needs no changes on the branch)")
	return cmd
}

type triageOptions struct {
	base, baseBranch, head, gated string
	offline                       bool
}

// triageEnv is the read-only context a check runs in. It never starts the
// daemon or migrates the database: an unregistered checkout or a missing
// database just means no in-validation facts.
type triageEnv struct {
	root   string
	p      *paths.Paths
	d      *db.DB
	repo   *db.Repo
	branch string
	key    string
	// bundle is this repository's resolved bundle limits: the built-in ones
	// when the global config cannot be read, with the reason in cfgErr.
	bundle config.Bundle
	cfgErr error
}

func openTriageEnv(ctx context.Context, root string) *triageEnv {
	env := &triageEnv{root: root}
	var cfg *config.GlobalConfig
	if p, err := paths.New(); err == nil {
		env.p = p
		cfg, env.cfgErr = config.LoadGlobal(p.ConfigFile())
		if d, err := db.OpenReadOnly(p.DB()); err == nil {
			env.d = d
			if repo, err := findRepo(d); err == nil {
				env.repo = repo
			}
		}
	}
	env.branch, _ = git.CurrentBranch(ctx, root)
	remote := projectRemote(ctx, root, env.repo)
	env.key = triage.ProjectKey(remote)
	env.bundle = cfg.BundleForRemote(remote)
	return env
}

// projectRemote is the remote URL that names the checkout's project: the
// registered upstream, or origin when none is registered.
func projectRemote(ctx context.Context, root string, repo *db.Repo) string {
	if repo != nil && triage.ProjectKey(repo.UpstreamURL) != "" {
		return repo.UpstreamURL
	}
	remote, err := git.Run(ctx, root, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return remote
}

// triageBundleField is the resolved bundle limits, one key per config key.
func triageBundleField(b config.Bundle) toon.Field {
	return toon.Field{Key: "bundle", Value: toon.NewObject(
		toon.Field{Key: "max_tasks", Value: b.MaxTasks},
		toon.Field{Key: "max_production_lines", Value: b.MaxProductionLines},
		toon.Field{Key: "max_wait", Value: b.MaxWait.String()},
		toon.Field{Key: "merging_deploys", Value: b.MergingDeploys},
	)}
}

// runAxiTriageBundleConfig prints the bundle limits in force for this
// repository, for callers that group tasks before any change exists. Unlike
// the check, it refuses an unreadable config instead of assuming defaults.
func runAxiTriageBundleConfig(cmd *cobra.Command) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	if env.p == nil {
		return emitError(cmd, 2, "cannot locate the no-mistakes home for the global config")
	}
	if env.cfgErr != nil {
		return emitError(cmd, 2, fmt.Sprintf("read the global config: %v", env.cfgErr))
	}
	emitDoc(cmd, triageBundleField(env.bundle))
	return nil
}

func (e *triageEnv) close() {
	if e.d != nil {
		e.d.Close()
	}
}

// triageBase resolves the commit a change is measured from: --base when
// given, else the merge base of head with the run's base branch on origin
// (or the repository default).
func triageBase(ctx context.Context, root, head, explicit, baseBranch string, repo *db.Repo) (base, baseRef string) {
	baseRef = triageBaseRef(ctx, root, baseBranch, repo)
	if explicit != "" {
		return explicit, baseRef
	}
	candidates := []string{baseRef}
	if baseBranch == "" {
		if repo != nil && repo.DefaultBranch != "" {
			candidates = append(candidates, "origin/"+repo.DefaultBranch)
		}
		candidates = append(candidates, "origin/main", "main", "master")
	}
	for _, ref := range candidates {
		if mb, err := git.Run(ctx, root, "merge-base", head, ref); err == nil && mb != "" {
			return mb, ref
		}
	}
	return "", baseRef
}

func triageBaseRef(ctx context.Context, root, baseBranch string, repo *db.Repo) string {
	if b := strings.TrimSpace(baseBranch); b != "" {
		return "origin/" + b
	}
	ref := triage.DefaultBaseRef(ctx, root)
	if ref == "origin/main" && repo != nil && repo.DefaultBranch != "" {
		ref = "origin/" + repo.DefaultBranch
	}
	return ref
}

var repoScriptTier = regexp.MustCompile(`(?m)^TIER: ([A-Z]+)`)

const repoScriptPath = "scripts/nm-triage.sh"

// triageTier is the tier `axi triage` and `axi run`'s pre-run check both
// report: the built-in classification, replaced by the tier the
// repository's own scripts/nm-triage.sh prints (it knows that repository's
// deliberate relaxations; not consulted with an explicit --base), then lifted
// to RISK by any risk path. note is one line saying why the script, when it
// exists, did not decide the tier.
func triageTier(ctx context.Context, root string, change triage.Change, explicitBase bool) (tier, scriptTier triage.Tier, note string) {
	tier = change.Tier
	if !explicitBase && len(change.Files) > 0 {
		scriptTier, note = repoScriptOverride(ctx, root)
		if scriptTier != "" {
			tier = scriptTier
		}
	}
	if len(change.RiskPaths) > 0 {
		tier = triage.TierRisk
	}
	return tier, scriptTier, note
}

// repoScriptOverride runs the repository's own scripts/nm-triage.sh from the
// caller's checkout and maps its tier, exactly as the standalone script did.
func repoScriptOverride(ctx context.Context, root string) (triage.Tier, string) {
	script := filepath.Join(root, filepath.FromSlash(repoScriptPath))
	if _, err := os.Stat(script); err != nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "bash", script)
	c.Dir = root
	out, err := c.Output()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return "", repoScriptPath + " timed out after 60s; the built-in tier was used"
	case err != nil:
		return "", fmt.Sprintf("%s failed (%v); the built-in tier was used", repoScriptPath, err)
	}
	m := repoScriptTier.FindStringSubmatch(string(out))
	if m == nil {
		return "", repoScriptPath + " printed no TIER: line; the built-in tier was used"
	}
	switch {
	case m[1] == "FULL":
		return triage.TierCode, ""
	case strings.HasPrefix(m[1], "TEST"):
		return triage.TierTest, ""
	case m[1] == "DOCS", m[1] == "DATA", m[1] == "CONTENT":
		return triage.TierDocs, ""
	}
	return "", fmt.Sprintf("%s printed an unknown tier %q; the built-in tier was used", repoScriptPath, m[1])
}

type triageLaneRow struct {
	Branch string `toon:"branch"`
	Run    string `toon:"run"`
	State  string `toon:"state"`
}

type triageConflictRow struct {
	Kind  string `toon:"kind"`
	With  string `toon:"with"`
	Files string `toon:"files"`
}

type triageStopRow struct {
	Rule   string `toon:"rule"`
	Detail string `toon:"detail"`
}

func runAxiTriage(cmd *cobra.Command, opts triageOptions, skipOnly bool) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	head, err := git.Run(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return emitError(cmd, 2, fmt.Sprintf("resolve HEAD: %v", err))
	}
	base, baseRef := triageBase(ctx, root, head, opts.base, opts.baseBranch, env.repo)
	if base == "" {
		return emitError(cmd, 2, "cannot find a base to measure the change from",
			"Pass --base <commit> or --base-branch <branch>, or fetch origin")
	}
	tierFor, scriptTier, scriptNote := triageTierFor(ctx, root, opts.base != "")
	res := triage.Check(ctx, triage.Input{
		Dir: root, Head: head, Branch: env.branch, Base: base, BaseRef: baseRef, TierFor: tierFor,
		Paths: env.p, DB: env.d, Repo: env.repo, ProjectKey: env.key, Bundle: env.bundle,
	})
	if res.ChangeErr != nil {
		return emitError(cmd, 2, fmt.Sprintf("classify the change: %v", res.ChangeErr))
	}
	change := *res.Change
	if len(change.Files) == 0 {
		if skipOnly {
			return nil
		}
		fields := []toon.Field{{Key: "tier", Value: fmt.Sprintf("none: no committed changes vs %s - nothing to validate", shortSHA(base))}}
		fields = append(fields, triageHeldFields(res, time.Now(), env.bundle)...)
		emitDoc(cmd, fields...)
		return nil
	}
	tier := res.Tier
	gate := triage.GateFor(tier, change)
	skip := triage.SkipFor(tier)
	if gate == "review" {
		skip = triage.ReviewOnlySkip
	}
	if skipOnly {
		fmt.Fprintln(cmd.OutOrStdout(), skip)
		return nil
	}

	// Advice only: the base and open-PR test merges.
	advisory, unchecked := triageAdvisoryConflicts(ctx, root, head, baseRef, env.branch, res.Lanes, opts.offline)
	conflicts := append(append([]triage.Conflict(nil), res.Conflicts...), advisory...)
	unchecked = append(append([]string(nil), res.Unchecked...), unchecked...)
	if res.ConflictsErr != nil {
		unchecked = append(unchecked, "branches in validation: "+res.ConflictsErr.Error())
	}
	if res.LanesErr != nil {
		unchecked = append(unchecked, "branches in validation: "+res.LanesErr.Error())
	}

	skipGate := gate == "skip"
	summary := []toon.Field{
		{Key: "branch", Value: env.branch},
		{Key: "base", Value: fmt.Sprintf("%s (%s)", shortSHA(base), baseRef)},
		{Key: "tier", Value: string(tier)},
		{Key: "review", Value: triage.ReviewLine(tier, change, env.bundle.MaxProductionLines)},
		{Key: "gate", Value: gate},
		{Key: "files", Value: len(change.Files)},
		{Key: "production_files", Value: change.ProductionFiles},
		{Key: "production_lines", Value: change.ProductionLines},
		{Key: "excluded_lines", Value: change.ExcludedLines},
	}
	if *scriptTier != "" {
		summary = append(summary, toon.Field{Key: "repo_script_tier", Value: string(*scriptTier)})
	}
	if *scriptNote != "" {
		summary = append(summary, toon.Field{Key: "repo_script", Value: *scriptNote})
	}
	if len(change.RiskPaths) > 0 {
		summary = append(summary, toon.Field{Key: "risk_paths", Value: change.RiskPaths})
	}
	fields := []toon.Field{
		{Key: "triage", Value: toon.NewObject(summary...)},
	}
	if !skipGate {
		fields = append(fields,
			toon.Field{Key: "run", Value: triageRunCommand(skip, opts.baseBranch)},
			toon.Field{Key: "pre_run", Value: triage.PreRunAdviceFor(tier, *scriptTier, change.ProductionLines)},
		)
	}
	fields = append(fields, triageBundlingField(res, env.d != nil), triageBundleField(env.bundle))
	if env.cfgErr != nil {
		fields = append(fields, toon.Field{Key: "bundle_config", Value: fmt.Sprintf("built-in limits: the global config cannot be read: %v", env.cfgErr)})
	}
	fields = append(fields, triageHeldFields(res, time.Now(), env.bundle)...)
	if res.Hold != nil {
		fields = append(fields, toon.Field{Key: "hold", Value: res.Hold.String()})
	}
	if len(conflicts) > 0 {
		rows := make([]triageConflictRow, 0, len(conflicts))
		for _, c := range conflicts {
			rows = append(rows, triageConflictRow{Kind: c.Kind, With: c.Label, Files: strings.Join(c.Files, ", ")})
		}
		fields = append(fields, toon.Field{Key: "conflicts", Value: rows})
	} else {
		fields = append(fields, toon.Field{Key: "conflicts", Value: "none (being behind the base alone is not a reason to merge it or run again)"})
	}
	if len(unchecked) > 0 {
		fields = append(fields, toon.Field{Key: "unchecked", Value: unchecked})
	}
	fields = append(fields, triageNotesFields(res)...)
	fields = append(fields, triageVerdictFields(res, skipGate)...)
	var help []string
	for _, c := range advisory {
		switch c.Kind {
		case triage.ConflictBase:
			help = append(help, "The branch conflicts with its base: merge the base and resolve before validating. If this branch already passed validation, run `no-mistakes axi triage --post-merge --gated <validated head>` after the merge: a tests/docs-only resolution needs the local test suite, not another run.")
		case triage.ConflictOpenPR:
			help = append(help, fmt.Sprintf("The branch conflicts with %s: report it to whoever dispatched you (fold the branches into one, or wait for that PR to merge, then merge the base).", c.Label))
		}
	}
	if skipGate {
		help = append(help, "This change needs local tests only and ships without a gate run.")
	} else {
		help = append(help, triageStopHelp(res)...)
		if gate == "review" {
			help = append(help, "Run the local tests first, because this run only reviews.")
		}
	}
	help = append(help, triageHeldHelp(res, time.Now(), env.bundle.MaxWait, skipGate)...)
	if len(help) > 0 {
		fields = append(fields, toon.Field{Key: "help", Value: help})
	}
	emitDoc(cmd, fields...)
	if !skipGate && len(res.Stops) > 0 {
		return &exitError{code: triageStopExitCode}
	}
	return nil
}

// triageTierFor is triageTier as a triage.Input.TierFor hook; it records the
// repository script's tier and note for the report, so the script runs once.
func triageTierFor(ctx context.Context, root string, explicitBase bool) (func(triage.Change) triage.Tier, *triage.Tier, *string) {
	scriptTier, scriptNote := new(triage.Tier), new(string)
	return func(c triage.Change) triage.Tier {
		tier, st, note := triageTier(ctx, root, c, explicitBase)
		*scriptTier, *scriptNote = st, note
		return tier
	}, scriptTier, scriptNote
}

func triageRunCommand(skip, baseBranch string) string {
	parts := []string{"no-mistakes axi run"}
	if skip != "" {
		parts = append(parts, "--skip "+skip)
	}
	if baseBranch != "" {
		parts = append(parts, "--base-branch "+baseBranch)
	}
	parts = append(parts, `--intent "..."`)
	return strings.Join(parts, " ")
}

// triageBundlingField is the bundling facts printed at the moment of
// validation: the project's other branches in validation and the change size.
func triageBundlingField(res triage.Result, haveDB bool) toon.Field {
	var fields []toon.Field
	switch {
	case !haveDB:
		fields = append(fields, toon.Field{Key: "in_validation", Value: "unknown (no run database)"})
	case res.LanesErr != nil:
		fields = append(fields, toon.Field{Key: "in_validation", Value: "unknown: " + res.LanesErr.Error()})
	default:
		fields = append(fields, toon.Field{Key: "in_validation", Value: fmt.Sprintf("%d other %s of this project", len(res.Lanes), pluralWord(len(res.Lanes), "branch", "branches"))})
		if len(res.Lanes) > 0 {
			rows := make([]triageLaneRow, 0, len(res.Lanes))
			for _, l := range res.Lanes {
				state := "in a step"
				if l.Parked {
					state = "parked at a gate"
				}
				rows = append(rows, triageLaneRow{Branch: l.Branch, Run: l.RunID, State: state})
			}
			fields = append(fields, toon.Field{Key: "branches", Value: rows})
		}
	}
	if res.Change != nil {
		size := "no"
		if res.Change.Small() {
			size = "yes"
		}
		fields = append(fields, toon.Field{Key: "small_change", Value: fmt.Sprintf("%s: %d production lines (small is %d or fewer)", size, res.Change.ProductionLines, triage.SmallChangeLines)})
		if len(res.Change.Tasks) > 0 {
			fields = append(fields, toon.Field{Key: "tasks", Value: res.Change.Tasks})
		}
	}
	return toon.Field{Key: "bundling", Value: toon.NewObject(fields...)}
}

type triageNoteRow struct {
	Rule   string `toon:"rule"`
	Detail string `toon:"detail"`
}

// triageNotesFields is the bundle-shape advice; it never stops a run.
func triageNotesFields(res triage.Result) []toon.Field {
	if len(res.Notes) == 0 {
		return nil
	}
	rows := make([]triageNoteRow, 0, len(res.Notes))
	for _, n := range res.Notes {
		rows = append(rows, triageNoteRow{Rule: string(n.Rule), Detail: n.Detail})
	}
	return []toon.Field{{Key: "notes", Value: rows}}
}

func triageVerdictFields(res triage.Result, skipGate bool) []toon.Field {
	if skipGate {
		return []toon.Field{{Key: "verdict", Value: "skip"}}
	}
	if len(res.Stops) == 0 {
		return []toon.Field{{Key: "verdict", Value: "go"}}
	}
	rows := make([]triageStopRow, 0, len(res.Stops))
	for _, s := range res.Stops {
		rows = append(rows, triageStopRow{Rule: string(s.Rule), Detail: s.Detail})
	}
	return []toon.Field{{Key: "verdict", Value: "stop"}, {Key: "stops", Value: rows}}
}

func triageStopHelp(res triage.Result) []string {
	if len(res.Stops) == 0 {
		return nil
	}
	help := []string{"Do NOT start the run: report the stop lines to whoever dispatched you."}
	if res.Hold != nil {
		help = append(help, fmt.Sprintf("The hold cannot be overridden; start the run after %s is removed.", res.Hold.Path))
	}
	if res.Overridable() {
		help = append(help, `To start anyway, state why: no-mistakes axi run --triage-override "<reason: an urgent fix for a broken main>" ... (the reason is recorded)`)
	}
	return help
}

func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// triageAdvisoryConflicts test-merges the branch against its base and the
// other open GitHub pull requests: the standalone script's checks, kept as
// advice. Branches already checked as in validation are not repeated.
func triageAdvisoryConflicts(ctx context.Context, root, head, baseRef, branch string, lanes []triage.Lane, offline bool) ([]triage.Conflict, []string) {
	var targets []triage.MergeTarget
	var unchecked []string
	if t, err := triage.BaseTarget(ctx, root, baseRef, !offline); err == nil {
		targets = append(targets, t)
	} else {
		unchecked = append(unchecked, err.Error())
	}
	if !offline {
		skip := map[string]bool{triage.ShortBranch(branch): true}
		for _, l := range lanes {
			skip[l.Branch] = true
		}
		prs, err := triage.OpenPRTargets(ctx, root, head, skip)
		if err != nil {
			unchecked = append(unchecked, err.Error())
		}
		targets = append(targets, prs...)
	}
	conflicts, more, err := triage.MergeConflicts(ctx, root, head, targets, nil)
	if err != nil {
		unchecked = append(unchecked, err.Error())
	}
	return conflicts, append(unchecked, more...)
}

func runAxiTriageConflicts(cmd *cobra.Command, opts triageOptions) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	ref := "HEAD"
	branch := env.branch
	if opts.head != "" {
		ref = opts.head
		branch = strings.TrimPrefix(triage.ShortBranch(opts.head), "origin/")
	}
	head, err := git.Run(ctx, root, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil || head == "" {
		return emitError(cmd, 2, "no such ref: "+ref)
	}
	_, baseRef := triageBase(ctx, root, head, opts.base, opts.baseBranch, env.repo)
	var lanes []triage.Lane
	var inValidation []triage.Conflict
	var unchecked []string
	if env.d != nil && env.p != nil {
		var lanesErr error
		lanes, lanesErr = triage.LanesInValidation(env.d, env.p, env.key, env.repo, branch)
		if lanesErr != nil {
			unchecked = append(unchecked, "branches in validation: "+lanesErr.Error())
		}
		targets, dirs := triage.LaneTargets(lanes)
		var more []string
		var mergeErr error
		inValidation, more, mergeErr = triage.MergeConflicts(ctx, root, head, targets, dirs)
		unchecked = append(unchecked, more...)
		if mergeErr != nil {
			unchecked = append(unchecked, mergeErr.Error())
		}
	} else {
		unchecked = append(unchecked, "branches in validation: no run database")
	}
	advisory, more := triageAdvisoryConflicts(ctx, root, head, baseRef, branch, lanes, opts.offline)
	unchecked = append(unchecked, more...)
	conflicts := append(inValidation, advisory...)
	fields := []toon.Field{}
	if len(conflicts) > 0 {
		rows := make([]triageConflictRow, 0, len(conflicts))
		for _, c := range conflicts {
			rows = append(rows, triageConflictRow{Kind: c.Kind, With: c.Label, Files: strings.Join(c.Files, ", ")})
		}
		fields = append(fields, toon.Field{Key: "conflicts", Value: rows})
	} else {
		fields = append(fields, toon.Field{Key: "conflicts", Value: fmt.Sprintf("none with the base, %d %s in validation, or open PRs", len(lanes), pluralWord(len(lanes), "branch", "branches"))})
	}
	if len(unchecked) > 0 {
		fields = append(fields, toon.Field{Key: "unchecked", Value: unchecked})
	}
	emitDoc(cmd, fields...)
	switch {
	case len(conflicts) > 0:
		return &exitError{code: triageStopExitCode}
	case len(unchecked) > 0:
		return &exitError{code: 2}
	}
	return nil
}

func runAxiTriagePostMerge(cmd *cobra.Command, opts triageOptions) error {
	ctx := cmd.Context()
	root, err := git.FindGitRoot(".")
	if err != nil {
		return emitError(cmd, 2, "not in a git repository")
	}
	env := openTriageEnv(ctx, root)
	defer env.close()
	baseRef := triageBaseRef(ctx, root, opts.baseBranch, env.repo)
	v, err := triage.PostMerge(ctx, root, opts.gated, baseRef)
	if err != nil {
		return emitError(cmd, 2, err.Error())
	}
	verdict := "no new run"
	if v.Regate {
		verdict = "full run"
	}
	emitDoc(cmd, toon.Field{Key: "post_merge", Value: v.Lines}, toon.Field{Key: "verdict", Value: verdict})
	if v.Regate {
		return &exitError{code: 4}
	}
	return nil
}

// triageOverrideFlag is the `axi run` flag that starts a run over the check's
// stops (all but the hold). Its value is the reason, which is recorded.
const triageOverrideFlag = "triage-override"

// newRunTriage is the pre-run check `axi run` applies before it starts a NEW
// run (never when it reattaches). fields are the bundling facts printed with
// the run; override is the record to write once the run exists.
type newRunTriage struct {
	fields   []toon.Field
	override *triage.OverrideRecord
	// noNewRun is true when the automatic post-merge check concluded HEAD is a
	// clean merge (or nonprod/tests/docs-only conflict resolution) on top of
	// the branch's last passed run and needs no new validation run.
	noNewRun bool
	// key and branch name this branch's hold-list entry, released once the
	// run exists: the branch has entered validation. folded are the held
	// fixes already merged into this head, dropped with it.
	key, branch string
	folded      []triage.BundleHold
}

// checkTriageBeforeNewRun runs the same rules and reports the same tier as
// `axi triage`, without its network checks (base fetch, open pull requests),
// and refuses to start the run on a stop unless the caller passed
// --triage-override with a reason. The hold cannot be overridden.
func checkTriageBeforeNewRun(cmd *cobra.Command, env *axiEnv, branch, headSHA, baseBranch string) (*newRunTriage, error) {
	ctx := cmd.Context()
	reason := ""
	if cmd.Flags().Lookup(triageOverrideFlag) != nil {
		reason, _ = cmd.Flags().GetString(triageOverrideFlag)
		if cmd.Flags().Changed(triageOverrideFlag) && strings.TrimSpace(reason) == "" {
			return nil, emitError(cmd, 2, "--triage-override needs the reason the run must start anyway",
				`For example --triage-override "urgent fix for a broken main"`)
		}
		reason = strings.TrimSpace(reason)
	}
	root, err := git.FindGitRoot(".")
	if err != nil {
		root = "."
	}
	remote := projectRemote(ctx, root, env.repo)
	key := triage.ProjectKey(remote)
	bundle := env.cfg.BundleForRemote(remote)
	base, baseRef := triageBase(ctx, root, headSHA, "", baseBranch, env.repo)
	if checkPostMergeBeforeNewRun(ctx, cmd, env, root, branch, baseRef, reason) {
		return &newRunTriage{noNewRun: true}, nil
	}
	tierFor, scriptTier, scriptNote := triageTierFor(ctx, root, false)
	res := triage.Check(ctx, triage.Input{
		Dir: root, Head: headSHA, Branch: branch, Base: base, BaseRef: baseRef, TierFor: tierFor,
		Paths: env.p, DB: env.d, Repo: env.repo, ProjectKey: key, Bundle: bundle,
	})
	facts := []toon.Field{}
	if res.Change != nil {
		facts = append(facts,
			toon.Field{Key: "tier", Value: string(res.Tier)},
			toon.Field{Key: "review", Value: triage.ReviewLine(res.Tier, *res.Change, bundle.MaxProductionLines)},
		)
		if *scriptTier != "" {
			facts = append(facts, toon.Field{Key: "repo_script_tier", Value: string(*scriptTier)})
		}
		if *scriptNote != "" {
			facts = append(facts, toon.Field{Key: "repo_script", Value: *scriptNote})
		}
		facts = append(facts,
			toon.Field{Key: "production_lines", Value: res.Change.ProductionLines},
			toon.Field{Key: "small_change", Value: res.Change.Small()},
		)
	}
	if res.LanesErr == nil {
		names := make([]string, 0, len(res.Lanes))
		for _, l := range res.Lanes {
			names = append(names, l.Branch)
		}
		inValidation := fmt.Sprintf("%d other %s of this project", len(res.Lanes), pluralWord(len(res.Lanes), "branch", "branches"))
		if len(names) > 0 {
			inValidation += ": " + strings.Join(names, ", ")
		}
		facts = append(facts, toon.Field{Key: "in_validation", Value: inValidation})
	}
	facts = append(facts, triageHeldFields(res, time.Now(), bundle)...)
	facts = append(facts, triageNotesFields(res)...)
	gate := &newRunTriage{key: key, branch: branch, folded: res.Folded}
	if len(res.Stops) > 0 {
		if reason == "" || !res.Overridable() {
			fields := triageVerdictFields(res, false)
			fields = append([]toon.Field{{Key: "error", Value: "pre-run check stopped this new run"}, {Key: "triage", Value: toon.NewObject(facts...)}}, fields...)
			fields = append(fields, toon.Field{Key: "help", Value: triageStopHelp(res)})
			emitDoc(cmd, fields...)
			return nil, &exitError{code: triageStopExitCode}
		}
		facts = append(facts,
			toon.Field{Key: "overridden", Value: strings.Join(res.StopRules(), ", ")},
			toon.Field{Key: "override_reason", Value: reason},
		)
		gate.override = &triage.OverrideRecord{Branch: branch, HeadSHA: headSHA, Rules: res.StopRules(), Reason: reason}
		if env.repo != nil {
			gate.override.RepoID = env.repo.ID
		}
	}
	if len(facts) > 0 {
		gate.fields = []toon.Field{{Key: "triage", Value: toon.NewObject(facts...)}}
	}
	return gate, nil
}

// recordNewRunTriage writes the override once the run it let start exists,
// and takes the branch, and every held fix folded into it, off the hold
// list: they have entered validation. A failed
// write is reported, not fatal: the run has already started (and a hold whose
// branch has a newer run drops out on the next read anyway).
func recordNewRunTriage(cmd *cobra.Command, env *axiEnv, gate *newRunTriage, runID string) {
	if gate == nil || env.p == nil {
		return
	}
	if gate.key != "" && gate.branch != "" {
		if _, err := triage.ReleaseBundleHold(env.p.Root(), gate.key, gate.branch); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not take %s off the hold list %s: %v\n", gate.branch, triage.BundleHoldsPath(env.p.Root()), err)
		}
	}
	if err := triage.DropBundleHolds(env.p.Root(), gate.folded); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not take the fixes folded into this run off the hold list %s: %v\n", triage.BundleHoldsPath(env.p.Root()), err)
	}
	if gate.override == nil {
		return
	}
	rec := *gate.override
	rec.RunID = runID
	if err := triage.RecordOverride(env.p.Root(), rec); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not record the triage override in %s: %v\n", filepath.Join(env.p.Root(), triage.OverrideLogName), err)
	}
}

// checkPostMergeBeforeNewRun runs the free triage --post-merge check
// automatically before starting a new validation run on a branch whose latest
// run already passed (completed / checks_passed). When HEAD is a clean merge
// (or nonprod/tests/docs-only conflict resolution) on top of that validated
// head, the repository has no require-no-mistakes workflow under
// .github/workflows/*, and --triage-override is not passed, it emits the
// "no new run" verdict and next steps and returns true so the caller stops
// without starting a new run.
func checkPostMergeBeforeNewRun(ctx context.Context, cmd *cobra.Command, env *axiEnv, root, branch, baseRef, overrideReason string) bool {
	if overrideReason != "" {
		return false
	}
	if env == nil || env.d == nil || env.repo == nil || strings.TrimSpace(branch) == "" {
		return false
	}
	prev, err := env.d.GetLatestRunForBranch(env.repo.ID, branch)
	if err != nil || prev == nil {
		return false
	}
	if prev.Status != types.RunCompleted && prev.Status != types.RunChecksPassed {
		return false
	}
	gated := strings.TrimSpace(prev.HeadSHA)
	if gated == "" {
		return false
	}
	if repoHasRequireNoMistakesWorkflow(root) {
		return false
	}
	v, err := triage.PostMerge(ctx, root, gated, baseRef)
	if err != nil || v.Regate {
		return false
	}
	emitDoc(cmd,
		toon.Field{Key: "post_merge", Value: v.Lines},
		toon.Field{Key: "previous_passed_run", Value: prev.ID},
		toon.Field{Key: "validated_head", Value: shortSHA(gated)},
		toon.Field{Key: "verdict", Value: "no new run"},
		toon.Field{Key: "help", Value: []string{
			fmt.Sprintf("No new validation run is needed: HEAD is a clean merge (or nonprod/tests/docs-only conflict resolution) on top of passed run %s.", prev.ID),
			"Run the repository's full local test suite; if green, push the merge to the PR branch and report it ready.",
			`To force a full validation run anyway, re-run with --triage-override "<reason>".`,
		}},
	)
	return true
}

// repoHasRequireNoMistakesWorkflow reports whether any workflow file under
// .github/workflows/* references require-no-mistakes. Unreadable workflow
// directories or files fail closed (true) so a required gate is never skipped.
func repoHasRequireNoMistakesWorkflow(root string) bool {
	dir := filepath.Join(root, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return !os.IsNotExist(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return true
		}
		if strings.Contains(string(data), "require-no-mistakes") {
			return true
		}
	}
	return false
}
