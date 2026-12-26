package steps

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/safeurl"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/shellenv"
	"github.com/kunchenguid/no-mistakes/internal/winproc"
)

func envValue(env []string, key string) (string, bool) {
	return envValueForOS(env, key, runtime.GOOS)
}

func envValueForOS(env []string, key, goos string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true
		}
		if goos == "windows" && len(entry) >= len(prefix) && strings.EqualFold(entry[:len(prefix)], prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}

func envKey(entry string) string {
	key, _, found := strings.Cut(entry, "=")
	if !found {
		key = entry
	}
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func mergeEnv(extra []string) []string {
	if len(extra) == 0 {
		return nil
	}
	merged := make([]string, 0, len(os.Environ())+len(extra))
	overrides := make(map[string]string, len(extra))
	for _, entry := range extra {
		overrides[envKey(entry)] = entry
	}
	for _, entry := range os.Environ() {
		key := envKey(entry)
		if override, ok := overrides[key]; ok {
			merged = append(merged, override)
			delete(overrides, key)
			continue
		}
		merged = append(merged, entry)
	}
	for _, entry := range extra {
		key := envKey(entry)
		if override, ok := overrides[key]; ok {
			merged = append(merged, override)
			delete(overrides, key)
		}
	}
	return merged
}

func executableCandidates(name string, env []string) []string {
	return executableCandidatesForOS(runtime.GOOS, name, env)
}

func executableCandidatesForOS(goos, name string, env []string) []string {
	candidates := []string{name}
	if goos != "windows" || filepath.Ext(name) != "" {
		return candidates
	}
	pathExt := ".COM;.EXE;.BAT;.CMD"
	if customPathExt, ok := envValueForOS(env, "PATHEXT", goos); ok {
		pathExt = customPathExt
	}
	for _, ext := range strings.Split(pathExt, ";") {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}
		candidates = append(candidates, name+ext)
	}
	return candidates
}

func findInCustomPath(workDir string, env []string, name string) string {
	customPath, ok := envValue(env, "PATH")
	if !ok {
		return ""
	}
	for _, dir := range filepath.SplitList(customPath) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workDir, dir)
		}
		for _, candidateName := range executableCandidates(name, env) {
			candidate := filepath.Join(dir, candidateName)
			if fi, err := os.Stat(candidate); err == nil && pathCandidateUsable(runtime.GOOS, candidate, fi) {
				return candidate
			}
		}
	}
	return ""
}

func pathCandidateUsable(goos, path string, fi os.FileInfo) bool {
	if fi.IsDir() {
		return false
	}
	if goos == "windows" {
		return filepath.Ext(path) != ""
	}
	return fi.Mode().Perm()&0o111 != 0
}

func missingFromCustomPath(env []string, name string) string {
	customPath, ok := envValue(env, "PATH")
	if !ok {
		return ""
	}
	missing := filepath.Join(".", executableCandidates(name, env)[0])
	for _, dir := range filepath.SplitList(customPath) {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		return filepath.Join(dir, executableCandidates(name, env)[0])
	}
	return missing
}

// stepCmd creates an exec.Cmd that inherits the StepContext's extra Env, if any.
// When sctx.Env overrides PATH, the binary is resolved from the overridden PATH
// so that tests can inject fake binaries without modifying the process environment.
func stepCmd(sctx *pipeline.StepContext, name string, args ...string) *exec.Cmd {
	return stepCmdContext(sctx, sctx.Ctx, name, args...)
}

func stepCmdContext(sctx *pipeline.StepContext, ctx context.Context, name string, args ...string) *exec.Cmd {
	resolved := name
	missingFromPath := false
	if len(sctx.Env) > 0 && !hasExecutablePathSeparator(name) {
		if candidate := findInCustomPath(sctx.WorkDir, sctx.Env, name); candidate != "" {
			resolved = candidate
		} else if _, ok := envValue(sctx.Env, "PATH"); ok {
			resolved = missingFromCustomPath(sctx.Env, name)
			missingFromPath = true
		}
	}
	cmd := exec.CommandContext(ctx, resolved, args...)
	cmd.Dir = sctx.WorkDir
	winproc.Harden(cmd)
	if env := stepEnvironment(sctx); env != nil {
		cmd.Env = env
	}
	if missingFromPath {
		cmd.Err = &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return cmd
}

func stepEnvironment(sctx *pipeline.StepContext) []string {
	return stepEnvironmentWith(sctx, sctx.Env)
}

// commandEnvironment is stepEnvironment for a configured command, which also
// runs under the current max_build_jobs cap and exports NO_MISTAKES_GATE=1
// (matching agent subprocesses) so repo test runners recognize they are
// already running inside a gate slot. Call it once per command, so each one
// sees the value in force when it starts.
func commandEnvironment(sctx *pipeline.StepContext) []string {
	extra := append([]string(nil), sctx.EnvWithBuildJobs()...)
	extra = append(extra, agent.GateRoleEnvVar+"=1")
	return stepEnvironmentWith(sctx, extra)
}

func stepEnvironmentWith(sctx *pipeline.StepContext, extra []string) []string {
	env := mergeEnv(extra)
	if !sctx.RunEnvironment.Empty() {
		env = sctx.RunEnvironment.Apply(env)
	}
	if sctx.ForgeContext != nil && !sctx.ForgeContext.Environment.Empty() {
		env = sctx.ForgeContext.Environment.Apply(env)
	}
	return env
}

// stepGitRun runs git with the StepContext's environment plus the standard
// non-interactive git overrides. It is like git.Run but respects sctx.Env so
// step-scoped PATH and credential environment stay in effect.
func stepGitRun(sctx *pipeline.StepContext, args ...string) (string, error) {
	out, err := stepGitRunRaw(sctx, args...)
	return strings.TrimSpace(out), err
}

// stepGitRunRaw preserves NUL-delimited paths and porcelain status columns.
func stepGitRunRaw(sctx *pipeline.StepContext, args ...string) (string, error) {
	cmd := stepCmd(sctx, "git", args...)
	cmd.Env = git.NonInteractiveEnvFrom(cmd.Env, sctx.WorkDir)
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("git %s: %w: %s", safeurl.RedactText(strings.Join(args, " ")), err, safeurl.RedactText(stderr))
	}
	return string(out), nil
}

// stepGitRunTree is stepGitRun for a read that only its context deadline can
// end, such as ls-remote against a peer that never answers. cmd.Output returns
// after every process holding its pipes has exited, and cancelling the context
// kills git alone: a transport helper it started (ssh, git-remote-https, or the
// real git.exe behind the cmd\git.exe launcher on Windows) keeps the pipes open
// and the read hangs. shellenv ends the whole process tree on cancellation.
func stepGitRunTree(sctx *pipeline.StepContext, args ...string) (string, error) {
	cmd := stepCmd(sctx, "git", args...)
	cmd.Env = git.NonInteractiveEnvFrom(cmd.Env, sctx.WorkDir)
	// OutputShellCommand never fills ExitError.Stderr, so capture it here.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	shellenv.ConfigureShellCommand(cmd)
	out, err := shellenv.OutputShellCommand(cmd)
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", safeurl.RedactText(strings.Join(args, " ")), err, safeurl.RedactText(strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSpace(string(out)), nil
}

// stepGitRunEnv is stepGitRun with extra environment variables appended after
// the step environment, for commands that read identity from GIT_* variables.
func stepGitRunEnv(sctx *pipeline.StepContext, extraEnv []string, args ...string) (string, error) {
	cmd := stepCmd(sctx, "git", args...)
	cmd.Env = append(git.NonInteractiveEnvFrom(cmd.Env, sctx.WorkDir), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("git %s: %w: %s", safeurl.RedactText(strings.Join(args, " ")), err, safeurl.RedactText(stderr))
	}
	return strings.TrimSpace(string(out)), nil
}

func stepGitHeadSHA(sctx *pipeline.StepContext) (string, error) {
	return stepGitRun(sctx, "rev-parse", "HEAD")
}

func stepGitPush(sctx *pipeline.StepContext, remote, ref, expectedSHA string, forceWithLease bool) error {
	args := []string{"push", remote}
	if forceWithLease {
		if expectedSHA != "" {
			args = append(args, fmt.Sprintf("--force-with-lease=%s:%s", ref, expectedSHA))
		} else {
			args = append(args, "--force-with-lease")
		}
	}
	args = append(args, "HEAD:"+ref)
	_, err := stepGitRun(sctx, args...)
	return err
}

// stepGitPushCommit pushes an explicit commit to a remote ref with the
// StepContext's environment, mirroring git.PushCommit's argument assembly. The
// explicit source SHA (rather than HEAD) is what lets a caller publish exactly
// the commit it verified, even if the worktree moves underneath it.
func stepGitPushCommit(sctx *pipeline.StepContext, remote, commitSHA, ref, expectedSHA string, forceWithLease bool) error {
	args := []string{"push", remote}
	if forceWithLease {
		if expectedSHA != "" {
			args = append(args, fmt.Sprintf("--force-with-lease=%s:%s", ref, expectedSHA))
		} else {
			args = append(args, "--force-with-lease")
		}
	}
	args = append(args, commitSHA+":"+ref)
	_, err := stepGitRun(sctx, args...)
	return err
}

// stepCLIAvailable checks whether the provider CLI binary is available,
// respecting any custom PATH in sctx.Env.
func stepCLIAvailable(sctx *pipeline.StepContext, provider scm.Provider) bool {
	return stepExecutableAvailable(sctx, provider.CLIName())
}

func stepExecutableAvailable(sctx *pipeline.StepContext, name string) bool {
	if name == "" {
		return false
	}
	if hasExecutablePathSeparator(name) {
		candidate := name
		if !filepath.IsAbs(candidate) && sctx.WorkDir != "" {
			candidate = filepath.Join(sctx.WorkDir, candidate)
		}
		fi, err := os.Stat(candidate)
		return err == nil && pathCandidateUsable(runtime.GOOS, candidate, fi)
	}
	if len(sctx.Env) == 0 {
		_, err := exec.LookPath(name)
		return err == nil
	}
	if candidate := findInCustomPath(sctx.WorkDir, sctx.Env, name); candidate != "" {
		return true
	}
	_, ok := envValue(sctx.Env, "PATH")
	if ok {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

func hasExecutablePathSeparator(name string) bool {
	return strings.ContainsRune(name, filepath.Separator) || (filepath.Separator != '/' && strings.ContainsRune(name, '/'))
}

// stepAuthConfigured checks whether the provider CLI is authenticated,
// using sctx.Env to resolve the binary and pass environment variables.
func stepAuthConfigured(sctx *pipeline.StepContext, provider scm.Provider) bool {
	args := provider.AuthCheckCommand()
	if len(args) == 0 {
		return false
	}
	cmd := stepCmd(sctx, args[0], args[1:]...)
	return cmd.Run() == nil
}

// runShellCommand executes a shell command and returns stdout+stderr, exit code, and error.
// A non-zero exit code is not treated as an error - only exec failures return error.
func runShellCommand(ctx context.Context, dir, cmdStr string) (string, int, error) {
	return runShellCommandWithEnv(ctx, dir, nil, cmdStr)
}

// configuredCommandHeartbeatInterval paces the step-activity heartbeat while a
// configured commands.* invocation runs. It must stay well under the default
// step_quiet_warning (10m) and step_stall_timeout (1h): configured commands
// are captured with buffered combined output, so without the heartbeat a
// legitimately long command (a 1h+ test suite) would look completely silent
// and be killed by the daemon's dead-run watchdog mid-run. A package var so
// tests can shorten it.
var configuredCommandHeartbeatInterval = 4 * time.Minute

// runStepShellCommand runs a repository custom gate command, heartbeating the step's activity while the command is in flight.
// The heartbeat records what the daemon knows first-hand - it is still
// synchronously waiting on the live command it launched - and names the
// command plus elapsed time so `axi status` last_activity stays honest.
func runStepShellCommand(sctx *pipeline.StepContext, cmdStr string) (string, int, error) {
	stop := startConfiguredCommandHeartbeat(sctx, cmdStr, configuredCommandHeartbeatInterval)
	defer stop()
	return runShellCommandWithProcessEnv(sctx.Ctx, sctx.WorkDir, commandEnvironment(sctx), cmdStr)
}

// startConfiguredCommandHeartbeat periodically touches the step's activity row
// until the returned stop func is called. Callers without a recorded step
// (nil DB or empty StepResultID) get a no-op.
func startConfiguredCommandHeartbeat(sctx *pipeline.StepContext, cmdStr string, interval time.Duration) func() {
	if sctx == nil || sctx.DB == nil || sctx.StepResultID == "" || interval <= 0 {
		return func() {}
	}
	command := cmdStr
	if len(command) > 120 {
		command = command[:120] + "..."
	}
	started := time.Now()
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				text := fmt.Sprintf("waiting on configured command (%s elapsed): %s", time.Since(started).Truncate(time.Second), command)
				if err := sctx.DB.TouchStepActivity(sctx.StepResultID, text); err != nil {
					slog.Warn("failed to heartbeat configured command activity", "step_result_id", sctx.StepResultID, "error", err)
				}
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

func runShellCommandWithEnv(ctx context.Context, dir string, env []string, cmdStr string) (string, int, error) {
	if len(env) > 0 {
		env = mergeEnv(env)
	}
	return runShellCommandWithProcessEnv(ctx, dir, env, cmdStr)
}

func runShellCommandWithProcessEnv(ctx context.Context, dir string, env []string, cmdStr string) (string, int, error) {
	return runShellCommandWithPriority(ctx, dir, env, cmdStr, 0)
}

func runShellCommandWithPriority(ctx context.Context, dir string, env []string, cmdStr string, nice int) (string, int, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/c", cmdStr)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", shellenv.OwnOOMScoreScript(cmdStr))
	}
	if nice != 0 {
		if nice < 0 || nice > 19 || runtime.GOOS == "windows" {
			return "", -1, fmt.Errorf("unsupported command niceness %d on %s", nice, runtime.GOOS)
		}
		if cmd.Err != nil {
			return "", -1, cmd.Err
		}
		// Run the already-resolved shell under nice with the same arguments.
		cmd = exec.CommandContext(ctx, "nice", append([]string{"-n", strconv.Itoa(nice), cmd.Path}, cmd.Args[1:]...)...)
	}
	shellenv.ConfigureCooperativeShellCommand(cmd)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	out, err := shellenv.CombinedOutputShellCommand(cmd)
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode(), nil
		}
		return string(out), -1, fmt.Errorf("run command %q: %w", cmdStr, err)
	}
	return string(out), 0, nil
}
