package pipeline

import (
	"os"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/shellenv"
)

// SetMaxBuildJobs installs the source of the current max_build_jobs value. It
// is read for every configured command and agent invocation, so a config edit
// reaches a run that is already executing. Without one, the value the run
// started with applies.
func (e *Executor) SetMaxBuildJobs(fn func() int) {
	e.maxBuildJobs = fn
}

// EnvWithBuildJobs returns sctx.Env plus the overrides that cap build and test
// parallelism at the current max_build_jobs. Explicit entries in sctx.Env win.
func (sctx *StepContext) EnvWithBuildJobs() []string {
	return envWithBuildJobs(sctx.MaxBuildJobs, sctx.Config, sctx.Env)
}

func envWithBuildJobs(live func() int, cfg *config.Config, env []string) []string {
	jobs := 0
	if live != nil {
		jobs = live()
	} else if cfg != nil {
		jobs = cfg.MaxBuildJobs
	}
	return shellenv.WithBuildJobs(os.Environ(), env, jobs)
}
