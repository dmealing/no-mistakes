package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestCIMode_DefaultsToLocalWhenKeyAbsent(t *testing.T) {
	cfg, err := LoadGlobal(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIMode != CIModeLocal {
		t.Fatalf("missing file ci_mode = %q, want %q", cfg.CIMode, CIModeLocal)
	}
	cfg, err = LoadGlobalFromBytes([]byte("log_level: info\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIMode != CIModeLocal {
		t.Fatalf("absent key ci_mode = %q, want %q", cfg.CIMode, CIModeLocal)
	}
	if merged := Merge(cfg, &RepoConfig{}); merged.CIMode != CIModeLocal {
		t.Fatalf("merged ci_mode = %q, want %q", merged.CIMode, CIModeLocal)
	}
}

func TestCIMode_ParsesGitHubAndRejectsUnknown(t *testing.T) {
	cfg, err := LoadGlobalFromBytes([]byte("ci_mode: github\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIMode != CIModeGitHub {
		t.Fatalf("ci_mode = %q, want %q", cfg.CIMode, CIModeGitHub)
	}
	if merged := Merge(cfg, &RepoConfig{}); merged.CIMode != CIModeGitHub {
		t.Fatalf("merged ci_mode = %q, want %q", merged.CIMode, CIModeGitHub)
	}
	if _, err := LoadGlobalFromBytes([]byte("ci_mode: forge\n")); err == nil || !strings.Contains(err.Error(), "ci_mode") {
		t.Fatalf("unknown ci_mode error = %v, want ci_mode parse error", err)
	}
}

func TestCIMode_SkipSteps(t *testing.T) {
	got := CIModeLocal.SkipSteps([]types.StepName{types.StepReview, types.StepCI})
	if want := []types.StepName{types.StepReview, types.StepCI}; !reflect.DeepEqual(got, want) {
		t.Fatalf("local skips = %v, want %v (ci exactly once)", got, want)
	}
	if got := CIModeLocal.SkipSteps(nil); !reflect.DeepEqual(got, []types.StepName{types.StepCI}) {
		t.Fatalf("local skips from nil = %v, want [ci]", got)
	}
	if got := CIModeGitHub.SkipSteps([]types.StepName{types.StepReview}); !reflect.DeepEqual(got, []types.StepName{types.StepReview}) {
		t.Fatalf("github skips = %v, want [review] unchanged", got)
	}
	if got := CIMode("").SkipSteps(nil); !reflect.DeepEqual(got, []types.StepName{types.StepCI}) {
		t.Fatalf("unset mode skips = %v, want [ci] (local is the default)", got)
	}
	if got := CIModeGitHub.SkipSteps(nil); got != nil {
		t.Fatalf("github skips from nil = %v, want nil", got)
	}
}

func TestLaunchSkipSteps_ReadsGlobalConfigFromNMHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("NM_HOME", home)
	if got := LaunchSkipSteps(nil); !reflect.DeepEqual(got, []types.StepName{types.StepCI}) {
		t.Fatalf("launch skips with no config = %v, want [ci]", got)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("ci_mode: github\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LaunchSkipSteps(nil); got != nil {
		t.Fatalf("launch skips in github mode = %v, want nil", got)
	}
}

func TestDefaultConfigYAML_DocumentsCIModeWithoutSettingIt(t *testing.T) {
	if !strings.Contains(defaultConfigYAML, "# ci_mode: local") {
		t.Fatal("default config template must document ci_mode")
	}
	cfg, err := LoadGlobalFromBytes([]byte(defaultConfigYAML))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIMode != CIModeLocal {
		t.Fatalf("template ci_mode = %q, want %q", cfg.CIMode, CIModeLocal)
	}
}

func TestCIMode_RepositoryOverridePrecedenceAndNormalization(t *testing.T) {
	globalYAML := `
ci_mode: local
repository_overrides:
  https://github.com/acme/widget.git:
    ci_mode: github
  git@github.com:acme/inherit.git:
    pr:
      appendix: collapsed
`
	cfg, err := LoadGlobalFromBytes([]byte(globalYAML))
	if err != nil {
		t.Fatalf("LoadGlobalFromBytes: %v", err)
	}

	// Global default local + per-repo override github matches equivalent SSH/HTTPS/.git variants.
	for _, remote := range []string{
		"https://github.com/acme/widget.git",
		"https://github.com/acme/widget",
		"git@github.com:Acme/Widget.git",
		"ssh://git@github.com/acme/widget",
	} {
		if got := MergeForRemote(cfg, &RepoConfig{}, remote).CIMode; got != CIModeGitHub {
			t.Errorf("MergeForRemote(%q).CIMode = %q, want %q", remote, got, CIModeGitHub)
		}
		if got := cfg.CIModeForRemote(remote); got != CIModeGitHub {
			t.Errorf("CIModeForRemote(%q) = %q, want %q", remote, got, CIModeGitHub)
		}
	}

	// Matching override without ci_mode inherits global ci_mode.
	if got := MergeForRemote(cfg, &RepoConfig{}, "https://github.com/acme/inherit").CIMode; got != CIModeLocal {
		t.Fatalf("inherit override ci_mode = %q, want %q", got, CIModeLocal)
	}
	// Unmatched remote inherits global ci_mode.
	if got := MergeForRemote(cfg, &RepoConfig{}, "https://github.com/acme/other.git").CIMode; got != CIModeLocal {
		t.Fatalf("unmatched remote ci_mode = %q, want %q", got, CIModeLocal)
	}
}

func TestCIMode_GlobalGitHubWithLocalRepositoryOverride(t *testing.T) {
	globalYAML := `
ci_mode: github
repository_overrides:
  git@github.com:acme/local-only.git:
    ci_mode: local
  https://github.com/acme/inherit.git:
    pr:
      appendix: minimal
`
	cfg, err := LoadGlobalFromBytes([]byte(globalYAML))
	if err != nil {
		t.Fatalf("LoadGlobalFromBytes: %v", err)
	}

	if got := MergeForRemote(cfg, &RepoConfig{}, "https://github.com/acme/local-only").CIMode; got != CIModeLocal {
		t.Fatalf("local override ci_mode = %q, want %q", got, CIModeLocal)
	}
	if got := MergeForRemote(cfg, &RepoConfig{}, "git@github.com:acme/inherit.git").CIMode; got != CIModeGitHub {
		t.Fatalf("inherit override ci_mode = %q, want %q", got, CIModeGitHub)
	}
	if got := MergeForRemote(cfg, &RepoConfig{}, "https://github.com/acme/other").CIMode; got != CIModeGitHub {
		t.Fatalf("unmatched remote ci_mode = %q, want %q", got, CIModeGitHub)
	}
}

func TestCIMode_RejectsInvalidRepositoryOverride(t *testing.T) {
	_, err := LoadGlobalFromBytes([]byte(`
repository_overrides:
  https://github.com/acme/widget.git:
    ci_mode: bogus
`))
	if err == nil {
		t.Fatal("expected error for invalid per-repo ci_mode")
	}
	for _, want := range []string{"ci_mode", "github.com/acme/widget"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want substring %q", err.Error(), want)
		}
	}
}

func TestCIMode_RepoConfigCannotOverride(t *testing.T) {
	global, err := LoadGlobalFromBytes([]byte("ci_mode: local\n"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := LoadRepoFromBytes([]byte("ci_mode: github\nrepository_overrides:\n  https://github.com/acme/widget.git:\n    ci_mode: github\n"))
	if err != nil {
		t.Fatalf("LoadRepoFromBytes: %v", err)
	}
	merged := MergeForRemote(global, repo, "https://github.com/acme/widget.git")
	if merged.CIMode != CIModeLocal {
		t.Fatalf("repo config overrode ci_mode to %q, want %q", merged.CIMode, CIModeLocal)
	}
}

func TestLaunchSkipStepsForRemote_HonorsRepositoryOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("NM_HOME", home)
	cfgYAML := `
ci_mode: local
repository_overrides:
  https://github.com/acme/upstream.git:
    ci_mode: github
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Matching remote (via SSH form) runs CI -> does not add StepCI.
	if got := ConfiguredCIModeForRemote("git@github.com:acme/upstream.git"); got != CIModeGitHub {
		t.Fatalf("ConfiguredCIModeForRemote(upstream) = %q, want %q", got, CIModeGitHub)
	}
	if got := LaunchSkipStepsForRemote("git@github.com:acme/upstream.git", nil); got != nil {
		t.Fatalf("LaunchSkipStepsForRemote(upstream) = %v, want nil", got)
	}
	if got := LaunchSkipStepsForRemote("git@github.com:acme/upstream.git", []types.StepName{types.StepReview}); !reflect.DeepEqual(got, []types.StepName{types.StepReview}) {
		t.Fatalf("LaunchSkipStepsForRemote(upstream, [review]) = %v, want [review]", got)
	}
	// Non-matching remote keeps global local -> adds StepCI.
	if got := LaunchSkipStepsForRemote("https://github.com/acme/other.git", nil); !reflect.DeepEqual(got, []types.StepName{types.StepCI}) {
		t.Fatalf("LaunchSkipStepsForRemote(other) = %v, want [ci]", got)
	}

	// Flip: global github + per-repo local -> skips StepCI for that repo only.
	cfgYAML = `
ci_mode: github
repository_overrides:
  git@github.com:acme/local-repo.git:
    ci_mode: local
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LaunchSkipStepsForRemote("https://github.com/acme/local-repo", nil); !reflect.DeepEqual(got, []types.StepName{types.StepCI}) {
		t.Fatalf("LaunchSkipStepsForRemote(local-repo) = %v, want [ci]", got)
	}
	if got := LaunchSkipStepsForRemote("https://github.com/acme/other", nil); got != nil {
		t.Fatalf("LaunchSkipStepsForRemote(other) = %v, want nil", got)
	}
}
