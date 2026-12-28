package steps

import (
	"context"
	"errors"
	"fmt"
	"go/build"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/safeurl"
	"github.com/kunchenguid/no-mistakes/internal/shellenv"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const quickTestFailureExcerptMaxBytes = 2000

var errQuickTestTimeout = errors.New("quick test timeout")

// QuickTestStep runs deterministic, change-scoped quick tests after rebase and
// strictly before code review so a failing quick test stops the run immediately
// with zero review agent invocations and zero review tokens spent.
type QuickTestStep struct{}

func (s *QuickTestStep) Name() types.StepName { return types.StepQuickTest }

func (s *QuickTestStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	if sctx.Config != nil && sctx.Config.Test.DisableQuickTest {
		sctx.Log("quick tests disabled by test.quick_test=false")
		return &pipeline.StepOutcome{
			Skipped:    true,
			SkipReason: "disabled by test.quick_test=false",
		}, nil
	}

	baseBranch := effectivePRBaseBranch(sctx)
	baseSHA, err := resolveBranchBaseSHA(sctx.Ctx, sctx, sctx.Run.BaseSHA, baseBranch)
	if err != nil {
		return nil, err
	}
	headSHA := strings.TrimSpace(sctx.Run.HeadSHA)
	if headSHA == "" {
		headSHA, err = stepGitHeadSHA(sctx)
		if err != nil {
			return nil, fmt.Errorf("resolve head SHA: %w", err)
		}
	}

	changedRaw, err := stepGitRunRaw(sctx, "diff", "--name-only", "-z", "--no-renames", baseSHA, headSHA)
	if err != nil {
		return nil, fmt.Errorf("get changed files: %w", err)
	}
	changed := changedPathList(changedRaw)
	slices.Sort(changed)
	if len(changed) == 0 {
		sctx.Log("no changed files relative to base; skipping quick tests")
		return &pipeline.StepOutcome{
			Skipped:    true,
			SkipReason: "no changed files",
		}, nil
	}

	var quickCmd string
	var override config.CommandOverride
	if sctx.Config != nil {
		quickCmd = strings.TrimSpace(sctx.Config.Commands.QuickTest)
		override = sctx.Config.CommandOverrides["quick_test"]
	}

	timeout := quickTestTimeout(sctx)

	if quickCmd != "" || len(override.Additional) > 0 {
		if sctx.Config != nil {
			if err := ensurePrepared(sctx, s.Name()); err != nil {
				return nil, fmt.Errorf("prepare quick test dependencies: %w", err)
			}
			declareCommandOverrides(sctx, "quick_test")
		}
		env := quickTestEnvironment(sctx, baseBranch, baseSHA, headSHA, changed)
		type quickCheck struct {
			command string
			local   bool
		}
		checks := make([]quickCheck, 0, 1+len(override.Additional))
		if quickCmd != "" {
			checks = append(checks, quickCheck{command: quickCmd})
		}
		for _, additional := range override.Additional {
			checks = append(checks, quickCheck{command: additional, local: true})
		}
		for _, check := range checks {
			if err := sctx.Ctx.Err(); err != nil {
				return nil, err
			}
			label := "quick_test command"
			if check.local {
				label = "machine-local quick_test check"
				sctx.Log(fmt.Sprintf("running machine-local quick_test check: %s", check.command))
			} else {
				sctx.Log(fmt.Sprintf("running quick tests: %s", check.command))
			}
			cmdCtx, cancel := context.WithTimeoutCause(sctx.Ctx, timeout, errQuickTestTimeout)
			stopHeartbeat := startConfiguredCommandHeartbeat(sctx, check.command, configuredCommandHeartbeatInterval)
			output, exitCode, runErr := runShellCommandWithPriority(cmdCtx, sctx.WorkDir, env, check.command, override.Nice)
			stopHeartbeat()
			cause := context.Cause(cmdCtx)
			cancel()
			if output != "" {
				logConfiguredCommandOutput(sctx, output, types.StepQuickTest)
			}
			if runErr != nil || exitCode != 0 {
				return nil, formatQuickTestFailure(sctx.Ctx, label, check.command, exitCode, output, cause, runErr, timeout)
			}
		}
		return &pipeline.StepOutcome{}, nil
	}

	// Deterministic built-in fallback for Go modules when no explicit quick_test
	// command is configured: run `go test` on only the changed Go packages.
	if !hasTrustedGoModule(sctx, baseSHA) {
		sctx.Log("no quick_test command configured; skipping quick tests")
		return &pipeline.StepOutcome{
			Skipped:    true,
			SkipReason: "no quick_test command configured",
		}, nil
	}
	if !stepExecutableAvailable(sctx, "go") {
		sctx.Log("go.mod found but go binary not on PATH; skipping built-in quick tests")
		return &pipeline.StepOutcome{
			Skipped:    true,
			SkipReason: "go binary not found on PATH",
		}, nil
	}
	pkgs := changedGoPackages(sctx.WorkDir, changed)
	if len(pkgs) == 0 {
		sctx.Log("no changed Go packages to quick-test; skipping")
		return &pipeline.StepOutcome{
			Skipped:    true,
			SkipReason: "no changed Go packages",
		}, nil
	}

	if sctx.Config != nil {
		if err := ensurePrepared(sctx, s.Name()); err != nil {
			return nil, fmt.Errorf("prepare quick test dependencies: %w", err)
		}
		declareCommandOverrides(sctx, "quick_test")
	}
	env := quickTestEnvironment(sctx, baseBranch, baseSHA, headSHA, changed)
	displayCmd := "go test " + strings.Join(pkgs, " ")
	sctx.Log("running built-in Go quick tests: " + displayCmd)

	cmdCtx, cancel := context.WithTimeoutCause(sctx.Ctx, timeout, errQuickTestTimeout)
	stopHeartbeat := startConfiguredCommandHeartbeat(sctx, displayCmd, configuredCommandHeartbeatInterval)
	output, exitCode, runErr := runQuickTestGo(sctx, cmdCtx, env, pkgs, override.Nice)
	stopHeartbeat()
	cause := context.Cause(cmdCtx)
	cancel()
	if output != "" {
		logConfiguredCommandOutput(sctx, output, types.StepQuickTest)
	}
	if runErr != nil || exitCode != 0 {
		return nil, formatQuickTestFailure(sctx.Ctx, "built-in Go quick test", displayCmd, exitCode, output, cause, runErr, timeout)
	}
	return &pipeline.StepOutcome{}, nil
}

func quickTestTimeout(sctx *pipeline.StepContext) time.Duration {
	if sctx != nil && sctx.Config != nil && sctx.Config.QuickTestTimeout > 0 {
		return sctx.Config.QuickTestTimeout
	}
	return config.DefaultQuickTestTimeout
}

// quickTestEnvironment builds the subprocess environment for quick_test
// commands: the standard configured-command environment (max_build_jobs,
// NO_MISTAKES_GATE=1, package stores, forge context) plus deterministic
// change-scoping variables.
func quickTestEnvironment(sctx *pipeline.StepContext, baseRef, baseSHA, headSHA string, changed []string) []string {
	extra := append([]string(nil), sctx.EnvWithBuildJobs()...)
	extra = append(extra,
		agent.GateRoleEnvVar+"=1",
		"NM_BASE_REF="+baseRef,
		"NM_BASE_SHA="+baseSHA,
		"NM_HEAD_SHA="+headSHA,
		"NM_CHANGED_FILES="+strings.Join(changed, "\n"),
	)
	return stepEnvironmentWith(sctx, extra)
}

func runQuickTestGo(sctx *pipeline.StepContext, ctx context.Context, env []string, pkgs []string, nice int) (string, int, error) {
	args := append([]string{"test"}, pkgs...)
	cmd := stepCmdContext(sctx, ctx, "go", args...)
	cmd.Env = env
	if nice != 0 {
		if nice < 0 || nice > 19 || runtime.GOOS == "windows" {
			return "", -1, fmt.Errorf("unsupported command niceness %d on %s", nice, runtime.GOOS)
		}
		if cmd.Err != nil {
			return "", -1, cmd.Err
		}
		niceCmd := exec.CommandContext(ctx, "nice", append([]string{"-n", strconv.Itoa(nice), cmd.Path}, cmd.Args[1:]...)...)
		niceCmd.Dir = sctx.WorkDir
		niceCmd.Env = env
		cmd = niceCmd
	}
	shellenv.ConfigureCooperativeShellCommand(cmd)
	out, err := shellenv.CombinedOutputShellCommand(cmd)
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode(), nil
		}
		return string(out), -1, fmt.Errorf("run go test: %w", err)
	}
	return string(out), 0, nil
}

// hasTrustedGoModule reports whether the worktree is a Go module whose root
// go.mod already existed at baseSHA (or the repository has no prior base
// commit). Requiring baseSHA to already hold go.mod keeps an untrusted branch
// on a non-Go repository from triggering built-in Go execution by adding a
// go.mod file.
func hasTrustedGoModule(sctx *pipeline.StepContext, baseSHA string) bool {
	info, err := os.Stat(filepath.Join(sctx.WorkDir, "go.mod"))
	if err != nil || info.IsDir() {
		return false
	}
	if baseSHA != "" && !git.IsZeroSHA(baseSHA) && baseSHA != git.EmptyTreeSHA {
		if _, err := stepGitRun(sctx, "cat-file", "-e", baseSHA+":go.mod"); err != nil {
			return false
		}
	}
	return true
}

// changedGoPackages returns the sorted, deduplicated Go package patterns
// (e.g. "./", "./internal/foo") corresponding to changed .go files that belong
// to the root module and still have buildable Go files on disk.
func changedGoPackages(workDir string, changed []string) []string {
	seen := make(map[string]bool)
	var pkgs []string
	for _, file := range changed {
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		dir := path.Dir(file)
		if skipGoPackageDir(dir) {
			continue
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if hasNestedGoMod(workDir, dir) {
			continue
		}
		if !dirHasBuildableGoFiles(workDir, dir) {
			continue
		}
		if dir == "." {
			pkgs = append(pkgs, "./")
		} else {
			pkgs = append(pkgs, "./"+dir)
		}
	}
	slices.Sort(pkgs)
	return pkgs
}

func skipGoPackageDir(dir string) bool {
	if dir == "." || dir == "" {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if seg == "" || seg == "testdata" || seg == "vendor" || strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

func hasNestedGoMod(workDir, dir string) bool {
	if dir == "." || dir == "" {
		return false
	}
	for cur := dir; cur != "." && cur != ""; cur = path.Dir(cur) {
		if info, err := os.Stat(filepath.Join(workDir, filepath.FromSlash(cur), "go.mod")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func dirHasBuildableGoFiles(workDir, dir string) bool {
	absDir := workDir
	if dir != "." && dir != "" {
		absDir = filepath.Join(workDir, filepath.FromSlash(dir))
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return false
	}
	bctx := build.Default
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		match, matchErr := bctx.MatchFile(absDir, entry.Name())
		// Include files whose build header failed to parse so `go test`
		// surfaces the error instead of silently skipping the package.
		if match || matchErr != nil {
			return true
		}
	}
	return false
}

func formatQuickTestFailure(parentCtx context.Context, label, command string, exitCode int, output string, cmdCause, runErr error, timeout time.Duration) error {
	if parentCtx != nil && parentCtx.Err() != nil {
		return fmt.Errorf("%s %q cancelled: %w", label, command, context.Cause(parentCtx))
	}
	excerpt := quickTestErrorExcerpt(output)
	if errors.Is(cmdCause, errQuickTestTimeout) {
		return fmt.Errorf("%s %q timed out after %s%s", label, command, timeout, excerpt)
	}
	if runErr != nil {
		return fmt.Errorf("%s %q failed: %v%s", label, command, runErr, excerpt)
	}
	return fmt.Errorf("%s %q failed (exit code %d)%s", label, command, exitCode, excerpt)
}

func quickTestErrorExcerpt(output string) string {
	trimmed := strings.TrimSpace(safeurl.RedactText(strings.ToValidUTF8(output, "?")))
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= quickTestFailureExcerptMaxBytes {
		return "\n" + trimmed
	}
	start := utf8SafeTailStart(trimmed, len(trimmed)-quickTestFailureExcerptMaxBytes)
	tail := strings.TrimSpace(trimmed[start:])
	return "\n...[truncated; complete output: no-mistakes axi logs --step quick_test --full]\n" + tail
}
