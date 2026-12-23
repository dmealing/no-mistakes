package steps

import (
	"runtime"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

// Every way a configured command is started must see the cap, and none may see
// a changed environment while max_build_jobs is 0.
func TestConfiguredCommands_BuildJobsEnvironment(t *testing.T) {
	t.Setenv("GOMAXPROCS", "64")
	t.Setenv("MAVEN_OPTS", "-Xmx1g")
	t.Setenv("NM_BUILD_JOBS", "unset")
	command := `printf '%s|%s|%s' "$GOMAXPROCS" "$NM_BUILD_JOBS" "$MAVEN_OPTS"`
	if runtime.GOOS == "windows" {
		command = "echo %GOMAXPROCS%^|%NM_BUILD_JOBS%^|%MAVEN_OPTS%"
	}
	runners := map[string]func(*pipeline.StepContext) (string, int, error){
		"custom gate": func(sctx *pipeline.StepContext) (string, int, error) { return runStepShellCommand(sctx, command) },
	}
	for _, name := range []string{"prepare", "lint", "test"} {
		runners[name] = func(sctx *pipeline.StepContext) (string, int, error) {
			return runRepositoryCommand(sctx, name, command)
		}
	}
	for name, run := range runners {
		for _, tc := range []struct {
			name string
			jobs int
			env  []string
			want string
		}{
			{"disabled", 0, nil, "64|unset|-Xmx1g"},
			{"capped", 4, nil, "4|4|-Xmx1g -XX:ActiveProcessorCount=4"},
			{"explicit override wins", 4, []string{"GOMAXPROCS=2"}, "2|4|-Xmx1g -XX:ActiveProcessorCount=4"},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				sctx := commandOverrideContext(t, config.CommandOverride{})
				sctx.Config.MaxBuildJobs = tc.jobs
				sctx.Env = tc.env
				out, code, err := run(sctx)
				if err != nil || code != 0 || strings.TrimSpace(out) != tc.want {
					t.Fatalf("command saw (%q, %d, %v), want %q", out, code, err, tc.want)
				}
			})
		}
	}
}

// The Lint and Test steps themselves must hand the cap to commands.lint and
// commands.test, and follow a value that changes between steps.
func TestLintAndTestSteps_RunConfiguredCommandsUnderTheCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell assertion")
	}
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	jobs := 7
	check := func(want string) string {
		return `test "$NM_BUILD_JOBS" = ` + want + ` && test "$CARGO_BUILD_JOBS" = ` + want
	}

	sctx := newTestContextWithDBRecords(t, nil, dir, baseSHA, headSHA, config.Commands{Lint: check("7"), Test: check("3")})
	sctx.MaxBuildJobs = func() int { return jobs }
	outcome, err := (&LintStep{}).Execute(sctx)
	if err != nil || outcome.ExitCode != 0 || outcome.NeedsApproval {
		t.Fatalf("lint = %+v, %v; want commands.lint to see the cap", outcome, err)
	}
	jobs = 3
	_, results, err := runConfiguredChecks(sctx, "test", sctx.Config.Commands.Test)
	if err != nil || len(results) != 1 || results[0].ExitCode != 0 {
		t.Fatalf("test = %+v, %v; want commands.test to see the new cap", results, err)
	}
}
