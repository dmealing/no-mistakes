package shellenv

import (
	"runtime"
	"strconv"
	"strings"
)

// buildJobsKeys are the variables that directly bound how many workers a build
// or test tool starts. JAVA_TOOL_OPTIONS and JDK_JAVA_OPTIONS are left out
// because the JVM announces them on stderr, and MAKEFLAGS because -j breaks
// makefiles that rely on undeclared target ordering.
var buildJobsKeys = []string{
	"CARGO_BUILD_JOBS",
	"RUST_TEST_THREADS",
	"RAYON_NUM_THREADS",
	"GOMAXPROCS",
	"CMAKE_BUILD_PARALLEL_LEVEL",
	"OMP_NUM_THREADS",
	"OPENBLAS_NUM_THREADS",
	"ORG_GRADLE_WORKERS_MAX",
	"NM_BUILD_JOBS",
}

// buildJobsFlags are the option variables that also carry unrelated flags, so
// the cap is appended to the inherited value instead of replacing it.
var buildJobsFlags = []struct {
	key   string
	flags []string
}{
	{"MAVEN_OPTS", []string{"-XX:ActiveProcessorCount"}},
	{"GRADLE_OPTS", []string{"-Dorg.gradle.workers.max", "-XX:ActiveProcessorCount"}},
}

// WithBuildJobs returns the environment overrides that cap build and test
// tools at jobs workers, followed by overrides. inherited is the environment
// the subprocess starts from; it supplies the flags MAVEN_OPTS and GRADLE_OPTS
// already hold, and a cap flag found there is kept. A variable present in
// overrides is the caller's own choice and is not capped. When jobs is not
// positive, overrides is returned unchanged. Neither input is modified.
func WithBuildJobs(inherited, overrides []string, jobs int) []string {
	if jobs <= 0 {
		return overrides
	}
	n := strconv.Itoa(jobs)
	env := make([]string, 0, len(buildJobsKeys)+len(buildJobsFlags)+len(overrides))
	for _, key := range buildJobsKeys {
		if _, explicit := lastEnvValue(overrides, key); !explicit {
			env = append(env, key+"="+n)
		}
	}
	for _, option := range buildJobsFlags {
		if _, explicit := lastEnvValue(overrides, option.key); explicit {
			continue
		}
		value, _ := lastEnvValue(inherited, option.key)
		for _, flag := range option.flags {
			if strings.Contains(value, flag) {
				continue
			}
			if value != "" {
				value += " "
			}
			value += flag + "=" + n
		}
		env = append(env, option.key+"="+value)
	}
	return append(env, overrides...)
}

// lastEnvValue returns the value a subprocess would see for key: the last
// entry wins, and names are case-insensitive on Windows.
func lastEnvValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && (name == key || runtime.GOOS == "windows" && strings.EqualFold(name, key)) {
			return value, true
		}
	}
	return "", false
}
