package triage

import (
	"context"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
)

func TestReviewLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tier  Tier
		c     Change
		class ReviewClass
		want  string
	}{
		{"cheap with room", TierCode, Change{ProductionLines: 212}, ReviewCheap,
			"cheap - 212 of 2,000 production lines, no risk path; room for 1,788 more"},
		// The strong review no longer starts at the small-change size.
		{"cheap past the small-change size", TierCode, Change{ProductionLines: SmallChangeLines + 1}, ReviewCheap,
			"cheap - 301 of 2,000 production lines, no risk path; room for 1,699 more"},
		{"cheap at the limit", TierCode, Change{ProductionLines: 2000}, ReviewCheap,
			"cheap - 2,000 of 2,000 production lines, no risk path; room for 0 more"},
		{"strong by size", TierCode, Change{ProductionLines: 2001}, ReviewStrong,
			"strong - 2,001 production lines; over the 600-line bundle limit"},
		{"strong by risk path", TierRisk, Change{ProductionLines: 140, RiskPaths: []string{"db/migrations/001.sql", "auth.go", "deploy/app.yaml"}}, ReviewStrong,
			"strong - risk path db/migrations/001.sql (1 of 3); 140 production lines; room to 600"},
		{"a risk path under the threshold", TierRisk, Change{ProductionLines: 412, RiskPaths: []string{"auth.go"}}, ReviewStrong,
			"strong - risk path auth.go (1 of 1); 412 production lines; room to 600"},
		{"at the bundle limit", TierRisk, Change{ProductionLines: 600, RiskPaths: []string{"auth.go"}}, ReviewStrong,
			"strong - risk path auth.go (1 of 1); 600 production lines; room to 600"},
		{"over the bundle limit", TierRisk, Change{ProductionLines: 1240, RiskPaths: []string{"auth.go"}}, ReviewStrong,
			"strong - risk path auth.go (1 of 1); 1,240 production lines; over the 600-line bundle limit"},
		// The repository's script relaxed the tier: only CODE goes to the
		// strong review by size.
		{"relaxed tier stays cheap", TierTest, Change{ProductionLines: 2412}, ReviewCheap,
			"cheap - TEST tier; 2,412 production lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReviewFor(tc.tier, tc.c); got != tc.class {
				t.Fatalf("ReviewFor = %s, want %s", got, tc.class)
			}
			if got := ReviewLine(tc.tier, tc.c, 600); got != tc.want {
				t.Fatalf("ReviewLine =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

func noteRules(notes []Note) string {
	var out []string
	for _, n := range notes {
		out = append(out, string(n.Rule))
	}
	return strings.Join(out, ",")
}

func TestNotes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		c      Change
		want   string
		detail string
	}{
		{"risk path is the minor part of a small change", Change{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4, FixCommits: 2}, string(NoteRiskPathInSmallChange),
			"4 lines on a risk path move all 120 lines of this pool of 2 separate fixes to the strong review: pool the risk-path part with other strong-review work."},
		{"a pool of named tasks", Change{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4, Tasks: []string{"t-1", "t-2"}}, string(NoteRiskPathInSmallChange), ""},
		{"fix commits of one named task are no pool", Change{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4, Tasks: []string{"t-1"}, FixCommits: 3}, "", ""},
		{"one coherent change with a small risk-path part gets no note", Change{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4, FixCommits: 1}, "", ""},
		{"a feature with a small risk-path part gets no note", Change{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4}, "", ""},
		{"risk path is the change", Change{ProductionLines: 120, RiskPaths: []string{"auth.go"}, RiskLines: 60}, "", ""},
		{"risk path in a large change", Change{ProductionLines: 301, RiskPaths: []string{"go.mod"}, RiskLines: 2}, "", ""},
		{"a pool just over the strong-review size gets no note", Change{ProductionLines: 2040, FixCommits: 2}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.c
			res := Result{Change: &c}
			notes := Notes(res)
			if got := noteRules(notes); got != tc.want {
				t.Fatalf("notes = %q, want %q", got, tc.want)
			}
			if tc.detail != "" && notes[0].Detail != tc.detail {
				t.Fatalf("detail =\n  %q\nwant\n  %q", notes[0].Detail, tc.detail)
			}
			// A note is advice: it never becomes a stop.
			if len(Evaluate(res)) != 0 {
				t.Fatalf("stops = %v, want none", Evaluate(res))
			}
		})
	}
}

func TestEvaluate_BundleOverLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    Change
		// limits is the resolved bundle; the zero value is the built-in one.
		limits config.Bundle
		want   string
	}{
		{"fix pool over the limit", Change{ProductionLines: 601, FixCommits: 3}, config.Bundle{},
			"pool of 3 separate fixes, 601 production lines: over the limit of 600 production lines (bundle.max_production_lines); move a fix to another bundle"},
		{"fix pool at the limit", Change{ProductionLines: 600, FixCommits: 6}, config.Bundle{}, ""},
		{"large change with two fix commits", Change{ProductionLines: 1240, FixCommits: 2}, config.Bundle{}, ""},
		{"large change of one named task", Change{ProductionLines: 5000, Tasks: []string{"t-1"}, FixCommits: 9}, config.Bundle{}, ""},
		{"two tasks over the line limit", Change{ProductionLines: 601, Tasks: []string{"t-1", "t-2"}}, config.Bundle{},
			"pool of 2 tasks (t-1, t-2), 601 production lines: over the limit of 600 production lines (bundle.max_production_lines); move a task to another bundle"},
		{"three tasks inside both limits", Change{ProductionLines: 600, Tasks: []string{"t-1", "t-2", "t-3"}}, config.Bundle{}, ""},
		{"a fourth task", Change{ProductionLines: 40, Tasks: []string{"t-1", "t-2", "t-3", "t-4"}}, config.Bundle{},
			"pool of 4 tasks (t-1, t-2, t-3, t-4), 40 production lines: over the limit of 3 tasks (bundle.max_tasks); move a task to another bundle"},
		{"over both limits", Change{ProductionLines: 101, Tasks: []string{"t-1", "t-2", "t-3"}}, config.Bundle{MaxTasks: 2, MaxProductionLines: 100},
			"pool of 3 tasks (t-1, t-2, t-3), 101 production lines: over the limit of 2 tasks (bundle.max_tasks) and over the limit of 100 production lines (bundle.max_production_lines); move a task to another bundle"},
		{"grouping disabled", Change{ProductionLines: 10, Tasks: []string{"t-1", "t-2"}}, config.Bundle{MaxTasks: 1, MaxProductionLines: 600},
			"pool of 2 tasks (t-1, t-2), 10 production lines: over the limit of 1 task (bundle.max_tasks); move a task to another bundle"},
		{"grouping disabled never counts guessed fixes", Change{ProductionLines: 10, FixCommits: 5}, config.Bundle{MaxTasks: 1, MaxProductionLines: 600}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.c
			res := Result{Change: &c, Bundle: tc.limits}
			res.Stops = Evaluate(res)
			if tc.want == "" {
				if len(res.Stops) != 0 {
					t.Fatalf("stops = %q, want none", stopRules(res))
				}
				return
			}
			if got := stopRules(res); got != string(RuleBundleOverLimit) {
				t.Fatalf("stops = %q, want only %s", got, RuleBundleOverLimit)
			}
			if res.Stops[0].Detail != tc.want {
				t.Fatalf("detail =\n  %q\nwant\n  %q", res.Stops[0].Detail, tc.want)
			}
			if !res.Overridable() {
				t.Fatal("bundle-over-limit must be overridable with a reason")
			}
		})
	}
}

// DiffChange reads the per-file counts the risk-path note needs and the fix
// commits the bundle rules need from git itself.
func TestDiffChange_CountsRiskLinesAndFixCommits(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	base := commit(t, repo, "base", map[string]string{"code.go": "package x\n"})
	commit(t, repo, "fix(widget): first", map[string]string{"widget.go": lines(100, "// w")})
	commit(t, repo, "Fix the gadget", map[string]string{"deploy/gadget.yaml": lines(4, "# m")})
	commit(t, repo, "feat: add a thing", map[string]string{"thing.go": lines(16, "// t"), "thing_test.go": lines(50, "// t")})
	head := commit(t, repo, "fix: docs only", map[string]string{"README.md": "r\n"})

	c, err := DiffChange(context.Background(), repo, base, head, DefaultRiskPatterns)
	if err != nil {
		t.Fatal(err)
	}
	if c.ProductionLines != 120 || c.RiskLines != 4 || c.FixCommits != 3 {
		t.Fatalf("production=%d risk=%d fixes=%d, want 120, 4, 3", c.ProductionLines, c.RiskLines, c.FixCommits)
	}
	if got := noteRules(Notes(Result{Change: &c})); got != string(NoteRiskPathInSmallChange) {
		t.Fatalf("notes = %q, want %s", got, NoteRiskPathInSmallChange)
	}
}

// No advice may tell anyone to split or trim one coherent change to fit a
// size: the notes and the stop speak only about pools of tasks or fixes.
func TestAdviceNeverSuggestsSplittingOneChange(t *testing.T) {
	for _, c := range []Change{
		{ProductionLines: 120, RiskPaths: []string{"go.mod"}, RiskLines: 4, FixCommits: 2},
		{ProductionLines: 1240, FixCommits: 3},
		{ProductionLines: 1240, Tasks: []string{"t-1", "t-2", "t-3", "t-4"}},
	} {
		c := c
		res := Result{Change: &c}
		res.Stops = Evaluate(res)
		var texts []string
		for _, n := range Notes(res) {
			texts = append(texts, n.Detail)
		}
		for _, s := range res.Stops {
			texts = append(texts, s.Detail)
		}
		if len(texts) == 0 {
			t.Fatalf("%+v produced no advice to check", c)
		}
		for _, text := range texts {
			for _, bad := range []string{"split", "trim", "alone", "by module"} {
				if strings.Contains(text, bad) {
					t.Errorf("advice %q contains %q", text, bad)
				}
			}
			if !strings.Contains(text, "pool of ") {
				t.Errorf("advice %q does not name a pool", text)
			}
		}
	}
}

// The bundle-over-limit stop reads a pool of separate fixes from commit
// subjects, so commits that are part of one change must not be counted:
// autosquash commits (git's own "fixup! "/"squash! "/"amend! " prefixes), the
// pipeline's fix rounds (default subject "no-mistakes(<step>): ..."), and
// review follow-ups.
func TestDiffChange_OneChangeWithFollowUpCommitsIsNotAPool(t *testing.T) {
	for _, tc := range []struct {
		name     string
		subjects []string
		stopped  bool
	}{
		{"autosquash commits", []string{"fixup! feat: add the widget", "fixup! feat: add the widget", "fixup! feat: add the widget"}, false},
		{"other autosquash commits", []string{"squash! fix: nil check", "amend! fix: nil check", "squash! fix: wrap errors"}, false},
		{"pipeline fix rounds", []string{"no-mistakes(review): fix the nil check", "no-mistakes(test): fix flaky widget test", "no-mistakes(review): fix error wrapping"}, false},
		{"review follow-ups", []string{"Fix review comments", "fix: address PR feedback", "fix(widget): the code review findings"}, false},
		{"a real pool of fixes", []string{"fix: nil check in parser", "fix(widget): wrap errors", "Fix review step drops findings"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			git(t, repo, "init", "-q", "-b", "main")
			base := commit(t, repo, "base", map[string]string{"main.go": "package x\n"})
			head := commit(t, repo, "feat: add the widget", map[string]string{"widget.go": lines(1200, "// w")})
			for i, s := range tc.subjects {
				head = commit(t, repo, s, map[string]string{"widget.go": lines(1200-i-1, "// w")})
			}
			c, err := DiffChange(context.Background(), repo, base, head, DefaultRiskPatterns)
			if err != nil {
				t.Fatal(err)
			}
			if c.ProductionLines <= config.DefaultBundleMaxProductionLines {
				t.Fatalf("production=%d, want over %d", c.ProductionLines, config.DefaultBundleMaxProductionLines)
			}
			got := stopRules(Result{Stops: Evaluate(Result{Change: &c})})
			if tc.stopped && got != string(RuleBundleOverLimit) {
				t.Fatalf("fixes=%d stops=%q, want %s", c.FixCommits, got, RuleBundleOverLimit)
			}
			if !tc.stopped && got != "" {
				t.Fatalf("fixes=%d stops=%q, want none", c.FixCommits, got)
			}
		})
	}
}

func TestGateFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		tier Tier
		c    Change
		want string
	}{
		{"docs", TierDocs, Change{}, "skip"},
		{"test", TierTest, Change{ProductionLines: 0}, "skip"},
		{"1 line cheap code", TierCode, Change{ProductionLines: 1}, "review"},
		{"small cheap code at limit", TierCode, Change{ProductionLines: GateSkipLines}, "review"},
		{"cheap code over the gate limit", TierCode, Change{ProductionLines: GateSkipLines + 1}, "run"},
		{"small code on a risk path", TierCode, Change{ProductionLines: 5, RiskPaths: []string{"auth.go"}}, "run"},
		{"risk tier", TierRisk, Change{ProductionLines: 5}, "run"},
		// A dependency bump is no longer a risk path, but it still runs.
		{"small dependency bump", TierCode, Change{ProductionLines: 2, Files: []string{"go.mod", "go.sum"}}, "run"},
		{"small lockfile-only change", TierCode, Change{Files: []string{"web/package-lock.json"}}, "run"},
		{"small nested manifest edit", TierCode, Change{ProductionLines: 3, Files: []string{"backend/setup.py"}}, "run"},
		{"small nested Gemfile edit", TierCode, Change{ProductionLines: 3, Files: []string{"services/x/Gemfile"}}, "run"},
		{"small code with no manifest", TierCode, Change{ProductionLines: 3, Files: []string{"backend/setup_helpers.py"}}, "review"},
	} {
		if got := GateFor(tc.tier, tc.c); got != tc.want {
			t.Errorf("%s: GateFor = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A routine dependency manifest is not a risk path: a small edit to one gets
// the cheap review. The paths that can do large damage stay risk paths.
func TestDependencyManifestsAreNotRiskPaths(t *testing.T) {
	for _, f := range []string{
		"pom.xml", "service/pom.xml", "build.gradle.kts", "package.json", "web/package.json",
		"Cargo.toml", "go.mod", "pyproject.toml", "requirements.txt",
		"setup.py", "backend/setup.py", "services/x/Gemfile", "api/composer.json", "svc/Pipfile",
		"tools/go.work", "lib/setup.cfg", "app/Directory.Packages.props", "app/App.csproj", "pkg/x.gemspec",
		"go.sum", "package-lock.json", "yarn.lock", "Cargo.lock", "poetry.lock",
	} {
		if !IsDependencyManifest(f) {
			t.Errorf("IsDependencyManifest(%q) = false", f)
		}
		if got := Classify([]string{f}, DefaultRiskPatterns); got != TierCode {
			t.Errorf("Classify(%q) = %s, want CODE", f, got)
		}
	}
	for _, f := range []string{
		"db/migrations/001.sql", "internal/auth/token.go", "internal/security/x.go", "config/secrets.go",
		".github/workflows/ci.yml", "Dockerfile", "deploy/app.yaml", "infra/main.tf", ".no-mistakes.yaml",
	} {
		if got := Classify([]string{f}, DefaultRiskPatterns); got != TierRisk {
			t.Errorf("Classify(%q) = %s, want RISK", f, got)
		}
	}
}

func TestDiffChange_SmallDependencyBumpGetsTheCheapReview(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	base := commit(t, repo, "base", map[string]string{"code.go": "package x\n", "go.mod": "module x\n", "pom.xml": "<project/>\n"})
	head := commit(t, repo, "chore: bump deps", map[string]string{"go.mod": "module x\n\ngo 1.25\n", "pom.xml": "<project>\n</project>\n", "go.sum": lines(40, "x v1 h1:")})
	c, err := DiffChange(context.Background(), repo, base, head, DefaultRiskPatterns)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tier != TierCode || len(c.RiskPaths) != 0 {
		t.Fatalf("tier=%s risk paths=%v, want CODE and none", c.Tier, c.RiskPaths)
	}
	if got := ReviewFor(c.Tier, c); got != ReviewCheap {
		t.Fatalf("review = %s, want cheap", got)
	}
	if got := GateFor(c.Tier, c); got != "run" {
		t.Fatalf("gate = %s, want run", got)
	}
}

// The strong-review threshold and the small-change size are fixed sizes of
// their own: the bundle limits never move them.
func TestStrongReviewLinesLeavesPoolingAlone(t *testing.T) {
	if StrongReviewLines != 2000 || SmallChangeLines != 300 {
		t.Fatalf("sizes moved: strong=%d small=%d", StrongReviewLines, SmallChangeLines)
	}
	if (Change{ProductionLines: 400}).Small() {
		t.Fatal("a 400-line change counts as small")
	}
	small := Change{ProductionLines: 120, Files: []string{"a.go"}}
	res := Result{Change: &small, Lanes: []Lane{{Branch: "sibling"}}}
	if got := stopRules(Result{Stops: Evaluate(res)}); got != string(RuleThirdBranch) {
		t.Fatalf("stops = %q, want only %s", got, RuleThirdBranch)
	}
}
