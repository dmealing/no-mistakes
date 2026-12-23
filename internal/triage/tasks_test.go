package triage

import (
	"context"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
)

func TestCommitTasks(t *testing.T) {
	for _, tc := range []struct{ subject, trailers, want string }{
		{"feat: add a thing", "app-12", "app-12"},
		{"squash of two", "app-12, APP-13", "app-12 app-13"},
		{"[other-1] feat: the trailer wins", "app-12", "app-12"},
		{"feat: a prose trailer is no ID", "update the docs", ""},
		{"[add-widget] feat: subject start", "", "add-widget"},
		{"feat(ui): [ABC-12] after the prefix", "", "abc-12"},
		{"refactor!: tidy up [app-12]", "", "app-12"},
		{"fixup! feat: tidy up [app-12]", "", "app-12"},
		{"chore(task:app-12): bump", "", "app-12"},
		{"chore(task/app-12): bump", "", "app-12"},
		{"feat(ABC-123)!: ticket scope", "", "abc-123"},
		{"add the widget Task: app-12", "", "app-12"},
		// Not tasks.
		{"feat(parser): a module scope", "", ""},
		{"feat(utf-8): a module scope with a digit", "", ""},
		{"[WIP] feat: a label", "", ""},
		{"[docs] a label", "", ""},
		{"docs: typo [skip-ci]", "", ""},
		{"fix: allow [a-z] in names", "", ""},
		{"fix: index items[abc-1]", "", ""},
		{"fix: describe the task: runner first", "", ""},
	} {
		if got := strings.Join(commitTasks(tc.subject, tc.trailers), " "); got != tc.want {
			t.Errorf("commitTasks(%q, %q) = %q, want %q", tc.subject, tc.trailers, got, tc.want)
		}
	}
}

// Tasks are counted from real commits of any type: several commits of one
// task are one, untagged ones join the tagged, and merges do not count.
func TestDiffChange_CountsTasks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []string
		want     string
		stop     bool
	}{
		{"tagged feat, chore and refactor", []string{"feat: a\n\nTask: app-1", "chore(task:app-2): b", "refactor: c [app-3]"}, "app-1 app-2 app-3", false},
		{"a fourth task", []string{"feat: a\n\nTask: app-1", "chore(task:app-2): b", "[app-3] c", "test(APP-4): d"}, "app-1 app-2 app-3 app-4", true},
		{"one task, many commits", []string{"feat: a\n\nTask: app-1", "fix: b\n\nTask: APP-1", "fix: c", "fix: d", "docs: e"}, "app-1", false},
		{"no markers", []string{"feat: a", "refactor: b", "chore: c", "test: d", "perf: e"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			git(t, repo, "init", "-q", "-b", "main")
			base := commit(t, repo, "base", map[string]string{"main.go": "package x\n"})
			head := ""
			for i, m := range tc.messages {
				head = commit(t, repo, m, map[string]string{"a.go": lines(10+i, "// a")})
			}
			c, err := DiffChange(context.Background(), repo, base, head, DefaultRiskPatterns)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(c.Tasks, " "); got != tc.want {
				t.Fatalf("tasks = %q, want %q", got, tc.want)
			}
			stopped := stopRules(Result{Stops: Evaluate(Result{Change: &c})}) == string(RuleBundleOverLimit)
			if stopped != tc.stop {
				t.Fatalf("stopped = %v, want %v", stopped, tc.stop)
			}
			// One change ships whole at any size.
			c.ProductionLines = 10 * config.DefaultBundleMaxProductionLines
			if len(c.Tasks) <= 1 && len(Evaluate(Result{Change: &c})) != 0 {
				t.Fatal("a single change was stopped for its size")
			}
		})
	}
}
