package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/triage"
)

// triageRunFixture is a fake daemon (olderDaemonFixture) whose run database
// also lists `lanes` other branches of the same project in validation,
// registered from another checkout. The operator's branch is an empty commit:
// a small change.
func triageRunFixture(t *testing.T, lanes ...string) (launched *[]string, p *paths.Paths) {
	t.Helper()
	launched = olderDaemonFixture(t, nil)
	p, err := paths.New()
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repos, err := d.GetRepos()
	if err != nil || len(repos) != 1 {
		t.Fatalf("fixture repos = %v, %v", repos, err)
	}
	// A bare gate so a launch the check lets through can push.
	gate := p.RepoDir(repos[0].ID)
	cliGit(t, t.TempDir(), "init", "-q", "--bare", gate)
	cliGit(t, gate, "config", "receive.advertisePushOptions", "true")
	wd, _ := os.Getwd()
	cliGit(t, wd, "remote", "add", "no-mistakes", gate)
	peer, err := d.InsertRepo(t.TempDir(), repos[0].UpstreamURL, "main")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range lanes {
		if _, err := d.InsertRun(peer.ID, "refs/heads/"+branch, strings.Repeat("a", 40), strings.Repeat("b", 40)); err != nil {
			t.Fatal(err)
		}
	}
	return launched, p
}

func runAxiRunForTriageTest(t *testing.T, override *string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.Flags().String(triageOverrideFlag, "", "")
	if override != nil {
		if err := cmd.Flags().Set(triageOverrideFlag, *override); err != nil {
			t.Fatal(err)
		}
	}
	err := runAxiRunWithLaunchProof(cmd, false, nil, "ship the widget", "", false, "", "", 2*time.Second)
	return out.String(), err
}

func TestAxiRunStopsTheThirdBranchOfAProject(t *testing.T) {
	launched, _ := triageRunFixture(t, "lane-a", "lane-b")

	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, "verdict: stop") || !strings.Contains(out, string(triage.RuleThirdBranch)) || !strings.Contains(out, "lane-a") || !strings.Contains(out, "lane-b") {
		t.Fatalf("output does not report the third-branch stop:\n%s", out)
	}
	if len(*launched) != 0 {
		t.Fatalf("a stopped check still launched: %v", *launched)
	}
}

func TestAxiRunStopsASmallChangeWithASibling(t *testing.T) {
	launched, _ := triageRunFixture(t, "lane-a")

	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, string(triage.RuleSmallWithSibling)) || !strings.Contains(out, "--triage-override") {
		t.Fatalf("output does not report the small-change stop and how to override it:\n%s", out)
	}
	if len(*launched) != 0 {
		t.Fatalf("a stopped check still launched: %v", *launched)
	}
}

func TestAxiRunOverrideStartsTheRunAndRecordsTheReason(t *testing.T) {
	launched, p := triageRunFixture(t, "lane-a")
	reason := "urgent fix for a broken main"

	out, _ := runAxiRunForTriageTest(t, &reason)
	if len(*launched) == 0 {
		t.Fatalf("an overridden check did not launch the run:\n%s", out)
	}
	if !strings.Contains(out, "override_reason: "+reason) {
		t.Fatalf("output does not show the override:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(p.Root(), triage.OverrideLogName))
	if err != nil {
		t.Fatalf("override not recorded: %v", err)
	}
	if !strings.Contains(string(data), `"reason":"`+reason+`"`) || !strings.Contains(string(data), `"rules":["third-branch","small-change-with-sibling"]`) || !strings.Contains(string(data), `"branch":"feature/omit"`) {
		t.Fatalf("override record = %s", data)
	}
}

func TestAxiRunOverrideNeedsAReason(t *testing.T) {
	launched, _ := triageRunFixture(t, "lane-a")
	blank := "   "

	out, err := runAxiRunForTriageTest(t, &blank)
	if err == nil || !strings.Contains(out, "needs the reason") {
		t.Fatalf("a blank override reason was accepted: %v\n%s", err, out)
	}
	if len(*launched) != 0 {
		t.Fatalf("launched without a reason: %v", *launched)
	}
}

func TestAxiRunHoldBlocksANewRunEvenWithAnOverride(t *testing.T) {
	launched, p := triageRunFixture(t)
	if err := os.WriteFile(triage.HoldPath(p.Root()), []byte("who: installer\nwhy: install a new build\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reason := "urgent"

	out, err := runAxiRunForTriageTest(t, &reason)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, "rule: hold") && !strings.Contains(out, "hold,") {
		t.Fatalf("output does not report the hold:\n%s", out)
	}
	if !strings.Contains(out, "install a new build") || !strings.Contains(out, "cannot be overridden") {
		t.Fatalf("output does not explain the hold:\n%s", out)
	}
	if len(*launched) != 0 {
		t.Fatalf("launched under a hold: %v", *launched)
	}
}

func TestAxiRunStopsWithOneSiblingEvenForALargeChange(t *testing.T) {
	launched, p := triageRunFixture(t, "lane-a")
	var b strings.Builder
	for i := 0; i < 400; i++ {
		b.WriteString("// line\n")
	}
	wd, _ := os.Getwd()
	if err := os.WriteFile(filepath.Join(wd, "big.go"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, wd, "add", "big.go")
	cliGit(t, wd, "commit", "-m", "big")

	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, "verdict: stop") || !strings.Contains(out, string(triage.RuleThirdBranch)) || !strings.Contains(out, "1 other branch of this project is in validation (lane-a)") {
		t.Fatalf("output does not report the one-per-repo stop:\n%s", out)
	}
	if strings.Contains(out, string(triage.RuleSmallWithSibling)) {
		t.Fatalf("a 400-line change must not trigger %s:\n%s", triage.RuleSmallWithSibling, out)
	}
	if len(*launched) != 0 {
		t.Fatalf("a stopped check still launched: %v", *launched)
	}

	reason := "urgent parallel fix"
	out, _ = runAxiRunForTriageTest(t, &reason)
	if len(*launched) == 0 {
		t.Fatalf("an overridden one-per-repo stop did not launch the run:\n%s", out)
	}
	if !strings.Contains(out, "1 other branch of this project: lane-a") {
		t.Fatalf("output does not print the bundling facts:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(p.Root(), triage.OverrideLogName))
	if err != nil || !strings.Contains(string(data), `"rules":["third-branch"]`) || !strings.Contains(string(data), `"reason":"`+reason+`"`) {
		t.Fatalf("override record = %s, %v", data, err)
	}
}

// commitRepoTriageScript commits a code file (built-in tier CODE) and puts a
// scripts/nm-triage.sh whose body is script in the checkout, ignored by git so
// the script itself is not part of the change.
func commitRepoTriageScript(t *testing.T, script string) {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.WriteFile(filepath.Join(wd, ".git", "info", "exclude"), []byte("/scripts/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wd, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "scripts", "nm-triage.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "widget.go"), []byte("package widget\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, wd, "add", "widget.go")
	cliGit(t, wd, "commit", "-m", "widget")
}

func runAxiTriageForTest(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := runAxiTriage(cmd, triageOptions{offline: true}, false); err != nil {
		t.Fatalf("axi triage: %v\n%s", err, out.String())
	}
	return out.String()
}

var reportedTier = regexp.MustCompile(`(?m)^\s*tier: (\S+)`)

// reportedReview is the `review:` line; the class is its first word, which
// is what the agent wrapper reads. TOON quotes the value when it has a comma.
var reportedReview = regexp.MustCompile(`(?m)^\s*review: "?(.*?)"?$`)

func reviewIn(t *testing.T, out string) string {
	t.Helper()
	m := reportedReview.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no review reported:\n%s", out)
	}
	return m[1]
}

func tierIn(t *testing.T, out string) string {
	t.Helper()
	m := reportedTier.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no tier reported:\n%s", out)
	}
	return m[1]
}

// The repository's own script decides the tier for both commands: its
// documented `TIER: DOCS` maps to DOCS, where the built-in rules say CODE.
func TestAxiTriageAndAxiRunReportTheRepositoryScriptsTier(t *testing.T) {
	launched, _ := triageRunFixture(t)
	commitRepoTriageScript(t, "#!/usr/bin/env bash\necho 'TIER: DOCS (repository relaxation)'\n")

	triageOut := runAxiTriageForTest(t)
	runOut, _ := runAxiRunForTriageTest(t, nil)
	if len(*launched) == 0 {
		t.Fatalf("the run did not start:\n%s", runOut)
	}
	if got := tierIn(t, triageOut); got != "DOCS" {
		t.Fatalf("axi triage tier = %s, want the script's DOCS:\n%s", got, triageOut)
	}
	if got := tierIn(t, runOut); got != "DOCS" {
		t.Fatalf("axi run tier = %s, want the script's DOCS (as axi triage reports):\n%s", got, runOut)
	}
}

func TestAxiTriageAndAxiRunNoteAnUnusableRepositoryScript(t *testing.T) {
	for name, script := range map[string]string{
		"fails":   "#!/usr/bin/env bash\necho 'TIER: DOCS'\nexit 1\n",
		"no tier": "#!/usr/bin/env bash\necho 'nothing to say'\n",
	} {
		t.Run(name, func(t *testing.T) {
			triageRunFixture(t)
			commitRepoTriageScript(t, script)

			triageOut := runAxiTriageForTest(t)
			runOut, _ := runAxiRunForTriageTest(t, nil)
			for cmdName, out := range map[string]string{"axi triage": triageOut, "axi run": runOut} {
				if got := tierIn(t, out); got != "CODE" {
					t.Fatalf("%s tier = %s, want the built-in CODE:\n%s", cmdName, got, out)
				}
				var notes []string
				for _, line := range strings.Split(out, "\n") {
					if strings.Contains(line, "repo_script:") {
						notes = append(notes, line)
					}
				}
				if len(notes) != 1 || !strings.Contains(notes[0], "scripts/nm-triage.sh") || !strings.Contains(notes[0], "the built-in tier was used") {
					t.Fatalf("%s does not print one note about the script: %q\n%s", cmdName, notes, out)
				}
			}
		})
	}
}

// commitLines commits a production file of n lines with subject msg in the
// test's checkout.
func commitLines(t *testing.T, name string, n int, msg string) {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.WriteFile(filepath.Join(wd, name), []byte(strings.Repeat("// line\n", n)), 0o644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, wd, "add", name)
	cliGit(t, wd, "commit", "-m", msg)
}

func TestAxiRunStopsAFixBundleOverTheLimit(t *testing.T) {
	launched, p := triageRunFixture(t)
	commitLines(t, "a.go", 400, "fix(a): one")
	commitLines(t, "b.go", 400, "fix(b): two")
	commitLines(t, "c.go", 400, "Fix c")

	out, err := runAxiRunForTriageTest(t, nil)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("err = %v, want exit %d\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, string(triage.RuleBundleOverLimit)) || !strings.Contains(out, "pool of 3 separate fixes, 1,200 production lines") || !strings.Contains(out, "--triage-override") {
		t.Fatalf("output does not report the bundle-over-limit stop and how to override it:\n%s", out)
	}
	if len(*launched) != 0 {
		t.Fatalf("a stopped check still launched: %v", *launched)
	}

	reason := "one module, splitting costs more"
	out, _ = runAxiRunForTriageTest(t, &reason)
	if len(*launched) == 0 {
		t.Fatalf("an overridden bundle-over-limit stop did not launch the run:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(p.Root(), triage.OverrideLogName))
	if err != nil || !strings.Contains(string(data), `"rules":["bundle-over-limit"]`) || !strings.Contains(string(data), `"reason":"`+reason+`"`) {
		t.Fatalf("override record = %s, %v", data, err)
	}
}

// A large single feature is not a bundle of fixes: it starts, and both
// commands report the same review line.
func TestAxiRunLetsALargeSingleFeatureStart(t *testing.T) {
	launched, _ := triageRunFixture(t)
	commitLines(t, "feature.go", 1100, "feat: the widget")
	commitLines(t, "fixup.go", 20, "fix: a typo in the widget")

	triageOut := runAxiTriageForTest(t)
	out, _ := runAxiRunForTriageTest(t, nil)
	if len(*launched) == 0 {
		t.Fatalf("a large single feature must start:\n%s", out)
	}
	want := "cheap - 1,120 of 2,000 production lines, no risk path; room for 880 more"
	for name, o := range map[string]string{"axi triage": triageOut, "axi run": out} {
		if got := reviewIn(t, o); got != want {
			t.Fatalf("%s review = %q, want %q:\n%s", name, got, want, o)
		}
	}
	if !strings.Contains(triageOut, "verdict: go") {
		t.Fatalf("axi triage must say go:\n%s", triageOut)
	}
}

// A big generated file and a fixture in a branch never count: the same fix
// bundle that would stop at 1,200 production lines starts when most of it is
// generated, and axi triage reports what it left out.
func TestAxiTriageDoesNotCountGeneratedCodeOrFixtures(t *testing.T) {
	launched, _ := triageRunFixture(t)
	wd, _ := os.Getwd()
	write := func(name, body string) {
		full := filepath.Join(wd, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cliGit(t, wd, "add", name)
	}
	write("gen.go", "// Code generated by tool; DO NOT EDIT.\n"+strings.Repeat("// line\n", 2000))
	write("spec/api.json", strings.Repeat("{}\n", 500))
	write("fixtures/rec.txt", strings.Repeat("r\n", 500))
	write("a.go", strings.Repeat("// line\n", 100))
	cliGit(t, wd, "commit", "-m", "fix(a): one")
	commitLines(t, "b.go", 100, "fix(b): two")
	commitLines(t, "c.go", 100, "Fix c")

	out := runAxiTriageForTest(t)
	if got := reviewIn(t, out); !strings.HasPrefix(got, "cheap - 300 of 2,000") {
		t.Fatalf("review = %q, want a 300-line count:\n%s", got, out)
	}
	if !strings.Contains(out, "production_lines: 300") || !strings.Contains(out, "excluded_lines: 2501") || !strings.Contains(out, "verdict: go") {
		t.Fatalf("axi triage did not exclude generated code, spec JSON and fixtures:\n%s", out)
	}
	if res, _ := runAxiRunForTriageTest(t, nil); len(*launched) == 0 {
		t.Fatalf("a mostly generated change must start:\n%s", res)
	}
}

func runAxiTriageRawForTest(t *testing.T, skipOnly bool) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := runAxiTriage(cmd, triageOptions{offline: true}, skipOnly)
	return out.String(), err
}

func commitFile(t *testing.T, rel, body, msg string) {
	t.Helper()
	wd, _ := os.Getwd()
	full := filepath.Join(wd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, wd, "add", rel)
	cliGit(t, wd, "commit", "-m", msg)
}

var (
	topLevelRunField    = regexp.MustCompile(`(?m)^run:\s*(.*)$`)
	topLevelPreRunField = regexp.MustCompile(`(?m)^pre_run:`)
	topLevelStopsField  = regexp.MustCompile(`(?m)^stops(\[|:)`)
	runSkipFlag         = regexp.MustCompile(`--skip\s+(\S+)`)
)

// runSkipIn extracts the --skip value from the top-level `run:` line of an
// `axi triage` report, or "" when `run:` carries no --skip flag.
func runSkipIn(t *testing.T, out string) string {
	t.Helper()
	m := topLevelRunField.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no top-level run field:\n%s", out)
	}
	if sm := runSkipFlag.FindStringSubmatch(m[1]); sm != nil {
		return sm[1]
	}
	return ""
}

// TestAxiTriageVerdictOneAnswer verifies the single-answer contract across
// every skip, review, and run class: skip prints gate: skip and verdict: skip
// with no run/pre_run/stops fields and exit 0; review prints gate: review,
// verdict: go, --skip test,lint,document matching --skip-only, and a help line
// to run local tests first; run prints gate: run, verdict: go, and a full run
// command.
func TestAxiTriageVerdictOneAnswer(t *testing.T) {
	cases := []struct {
		name         string
		file         string
		body         string
		wantGate     string
		wantVerdict  string
		wantSkipOnly string
	}{
		{
			name:         "docs",
			file:         "README.md",
			body:         "# Notes\nSome docs.\n",
			wantGate:     "skip",
			wantVerdict:  "skip",
			wantSkipOnly: "test,lint,document",
		},
		{
			name:         "test",
			file:         "widget_test.go",
			body:         "package widget\n// test\n",
			wantGate:     "skip",
			wantVerdict:  "skip",
			wantSkipOnly: "document",
		},
		{
			name:         "1 production line",
			file:         "widget.go",
			body:         "// line\n",
			wantGate:     "review",
			wantVerdict:  "go",
			wantSkipOnly: "test,lint,document",
		},
		{
			name:         "100 production lines",
			file:         "widget.go",
			body:         strings.Repeat("// line\n", triage.GateSkipLines),
			wantGate:     "review",
			wantVerdict:  "go",
			wantSkipOnly: "test,lint,document",
		},
		{
			name:         "101 production lines",
			file:         "widget.go",
			body:         strings.Repeat("// line\n", triage.GateSkipLines+1),
			wantGate:     "run",
			wantVerdict:  "go",
			wantSkipOnly: "",
		},
		{
			name:         "risk path",
			file:         "internal/auth/token.go",
			body:         "package auth\n// token\n",
			wantGate:     "run",
			wantVerdict:  "go",
			wantSkipOnly: "",
		},
		{
			name:         "dependency manifest",
			file:         "go.mod",
			body:         "module example.com/widget\n\ngo 1.25\n",
			wantGate:     "run",
			wantVerdict:  "go",
			wantSkipOnly: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			launched, _ := triageRunFixture(t)
			commitFile(t, tc.file, tc.body, "change: "+tc.name)

			out, err := runAxiTriageRawForTest(t, false)
			if err != nil {
				t.Fatalf("axi triage exited with error %v:\n%s", err, out)
			}
			if !strings.Contains(out, "gate: "+tc.wantGate) {
				t.Fatalf("missing gate: %s:\n%s", tc.wantGate, out)
			}
			if !strings.Contains(out, "verdict: "+tc.wantVerdict) {
				t.Fatalf("missing verdict: %s:\n%s", tc.wantVerdict, out)
			}
			if topLevelStopsField.MatchString(out) {
				t.Fatalf("unexpected stops field:\n%s", out)
			}

			skipOut, err := runAxiTriageRawForTest(t, true)
			if err != nil {
				t.Fatalf("--skip-only error: %v", err)
			}
			gotSkipOnly := strings.TrimSpace(skipOut)
			if gotSkipOnly != tc.wantSkipOnly {
				t.Fatalf("--skip-only = %q, want %q", gotSkipOnly, tc.wantSkipOnly)
			}

			if tc.wantVerdict == "skip" {
				if topLevelRunField.MatchString(out) {
					t.Fatalf("skip verdict must not print run field:\n%s", out)
				}
				if topLevelPreRunField.MatchString(out) {
					t.Fatalf("skip verdict must not print pre_run field:\n%s", out)
				}
				if !strings.Contains(out, "local tests only") || !strings.Contains(out, "without a gate run") {
					t.Fatalf("skip verdict missing local-tests-only help line:\n%s", out)
				}
			} else {
				if !topLevelRunField.MatchString(out) || !strings.Contains(out, "no-mistakes axi run") {
					t.Fatalf("go verdict must print run command:\n%s", out)
				}
				if !topLevelPreRunField.MatchString(out) {
					t.Fatalf("go verdict must print pre_run field:\n%s", out)
				}
				if gotRunSkip := runSkipIn(t, out); gotRunSkip != gotSkipOnly {
					t.Fatalf("run command --skip = %q, --skip-only = %q (must match):\n%s", gotRunSkip, gotSkipOnly, out)
				}
				hasReviewOnlyHelp := strings.Contains(out, "Run the local tests first, because this run only reviews.")
				if tc.wantGate == "review" && !hasReviewOnlyHelp {
					t.Fatalf("gate: review missing local-tests-first help line:\n%s", out)
				}
				if tc.wantGate == "run" && hasReviewOnlyHelp {
					t.Fatalf("gate: run must not print review-only help line:\n%s", out)
				}
			}

			// Explicit `axi run` still starts on a skip-class change.
			if tc.wantVerdict == "skip" {
				if runOut, _ := runAxiRunForTriageTest(t, nil); len(*launched) == 0 {
					t.Fatalf("explicit axi run on skip-class change did not start:\n%s", runOut)
				}
			}
		})
	}
}

// TestAxiTriageSkipClassWithSiblingInValidation verifies that bundling stops
// do not apply to a skip-class change (DOCS/TEST) in `axi triage` (verdict:
// skip, exit 0, no stops), while `axi run` keeps its stop check unchanged
// (exit 3).
func TestAxiTriageSkipClassWithSiblingInValidation(t *testing.T) {
	launched, _ := triageRunFixture(t, "lane-a")
	commitFile(t, "widget_test.go", "package widget\n// test\n", "test: cover widget")

	out, err := runAxiTriageRawForTest(t, false)
	if err != nil {
		t.Fatalf("axi triage on skip-class with sibling exited %v, want 0:\n%s", err, out)
	}
	if !strings.Contains(out, "gate: skip") || !strings.Contains(out, "verdict: skip") {
		t.Fatalf("want gate: skip and verdict: skip:\n%s", out)
	}
	if topLevelRunField.MatchString(out) || topLevelPreRunField.MatchString(out) || topLevelStopsField.MatchString(out) {
		t.Fatalf("skip-class with sibling must omit run, pre_run, and stops:\n%s", out)
	}
	if strings.Contains(out, "Do NOT start the run") {
		t.Fatalf("skip-class must not print stop help:\n%s", out)
	}

	// Explicit `axi run` still enforces small-change-with-sibling.
	runOut, runErr := runAxiRunForTriageTest(t, nil)
	if code, ok := runErr.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("axi run err = %v, want exit %d:\n%s", runErr, triageStopExitCode, runOut)
	}
	if !strings.Contains(runOut, "verdict: stop") || !strings.Contains(runOut, string(triage.RuleSmallWithSibling)) {
		t.Fatalf("axi run did not preserve small-change-with-sibling stop:\n%s", runOut)
	}
	if len(*launched) != 0 {
		t.Fatalf("stopped axi run still launched: %v", *launched)
	}
}

// TestAxiTriageReviewClassWithSiblingStops confirms that gate: review changes
// (small cheap code, 100 production lines or fewer) apply stop rules and exit
// codes like any run, while still printing --skip test,lint,document and the
// local-tests-first help line.
func TestAxiTriageReviewClassWithSiblingStops(t *testing.T) {
	triageRunFixture(t, "lane-a")
	commitLines(t, "widget.go", 50, "fix: small display tweak")

	out, err := runAxiTriageRawForTest(t, false)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("axi triage err = %v, want exit %d:\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, "gate: review") || !strings.Contains(out, "verdict: stop") || !topLevelStopsField.MatchString(out) {
		t.Fatalf("want gate: review, verdict: stop, and stops:\n%s", out)
	}
	if !strings.Contains(out, string(triage.RuleSmallWithSibling)) || !strings.Contains(out, "Do NOT start the run") {
		t.Fatalf("want small-change-with-sibling stop and stop help:\n%s", out)
	}
	if got := runSkipIn(t, out); got != triage.ReviewOnlySkip {
		t.Fatalf("run --skip = %q, want %q:\n%s", got, triage.ReviewOnlySkip, out)
	}
	if !topLevelPreRunField.MatchString(out) {
		t.Fatalf("want pre_run field for gate: review:\n%s", out)
	}
	if !strings.Contains(out, "Run the local tests first, because this run only reviews.") {
		t.Fatalf("want local-tests-first help line for gate: review:\n%s", out)
	}
}

// TestAxiTriageRunClassWithSiblingStillStops confirms that gate: run changes
// over 100 production lines still produce verdict: stop (exit 3) when a
// bundling stop applies.
func TestAxiTriageRunClassWithSiblingStillStops(t *testing.T) {
	triageRunFixture(t, "lane-a")
	commitLines(t, "widget.go", 150, "fix: medium change")

	out, err := runAxiTriageRawForTest(t, false)
	if code, ok := err.(*exitError); !ok || code.code != triageStopExitCode {
		t.Fatalf("axi triage err = %v, want exit %d:\n%s", err, triageStopExitCode, out)
	}
	if !strings.Contains(out, "gate: run") || !strings.Contains(out, "verdict: stop") || !topLevelStopsField.MatchString(out) {
		t.Fatalf("want gate: run, verdict: stop, and stops:\n%s", out)
	}
	if !topLevelRunField.MatchString(out) || !topLevelPreRunField.MatchString(out) {
		t.Fatalf("want run and pre_run fields for gate: run:\n%s", out)
	}
}

// A change the repository's script calls non-code keeps the independent review
// on a risk path but is never asked to be simplified, however large it is.
func TestAxiTriageRiskPathContentGetsNoSimplification(t *testing.T) {
	for _, printed := range []string{"DOCS", "TEST", "DATA", "CONTENT"} {
		t.Run(printed, func(t *testing.T) {
			triageRunFixture(t)
			commitRepoTriageScript(t, "#!/usr/bin/env bash\necho 'TIER: "+printed+"'\n")
			commitFile(t, "content/catalog.yaml", strings.Repeat("- entry\n", 400), "catalog")
			commitFile(t, "deploy/catalog.yaml", "- entry\n", "publish catalog")

			out := runAxiTriageForTest(t)
			if got := tierIn(t, out); got != "RISK" {
				t.Fatalf("tier = %s, want RISK:\n%s", got, out)
			}
			if got := reviewIn(t, out); !strings.HasPrefix(got, "strong") {
				t.Fatalf("review = %s, want strong:\n%s", got, out)
			}
			var preRun string
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "pre_run:") {
					preRun = line
				}
			}
			if !strings.Contains(out, "gate: run") || !strings.Contains(preRun, "/code-review high") ||
				!strings.Contains(preRun, "no simplify") || strings.Contains(preRun, "simplification") {
				t.Fatalf("want gate: run and a review with no simplification pass:\n%s", out)
			}
		})
	}
}
