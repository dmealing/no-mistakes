package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestQuickTestConfig_TrustBoundaryAndMerge(t *testing.T) {
	t.Parallel()
	falseVal := false
	trueVal := true

	trusted := &RepoConfig{
		Commands: Commands{QuickTest: "make quick-test"},
		Test:     TestRaw{QuickTest: &trueVal},
	}
	pushed := &RepoConfig{
		Commands: Commands{QuickTest: "evil-cmd"},
		Test:     TestRaw{QuickTest: &falseVal},
	}

	// Default trust policy (allow_repo_commands: false): both commands.quick_test
	// and test.quick_test come from the trusted default branch.
	eff := EffectiveRepoConfig(pushed, trusted, false)
	if eff.Commands.QuickTest != "make quick-test" {
		t.Fatalf("commands.quick_test = %q, want trusted command", eff.Commands.QuickTest)
	}
	if eff.Test.QuickTest == nil || !*eff.Test.QuickTest {
		t.Fatalf("test.quick_test = %v, want trusted true", eff.Test.QuickTest)
	}

	// With allow_repo_commands: true, commands.quick_test follows the commands
	// opt-in, while test.quick_test stays trusted-only so a pushed branch cannot
	// switch off pre-review checks.
	effOptIn := EffectiveRepoConfig(pushed, trusted, true)
	if effOptIn.Commands.QuickTest != "evil-cmd" {
		t.Fatalf("opt-in commands.quick_test = %q, want pushed command", effOptIn.Commands.QuickTest)
	}
	if effOptIn.Test.QuickTest == nil || !*effOptIn.Test.QuickTest {
		t.Fatalf("opt-in test.quick_test = %v, want trusted true", effOptIn.Test.QuickTest)
	}

	// Nil trusted config never lets pushed branch disable test.quick_test or inject commands.
	effNoTrusted := EffectiveRepoConfig(pushed, nil, false)
	if effNoTrusted.Commands.QuickTest != "" {
		t.Fatalf("nil-trusted commands.quick_test = %q, want empty", effNoTrusted.Commands.QuickTest)
	}
	if effNoTrusted.Test.QuickTest != nil {
		t.Fatalf("nil-trusted test.quick_test = %v, want nil", effNoTrusted.Test.QuickTest)
	}

	// Global test.quick_test: false is overridden by trusted repo test.quick_test: true.
	global := DefaultGlobalConfig()
	global.Test.QuickTest = &falseVal
	merged := Merge(global, eff)
	if merged.Test.DisableQuickTest {
		t.Fatalf("DisableQuickTest = true, want false (trusted repo true overrides global false)")
	}
	mergedOff := Merge(global, &RepoConfig{})
	if !mergedOff.Test.DisableQuickTest {
		t.Fatalf("DisableQuickTest = false, want true from global test.quick_test: false")
	}
}

func TestQuickTestTimeout_GlobalConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(path, []byte("quick_test_timeout: 2m30s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadGlobal(path)
	if err != nil {
		t.Fatalf("LoadGlobal valid quick_test_timeout: %v", err)
	}
	want := 150 * time.Second
	if cfg.QuickTestTimeout != want {
		t.Fatalf("QuickTestTimeout = %v, want %v", cfg.QuickTestTimeout, want)
	}
	merged := Merge(cfg, &RepoConfig{})
	if merged.QuickTestTimeout != want {
		t.Fatalf("merged QuickTestTimeout = %v, want %v", merged.QuickTestTimeout, want)
	}

	// Non-positive and malformed values fail closed.
	for _, bad := range []string{"0s", "-1m", "not-a-duration"} {
		if err := os.WriteFile(path, []byte("quick_test_timeout: "+bad+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadGlobal(path); err == nil {
			t.Fatalf("LoadGlobal(%q) succeeded, want error", bad)
		}
	}
}

func TestRepositoryOverrides_QuickTestCommands(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yamlContent := `repository_overrides:
  https://github.com/acme/widget.git:
    commands:
      quick_test:
        additional:
          - "./scripts/quick.sh"
`
	if runtime.GOOS != "windows" {
		yamlContent += "        nice: 5\n"
	}
	if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	global, err := LoadGlobal(path)
	if err != nil {
		t.Fatalf("LoadGlobal with quick_test command override: %v", err)
	}
	merged := MergeForRemote(global, &RepoConfig{}, "git@github.com:acme/widget.git")
	override := merged.CommandOverrides["quick_test"]
	if len(override.Additional) != 1 || override.Additional[0] != "./scripts/quick.sh" {
		t.Fatalf("quick_test additional = %v, want [./scripts/quick.sh]", override.Additional)
	}
	if runtime.GOOS != "windows" && override.Nice != 5 {
		t.Fatalf("quick_test nice = %d, want 5", override.Nice)
	}

	// Empty additional check is still rejected.
	badYAML := `repository_overrides:
  https://github.com/acme/widget.git:
    commands:
      quick_test:
        additional:
          - "   "
`
	if err := os.WriteFile(path, []byte(badYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGlobal(path); err == nil || !strings.Contains(err.Error(), "quick_test") {
		t.Fatalf("LoadGlobal empty quick_test additional err = %v, want error naming quick_test", err)
	}
}
