package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	toon "github.com/toon-format/toon-go"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
	"github.com/spf13/cobra"
)

// logTailLines is how many trailing log lines `axi logs` shows without --full.
const logTailLines = 40

func newAxiStatusCmd() *cobra.Command {
	var runID string
	cmd := &cobra.Command{
		Use:           "status",
		Short:         "Show a current-branch or explicitly selected run in detail",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAxiStatus(cmd, runID)
		},
	}
	cmd.Flags().StringVar(&runID, "run", "", "inspect a specific run ID (default: current branch's active or most recent)")
	return cmd
}

// runAxiStatus renders the run status for the current branch or an explicit
// --run selection. It is a read-only query: it does not emit telemetry.
func runAxiStatus(cmd *cobra.Command, runID string) error {
	env, err := openAxiQueryEnv(runID)
	if err != nil {
		return emitError(cmd, 1, err.Error(), repoInitHelp(err)...)
	}
	defer env.close()

	branch, branchErr := currentBranchForRunResolve(cmd.Context())
	if branchErr != nil && runID == "" {
		return emitError(cmd, 1, branchErr.Error())
	}
	run, runs, err := resolveRun(env, runID, branch)
	if err != nil {
		return emitError(cmd, 1, err.Error())
	}

	if run == nil {
		if runID != "" {
			return emitError(cmd, 1, fmt.Sprintf("run %q not found", runID))
		}
		if branch == "" {
			runs, err = env.d.GetRunsByRepo(env.repo.ID)
			if err != nil {
				return emitError(cmd, 1, fmt.Sprintf("list runs: %v", err))
			}
		}
		return emitNoRunForCaller(cmd, env, branch, runs, overdueHoldsField(cmd.Context(), env))
	}

	steps, err := env.d.GetStepsByRun(run.ID)
	if err != nil {
		return emitError(cmd, 1, fmt.Sprintf("load steps: %v", err))
	}
	rv := runViewFromDB(run, steps, env.d)
	annotateRunView(env, &rv)
	var fields []toon.Field
	// A run reached by an explicit --run may belong to another branch. Say so
	// with the key itself, reusing the home view's other_branch_* vocabulary,
	// so a parser reading `run:` never picks up a run that is provably not
	// this worktree's. Only positive evidence marks it: an undeterminable
	// branch cannot contradict the id the caller asked for.
	runKey := "run"
	foreignRun := branch != "" && run.Branch != branch
	if foreignRun {
		runKey = "other_branch_run"
		fields = append(fields, toon.Field{Key: "current_branch", Value: branch})
	}
	fields = append(fields, runObjectFieldWithKey(runKey, rv))
	if syncField := cachedBranchSyncField(cmd, run.ID); syncField != nil {
		fields = append(fields, *syncField)
	}
	gate, atGate := rv.awaitingStep()
	if atGate {
		// The label above and the commands below deliberately use different
		// evidence rules. Branch equality is enough to label the selected run,
		// but not enough to attach a bare mutation command to it: another active
		// run may exist (or appear) on the same branch, and a bare `axi respond`
		// answers the branch's run. Keep status inspection-only; the response
		// command for an explicit selection is `axi respond --run <id>`.
		branchScopedCommandsSafe := runID == ""
		if !branchScopedCommandsSafe {
			fields = append(fields, inspectionOnlyGateFields(gate, run.ID)...)
		} else {
			fields = append(fields, gateFieldsForRunWithExtra(gate, "", rv.ReviewExtraFixRound != nil)...)
		}
	} else if terminalStatus(rv.Status) {
		fields = append(fields, toon.Field{Key: "outcome", Value: outcomeForRun(rv)})
		if run.Error != nil && *run.Error != "" {
			fields = append(fields, toon.Field{Key: "error", Value: *run.Error})
		}
		if rv.CIOverrideReason != "" {
			fields = append(fields, toon.Field{Key: "ci_override_reason", Value: rv.CIOverrideReason})
		}
	}
	if !terminalStatus(rv.Status) {
		value, reason := runLiveness(env, run, steps, atGate)
		fields = append(fields, toon.Field{Key: "liveness", Value: value})
		if reason != "" {
			fields = append(fields, toon.Field{Key: "liveness_reason", Value: reason})
		}
		if stale := parkStaleField(env, run, gate.Name, atGate); stale != nil {
			fields = append(fields, *stale)
		}
	}
	if held := overdueHoldsField(cmd.Context(), env); held != nil {
		fields = append(fields, *held)
	}
	emitDoc(cmd, fields...)
	return nil
}

// Machine-readable liveness values for an active (non-terminal) run in
// `axi status`. The prose `quiet` prefix inside last_activity stays a display
// hint; `liveness` is the contract a polling agent should branch on: `dead`
// means the run can no longer make progress on its own and waiting longer is
// pointless, `stalled` means activity has been silent past step_quiet_warning
// and the daemon's dead-run watchdog will fail the run if silence reaches
// step_stall_timeout.
const (
	runLivenessOK      = "ok"
	runLivenessStalled = "stalled"
	runLivenessDead    = "dead"
)

// runLiveness classifies whether a non-terminal run can still make progress.
// The recovery guidance lives in the reason string so a reader that sees
// `dead` never has to guess the next command.
func runLiveness(env *axiEnv, run *db.Run, steps []*db.StepResult, atGate bool) (string, string) {
	if alive, _ := daemonIsRunningFn(env.p); !alive {
		return runLivenessDead, "the daemon is not running, so this run cannot progress; " +
			"`no-mistakes daemon start` recovers it, or `no-mistakes axi abort --run " + run.ID + "` clears it"
	}
	if run.Status == types.RunRunning {
		if _, err := os.Stat(worktrees.RecordedDir(env.p, run.WorktreePath(), run.RepoID, run.ID)); err != nil && os.IsNotExist(err) {
			return runLivenessDead, "the run worktree no longer exists; the daemon's dead-run watchdog will fail this run"
		}
	}
	if atGate || run.AwaitingAgentSince != nil {
		return runLivenessOK, "" // parked at a gate: waiting on the agent is progress
	}
	quietWarning := configQuietWarning(env)
	if quietWarning <= 0 {
		return runLivenessOK, ""
	}
	for _, step := range steps {
		if step.Status != types.StepStatusRunning && step.Status != types.StepStatusFixing {
			continue
		}
		if step.StepName == types.StepCI {
			continue // the CI monitor dedupes unchanged poll logs; ci_timeout owns its lifetime
		}
		last := run.UpdatedAt
		if step.StartedAt != nil && *step.StartedAt > last {
			last = *step.StartedAt
		}
		if step.LastActivityAt != nil && *step.LastActivityAt > last {
			last = *step.LastActivityAt
		}
		quietFor := time.Duration(nowUnix()-last) * time.Second
		if quietFor >= quietWarning {
			reason := fmt.Sprintf("step %s has had no activity for %s", step.StepName, quietFor.Truncate(time.Second))
			if stall := stepStallTimeout(env); stall > 0 {
				reason += fmt.Sprintf("; the daemon's dead-run watchdog fails the run after %s of silence (step_stall_timeout)", stall)
			}
			return runLivenessStalled, reason
		}
	}
	return runLivenessOK, ""
}

// parkStaleField reports `park_stale:` once a parked gate has waited longer
// than park_stale_warning (0 = off), so a supervisor polling axi status can
// alert on an unattended park. Observability only: liveness stays ok, because
// a parked gate is progress waiting on its driver, and nothing is cancelled.
func parkStaleField(env *axiEnv, run *db.Run, gateName string, atGate bool) *toon.Field {
	if !atGate || run == nil || run.AwaitingAgentSince == nil || env == nil || env.cfg == nil || env.cfg.ParkStaleWarning <= 0 {
		return nil
	}
	parkedFor := time.Duration(nowUnix()-*run.AwaitingAgentSince) * time.Second
	if parkedFor < env.cfg.ParkStaleWarning {
		return nil
	}
	return &toon.Field{Key: "park_stale", Value: fmt.Sprintf("parked %s at the %s gate without a response (park_stale_warning %s)", parkedFor.Truncate(time.Second), gateName, env.cfg.ParkStaleWarning)}
}

func stepStallTimeout(env *axiEnv) time.Duration {
	if env == nil || env.cfg == nil || env.cfg.StepStallTimeout <= 0 {
		return 0
	}
	return env.cfg.StepStallTimeout
}

// emitNoRunForCaller answers `axi status` when the caller has no run of its
// own: the current branch has never had one, or the caller has a detached HEAD.
// It never substitutes some other branch's run. It names the branch it looked
// for, lists the repository's recent runs so a deliberate
// `--run <id>` inspection is one step away, and provides next-step help.
// held, when set, is the `hold_overdue:` line (overdueHoldsField).
func emitNoRunForCaller(cmd *cobra.Command, env *axiEnv, branch string, runs []*db.Run, held *toon.Field) error {
	branchDisplay := branch
	if branchDisplay == "" {
		branchDisplay = "unknown"
	}
	fields := []toon.Field{{Key: "current_branch", Value: branchDisplay}}
	if branch != "" {
		fields = append(fields, toon.Field{Key: "runs_on_current_branch", Value: 0})
	}
	fields = append(fields, runsFields(runs, recentRunsHomeLimit)...)
	if held != nil {
		fields = append(fields, *held)
	}

	var help []string
	switch {
	case branch == "":
		help = append(help, "This worktree has no current branch (detached HEAD), so no run can be attributed to it; inspect a specific run with `no-mistakes axi status --run <id>`, or check out a branch first")
	case len(runs) > 0:
		help = append(help, startRunHelp(), "No run exists for this branch; every run listed above is on another branch - inspect one deliberately with `no-mistakes axi status --run <id>`")
	default:
		help = append(help, startRunHelp())
	}
	fields = append(fields, toon.Field{Key: "help", Value: help})
	emitDoc(cmd, fields...)
	return nil
}

func annotateRunView(env *axiEnv, rv *runView) {
	if env == nil || rv == nil {
		return
	}
	quietWarning := configQuietWarning(env)
	for i := range rv.Steps {
		step := &rv.Steps[i]
		step.QuietWarning = quietWarning
		if step.ID != "" {
			if stats, err := env.d.StepRoundStats(step.ID); err == nil {
				step.RoundCount = stats.TotalRounds
				step.FixRoundCount = stats.FixRounds
				step.PendingFixSource = stats.PendingFixSource
			}
		}
		if step.LastActivityAt == nil {
			logPath := filepath.Join(env.p.RunLogDir(rv.ID), step.Name+".log")
			if info, err := os.Stat(logPath); err == nil {
				ts := info.ModTime().Unix()
				step.LastActivityAt = &ts
				step.LastActivity = "step log updated"
			}
		}
	}
}

func configQuietWarning(env *axiEnv) time.Duration {
	if env == nil || env.cfg == nil || env.cfg.StepQuietWarning <= 0 {
		return 0
	}
	return env.cfg.StepQuietWarning
}

func startRunHelp() string {
	return `Run no-mistakes axi run --intent "the user's goal" --yes to validate the current branch`
}

func noRunLogsHelp() []string {
	return []string{
		startRunHelp(),
		"To read another branch's run, name it: `no-mistakes axi logs --run <id> --step <step>`",
	}
}

func newAxiLogsCmd() *cobra.Command {
	var step, runID string
	var full bool
	cmd := &cobra.Command{
		Use:           "logs",
		Short:         "Show one pipeline step's recorded findings and log output",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAxiLogs(cmd, step, runID, full)
		},
	}
	cmd.Flags().StringVar(&step, "step", "", "step name: intent, rebase, quick_test, review, test, document, lint, push, pr, ci, or a repository gate step name (required)")
	cmd.Flags().StringVar(&runID, "run", "", "run ID (default: current branch's active or most recent)")
	cmd.Flags().BoolVar(&full, "full", false, "show the complete summary and the entire log instead of the bounded summary and tail")
	return cmd
}

// validLogStepsHelp names every step whose log this command can read. A
// repository gate keeps its own step log, and the truncation marker a failing
// command gate emits tells the operator to read it with exactly this command,
// so the gate names have to be accepted here.
const validLogStepsHelp = "Valid steps: intent, rebase, quick_test, review, test, document, lint, push, pr, ci, " +
	"or a repository gate step name as shown in `no-mistakes axi status` (for example gate.test.mutation-budget)"

// runAxiLogs renders a step log. It is a read-only query: it does not emit
// telemetry.
func runAxiLogs(cmd *cobra.Command, step, runID string, full bool) error {
	step = strings.TrimSpace(step)
	if step == "" {
		return emitError(cmd, 2, "--step is required",
			validLogStepsHelp)
	}
	step = string(types.NormalizeStepName(types.StepName(step)))
	if !validReadableStep(types.StepName(step)) {
		return emitError(cmd, 2, fmt.Sprintf("unknown step %q", step),
			validLogStepsHelp)
	}

	env, err := openAxiQueryEnv(runID)
	if err != nil {
		return emitError(cmd, 1, err.Error(), repoInitHelp(err)...)
	}
	defer env.close()

	branch, branchErr := currentBranchForRunResolve(cmd.Context())
	if branchErr != nil && runID == "" {
		return emitError(cmd, 1, branchErr.Error())
	}
	run, _, err := resolveRun(env, runID, branch)
	if err != nil {
		return emitError(cmd, 1, err.Error())
	}
	if run == nil {
		if runID != "" {
			return emitError(cmd, 1, fmt.Sprintf("run %q not found", runID))
		}
		help := noRunLogsHelp()
		if branch == "" {
			help = []string{"This worktree has no current branch (detached HEAD), so no run can be attributed to it; inspect a specific run with `no-mistakes axi logs --run <id> --step <step>`, or check out a branch first"}
		}
		return emitError(cmd, 1, "no run found for this branch to read logs from",
			help...)
	}
	steps, err := env.d.GetStepsByRun(run.ID)
	if err != nil {
		return emitError(cmd, 1, fmt.Sprintf("load steps: %v", err))
	}

	fields := []toon.Field{
		{Key: "step", Value: step},
		{Key: "run", Value: run.ID},
	}
	var bounded bool
	for _, s := range steps {
		if string(s.StepName) == step && s.FindingsJSON != nil {
			var recorded []toon.Field
			recorded, bounded = recordedFindingsFields(*s.FindingsJSON, full)
			fields = append(fields, recorded...)
			break
		}
	}
	selectedRunID := ""
	if runID != "" {
		selectedRunID = run.ID
	}
	fullHelp := fmt.Sprintf("Run `%s` to see the complete summary and entire log", axiLogsFullCommand(step, selectedRunID))

	data, err := os.ReadFile(filepath.Join(env.p.RunLogDir(run.ID), step+".log"))
	if err != nil {
		if !os.IsNotExist(err) {
			return emitError(cmd, 1, fmt.Sprintf("read log: %v", err))
		}
		fields = append(fields, toon.Field{Key: "log", Value: fmt.Sprintf("no log recorded for step %q in this run", step)})
		if bounded {
			fields = append(fields, toon.Field{Key: "help", Value: []string{fullHelp}})
		}
		emitDoc(cmd, fields...)
		return nil
	}

	lines := splitLogLines(string(data))
	shown := lines
	lineCount := fmt.Sprintf("%d total", len(lines))
	if !full && len(lines) > logTailLines {
		shown = lines[len(lines)-logTailLines:]
		lineCount = fmt.Sprintf("%d of %d total (tail)", len(shown), len(lines))
		bounded = true
	}
	fields = append(fields,
		toon.Field{Key: "lines", Value: lineCount},
		toon.Field{Key: "log", Value: logRows(shown)},
	)
	if bounded {
		fields = append(fields, toon.Field{Key: "help", Value: []string{fullHelp}})
	}
	emitDoc(cmd, fields...)
	return nil
}

// logRows wraps log lines as single-column rows so the encoder renders them as
// a block array (one line per row) rather than a single inline row.
func logRows(lines []string) []logRow {
	rows := make([]logRow, len(lines))
	for i, l := range lines {
		rows[i] = logRow{Line: l}
	}
	return rows
}

// resolveRun picks the run to inspect: an explicit ID, else the caller's
// current-branch active run, else that branch's most recent run. It returns a
// nil run when the caller's branch has no run of its own, and when the caller
// has a detached HEAD - a detached HEAD owns no branch, so no run can be
// attributed to it.
//
// It deliberately does NOT fall back to the repository's active or most recent
// run on some other branch. One clone commonly has several worktrees sitting on
// different branches, and that fallback handed every branch without a run of
// its own another branch's run under exactly the key a run of the caller's own
// gets - so a terminal run read as though the caller's own work had failed.
// Inspecting a run that is not this branch's is what `--run <id>` is for.
func resolveRun(env *axiEnv, runID, branch string) (*db.Run, []*db.Run, error) {
	if runID != "" {
		run, err := env.d.GetRun(runID)
		if err != nil {
			return nil, nil, fmt.Errorf("get run: %w", err)
		}
		return run, nil, nil
	}
	if branch == "" {
		return nil, nil, nil
	}
	active, err := env.d.GetActiveRun(env.repo.ID, branch)
	if err != nil {
		return nil, nil, fmt.Errorf("get active run: %w", err)
	}
	if active != nil {
		return active, nil, nil
	}
	runs, err := env.d.GetRunsByRepo(env.repo.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("list runs: %w", err)
	}
	for _, run := range runs {
		if run.Branch == branch {
			return run, runs, nil
		}
	}
	return nil, runs, nil
}

func currentBranchForRunResolve(ctx context.Context) (string, error) {
	branch, err := git.CurrentBranch(ctx, ".")
	if err != nil {
		return "", fmt.Errorf("determine current branch: %w", err)
	}
	if branch == "HEAD" {
		return "", nil
	}
	if branch == "" {
		return "", fmt.Errorf("determine current branch: git returned an empty branch name")
	}
	return branch, nil
}

func splitLogLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// parseAddFinding decodes a user-authored finding from a JSON object string.
func parseAddFinding(raw string) (types.Finding, error) {
	var f types.Finding
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return types.Finding{}, err
	}
	if strings.TrimSpace(f.Description) == "" {
		return types.Finding{}, fmt.Errorf("description is required")
	}
	// Driver guidance comes only from --instructions, which keys on gate
	// finding IDs; an added finding has no such ID, so a driver note here
	// would bypass every rule that carries and strips that guidance.
	if f.DriverInstructions != "" {
		return types.Finding{}, fmt.Errorf("driver_instructions cannot be set on an added finding")
	}
	return f, nil
}

// progressPrinter emits step and run status transitions to stderr so a human
// or agent watching the command sees liveness without parsing stdout.
type progressPrinter struct {
	w         io.Writer
	seen      map[string]string
	runStatus string
}

func (p *progressPrinter) update(run *ipc.RunInfo) {
	if p.w == nil {
		return
	}
	if string(run.Status) != p.runStatus {
		p.runStatus = string(run.Status)
		fmt.Fprintf(p.w, "run: %s\n", p.runStatus)
	}
	for _, s := range run.Steps {
		name := string(s.StepName)
		status := string(s.Status)
		if status == string(types.StepStatusPending) {
			continue
		}
		if p.seen[name] != status {
			p.seen[name] = status
			fmt.Fprintf(p.w, "  %s: %s\n", name, status)
		}
	}
}
