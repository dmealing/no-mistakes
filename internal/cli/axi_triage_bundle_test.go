package cli

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/triage"
)

const bundleTestRemote = "git@github.com:acme/app.git"

// setBundleConfig writes the global config and points the fixture's
// repository at a remote an override can name.
func setBundleConfig(t *testing.T, p *paths.Paths, yaml string) {
	t.Helper()
	if err := os.WriteFile(p.ConfigFile(), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repos, err := d.GetRepos()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repos {
		if _, err := d.UpdateRepoMetadata(r.ID, bundleTestRemote, r.DefaultBranch); err != nil {
			t.Fatal(err)
		}
	}
}

func bundleConfigOutput(t *testing.T) (string, error) {
	t.Helper()
	cmd := newAxiTriageCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--bundle-config", "--base-branch", "main"})
	err := cmd.Execute()
	return out.String(), err
}

func TestAxiTriageBundleConfigPrintsTheResolvedLimits(t *testing.T) {
	_, p := triageRunFixture(t)
	out, err := bundleConfigOutput(t)
	if want := "bundle:\n  max_tasks: 3\n  max_production_lines: 600\n  max_wait: 2h0m0s\n  merging_deploys: false\n"; err != nil || out != want {
		t.Fatalf("defaults = %q, %v; want %q", out, err, want)
	}

	setBundleConfig(t, p, "bundle: {max_production_lines: 500}\nrepository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_tasks: 2, max_wait: 30m, merging_deploys: true}\n")
	want := "bundle:\n  max_tasks: 2\n  max_production_lines: 500\n  max_wait: 30m0s\n  merging_deploys: true\n"
	if out, err = bundleConfigOutput(t); err != nil || out != want {
		t.Fatalf("override = %q, %v; want %q", out, err, want)
	}
	// The full check reports the same block.
	commitLines(t, "a.go", 5, "feat: one")
	if out := runAxiTriageForTest(t); !strings.Contains(out, want) {
		t.Fatalf("axi triage lacks the resolved limits:\n%s", out)
	}

	// A caller must not act on defaults the machine did not choose.
	setBundleConfig(t, p, "bundle: {max_tasks: 0}\n")
	out, err = bundleConfigOutput(t)
	if code, ok := err.(*exitError); !ok || code.code != 2 || !strings.Contains(out, "max_tasks must be 1") {
		t.Fatalf("invalid config: %v\n%s", err, out)
	}
}

func TestAxiRunEnforcesTheRepositoryTaskLimit(t *testing.T) {
	launched, p := triageRunFixture(t)
	setBundleConfig(t, p, "repository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_tasks: 2}\n")
	commitLines(t, "a.go", 5, "feat: one [app-1]")
	commitLines(t, "b.go", 5, "chore: two [app-2]")
	if out, err := runAxiTriageRawForTest(t, false); err != nil || !strings.Contains(out, "verdict: go") {
		t.Fatalf("two tasks: %v\n%s", err, out)
	}
	commitLines(t, "c.go", 5, "refactor: three [app-3]")
	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, string(triage.RuleBundleOverLimit)) || !strings.Contains(out, "over the limit of 2 tasks") || len(*launched) != 0 {
		t.Fatalf("launched=%v output:\n%s", *launched, out)
	}
}

func TestAxiTriageHoldsUsesEachProjectsMaxWait(t *testing.T) {
	_, p := triageRunFixture(t)
	setBundleConfig(t, p, "bundle: {max_wait: 3h}\nrepository_overrides:\n  https://github.com/acme/app:\n    bundle: {max_wait: 30m}\n  https://github.com/acme/unregistered:\n    bundle: {max_wait: 20m}\n")
	for _, repo := range []string{"github.com/acme/app", "github.com/acme/unregistered", "github.com/acme/other"} {
		if _, err := triage.PutBundleHold(p.Root(), triage.BundleHold{
			Repository: repo, Branch: "fm/a", Head: strings.Repeat("e", 40), ProductionLines: 5,
			Dirs: []string{"."}, Review: triage.ReviewCheap, At: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	}
	cmd, out := triageCmdForTest()
	if err := runAxiTriageHolds(cmd); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"overdue: 2", "30m0s,hold overdue", "20m0s,hold overdue", "3h0m0s,held"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("--holds lacks %q:\n%s", want, out)
		}
	}
}
