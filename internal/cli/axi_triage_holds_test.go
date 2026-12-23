package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/triage"
)

func triageCmdForTest() (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return cmd, &out
}

// fixtureProjectKey is the project key the fixture's registered repository
// resolves to.
func fixtureProjectKey(t *testing.T, p *paths.Paths) string {
	t.Helper()
	d, err := db.OpenReadOnly(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repos, err := d.GetRepos()
	if err != nil || len(repos) == 0 {
		t.Fatalf("repos = %v, %v", repos, err)
	}
	return triage.ProjectKey(repos[0].UpstreamURL)
}

// holdSibling puts another branch of the fixture's project on the hold list,
// held since age ago.
func holdSibling(t *testing.T, p *paths.Paths, branch string, lines int, dirs []string, age time.Duration) {
	t.Helper()
	if _, err := triage.PutBundleHold(p.Root(), triage.BundleHold{
		Repository: fixtureProjectKey(t, p), Branch: branch, Head: strings.Repeat("e", 40),
		ProductionLines: lines, Dirs: dirs, Review: triage.ReviewCheap,
		At: time.Now().Add(-age).UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAxiTriageHoldReleaseAndHolds(t *testing.T) {
	launched, p := triageRunFixture(t)
	commitLines(t, "a.go", 40, "fix: one thing")

	cmd, out := triageCmdForTest()
	if err := runAxiTriageHold(cmd, triageOptions{offline: true}, "waiting for the api fix"); err != nil {
		t.Fatalf("--hold: %v\n%s", err, out)
	}
	for _, want := range []string{"branch: feature/omit", "production_lines: 40", "review: cheap", "dirs: .", "no run was started"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("--hold output lacks %q:\n%s", want, out)
		}
	}
	if len(*launched) != 0 {
		t.Fatalf("--hold started a run: %v", *launched)
	}
	holds, err := triage.ReadBundleHolds(p.Root())
	if err != nil || len(holds) != 1 {
		t.Fatalf("hold list = %+v, %v", holds, err)
	}
	h := holds[0]
	if h.Repository != fixtureProjectKey(t, p) || h.Branch != "feature/omit" || len(h.Head) != 40 || h.ProductionLines != 40 || h.Review != triage.ReviewCheap || h.Note != "waiting for the api fix" || h.At == "" {
		t.Fatalf("hold entry = %+v", h)
	}

	// The check on the held branch itself reports its own hold.
	if tri := runAxiTriageForTest(t); !strings.Contains(tri, "held_self: \"this branch is held: feature/omit (40 lines") {
		t.Fatalf("axi triage does not report the branch's own hold:\n%s", tri)
	}

	cmd, out = triageCmdForTest()
	if err := runAxiTriageHolds(cmd); err != nil {
		t.Fatalf("--holds: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "feature/omit") || !strings.Contains(out.String(), "overdue: 0") || !strings.Contains(out.String(), "2h0m0s") {
		t.Fatalf("--holds output:\n%s", out)
	}

	cmd, out = triageCmdForTest()
	if err := runAxiTriageRelease(cmd); err != nil || !strings.Contains(out.String(), "released: feature/omit") {
		t.Fatalf("--release: %v\n%s", err, out)
	}
	if holds, _ := triage.ReadBundleHolds(p.Root()); len(holds) != 0 {
		t.Fatalf("--release left %+v", holds)
	}
	cmd, out = triageCmdForTest()
	if err := runAxiTriageHolds(cmd); err != nil || !strings.Contains(out.String(), "holds: none") {
		t.Fatalf("--holds after release: %v\n%s", err, out)
	}
}

func TestAxiTriageHoldRefusesABranchWithNothingToHold(t *testing.T) {
	triageRunFixture(t)
	cmd, out := triageCmdForTest()
	if err := runAxiTriageHold(cmd, triageOptions{offline: true}, ""); err == nil || !strings.Contains(out.String(), "nothing to hold") {
		t.Fatalf("--hold on an empty branch: %v\n%s", err, out)
	}
}

func TestAxiRunStopsWhenAHeldFixFitsAndOverrideStartsIt(t *testing.T) {
	launched, p := triageRunFixture(t)
	holdSibling(t, p, "fm/a", 40, []string{"."}, time.Hour)
	commitLines(t, "b.go", 30, "fix: another thing")

	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	for _, want := range []string{string(triage.RuleHeldSibling), "fold fm/a (40 lines) into this run, or override", "held: \"1 fix waiting - fm/a (40 lines, ., 1h00m)\"", "--triage-override"} {
		if !strings.Contains(out, want) {
			t.Fatalf("axi run output lacks %q:\n%s", want, out)
		}
	}
	if len(*launched) != 0 {
		t.Fatalf("a stopped check still launched: %v", *launched)
	}

	reason := "fm/a is blocked on a review"
	out, _ = runAxiRunForTriageTest(t, &reason)
	if len(*launched) == 0 {
		t.Fatalf("an overridden held-sibling stop did not launch the run:\n%s", out)
	}
}

// A held fix in another directory is listed but does not stop the run, and
// starting the run takes the branch's own hold off the list.
func TestAxiRunReleasesTheBranchsOwnHoldWhenItStarts(t *testing.T) {
	launched, p := triageRunFixture(t)
	holdSibling(t, p, "fm/web", 20, []string{"web"}, time.Hour)
	commitLines(t, "big.go", 400, "feat: the widget")
	cmd, out := triageCmdForTest()
	if err := runAxiTriageHold(cmd, triageOptions{offline: true}, ""); err != nil {
		t.Fatalf("--hold: %v\n%s", err, out)
	}

	runOut, _ := runAxiRunForTriageTest(t, nil)
	if len(*launched) == 0 {
		t.Fatalf("the run did not start:\n%s", runOut)
	}
	holds, _ := triage.ReadBundleHolds(p.Root())
	if len(holds) != 1 || holds[0].Branch != "fm/web" {
		t.Fatalf("hold list after the run started = %+v, want only fm/web", holds)
	}
}

// Folding a held fix into this branch, as the held-sibling stop says, lets
// the run start, and the folded fix's hold drops out with the branch's own.
func TestAxiRunStartsAndDropsAHeldFixFoldedIntoThisBranch(t *testing.T) {
	launched, p := triageRunFixture(t)
	wd, _ := os.Getwd()
	cliGit(t, wd, "checkout", "-q", "-b", "fm/a")
	commitLines(t, "a.go", 40, "fix: the held thing")
	cmd, out := triageCmdForTest()
	if err := runAxiTriageHold(cmd, triageOptions{offline: true}, ""); err != nil {
		t.Fatalf("--hold on fm/a: %v\n%s", err, out)
	}
	cliGit(t, wd, "checkout", "-q", "feature/omit")
	commitLines(t, "b.go", 70, "fix: another thing")

	runOut, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode || !strings.Contains(runOut, string(triage.RuleHeldSibling)) {
		t.Fatalf("before folding: err = %v, want the held-sibling stop\n%s", err, runOut)
	}

	cliGit(t, wd, "merge", "-q", "--no-edit", "fm/a")
	runOut, err = runAxiRunForTriageTest(t, nil)
	if len(*launched) == 0 {
		t.Fatalf("the run with fm/a folded in did not start: %v\n%s", err, runOut)
	}
	if strings.Contains(runOut, string(triage.RuleHeldSibling)) {
		t.Fatalf("the folded fix still raised held-sibling:\n%s", runOut)
	}
	if holds, _ := triage.ReadBundleHolds(p.Root()); len(holds) != 0 {
		t.Fatalf("hold list after the run started = %+v, want fm/a dropped", holds)
	}
}

func TestAxiTriageAndStatusReportAnOverdueHold(t *testing.T) {
	_, p := triageRunFixture(t)
	holdSibling(t, p, "fm/stale", 20, []string{"web"}, 3*time.Hour)
	commitLines(t, "a.go", 20, "fix: one thing")

	out := runAxiTriageForTest(t)
	if !strings.Contains(out, "fm/stale (20 lines, web, 3h00m, hold overdue)") || !strings.Contains(out, "A hold is overdue") || !strings.Contains(out, "gate: review") || !strings.Contains(out, "verdict: go") {
		t.Fatalf("axi triage does not report the overdue hold:\n%s", out)
	}

	env, err := openAxiEnv(false)
	if err != nil {
		t.Fatal(err)
	}
	defer env.close()
	field := overdueHoldsField(context.Background(), env)
	if field == nil || field.Key != "hold_overdue" {
		t.Fatalf("axi status overdue field = %+v", field)
	}
	if got, ok := field.Value.([]string); !ok || len(got) != 1 || !strings.Contains(got[0], "fm/stale") || !strings.Contains(got[0], "hold overdue") {
		t.Fatalf("hold_overdue = %#v", field.Value)
	}
	env.cfg.Bundle.MaxWait = 4 * time.Hour
	if field := overdueHoldsField(context.Background(), env); field != nil {
		t.Fatalf("a hold under max_wait is reported %+v", field)
	}
}

// A hold whose head is merged into the base drops out of `axi triage --holds`
// and the `axi status` overdue line too, not only out of the check, when the
// caller's own checkout proves the merge and no registered repository does.
// The spec: an entry drops out when its head is merged.
func TestHoldViewsDropAHeldHeadMergedIntoTheBase(t *testing.T) {
	t.Setenv("NM_HOME", t.TempDir())
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	local := filepath.Join(root, "local")
	cliGit(t, root, "init", "-q", "--bare", origin)
	cliGit(t, root, "init", "-q", "-b", "main", local)
	cliGit(t, local, "config", "user.name", "Test")
	cliGit(t, local, "config", "user.email", "test@example.com")
	cliGit(t, local, "commit", "-q", "--allow-empty", "-m", "base")
	cliGit(t, local, "remote", "add", "origin", origin)
	cliGit(t, local, "push", "-q", "origin", "main")
	cliGit(t, local, "checkout", "-q", "-b", "fm/a")
	t.Chdir(local)
	commitLines(t, "a.go", 40, "fix: the held thing")
	p, err := paths.New()
	if err != nil {
		t.Fatal(err)
	}

	cmd, out := triageCmdForTest()
	if err := runAxiTriageHold(cmd, triageOptions{offline: true}, ""); err != nil {
		t.Fatalf("--hold on fm/a: %v\n%s", err, out)
	}
	cmd, out = triageCmdForTest()
	if err := runAxiTriageHolds(cmd); err != nil || !strings.Contains(out.String(), "fm/a") {
		t.Fatalf("--holds before the merge does not list fm/a: %v\n%s", err, out)
	}

	cliGit(t, local, "checkout", "-q", "main")
	cliGit(t, local, "merge", "-q", "--ff-only", "fm/a")
	cliGit(t, local, "push", "-q", "origin", "main")

	// A registered repository of the project whose checkout cannot prove
	// the merge: only the caller's checkout can.
	env := &axiEnv{
		p:    p,
		repo: &db.Repo{UpstreamURL: origin, WorkingPath: t.TempDir(), DefaultBranch: "main"},
		cfg:  &config.GlobalConfig{Bundle: config.Bundle{MaxTasks: 3, MaxProductionLines: 600, MaxWait: time.Nanosecond}},
	}
	if field := overdueHoldsField(context.Background(), env); field != nil {
		t.Fatalf("axi status still reports the merged hold: %+v", field)
	}

	cmd, out = triageCmdForTest()
	if err := runAxiTriageHolds(cmd); err != nil || !strings.Contains(out.String(), "holds: none") {
		t.Fatalf("--holds after the merge: %v\n%s", err, out)
	}
	if holds, _ := triage.ReadBundleHolds(p.Root()); len(holds) != 0 {
		t.Fatalf("hold list after the merge = %+v, want fm/a dropped", holds)
	}
}
