package triage

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
)

func TestBundleHolds_PutReplaceRelease(t *testing.T) {
	root := t.TempDir()
	first, err := PutBundleHold(root, BundleHold{Repository: "github.com/o/r", Branch: "refs/heads/fm/a", Head: "aaa", ProductionLines: 40, Dirs: []string{"pkg"}, Review: ReviewCheap, At: "2026-11-30T10:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Branch != "fm/a" {
		t.Fatalf("branch = %q, want the short name", first.Branch)
	}
	if _, err := PutBundleHold(root, BundleHold{Repository: "github.com/o/r", Branch: "fm/b", Head: "bbb", ProductionLines: 12, Dirs: []string{"."}, Review: ReviewCheap}); err != nil {
		t.Fatal(err)
	}
	// Holding fm/a again refreshes head and size but keeps the original time.
	again, err := PutBundleHold(root, BundleHold{Repository: "github.com/o/r", Branch: "fm/a", Head: "ccc", ProductionLines: 55, Dirs: []string{"pkg"}, Review: ReviewCheap})
	if err != nil {
		t.Fatal(err)
	}
	if again.At != "2026-11-30T10:00:00Z" {
		t.Fatalf("re-hold reset the hold time to %s", again.At)
	}
	// A damaged line does not hide the others.
	f, err := os.OpenFile(BundleHoldsPath(root), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{not json\n")
	f.Close()
	holds, err := ReadBundleHolds(root)
	if err != nil || len(holds) != 2 {
		t.Fatalf("holds = %+v, %v; want fm/a and fm/b", holds, err)
	}
	// Oldest first: fm/a was held before fm/b, even though it was re-held
	// after it.
	if holds[0].Branch != "fm/a" || holds[0].Head != "ccc" || holds[0].ProductionLines != 55 || holds[1].Branch != "fm/b" {
		t.Fatalf("holds = %+v, want the re-held fm/a first", holds)
	}

	found, err := ReleaseBundleHold(root, "github.com/o/r", "fm/a")
	if err != nil || !found {
		t.Fatalf("release = %v, %v", found, err)
	}
	if found, _ := ReleaseBundleHold(root, "github.com/o/r", "fm/a"); found {
		t.Fatal("a second release found the hold again")
	}
	holds, _ = ReadBundleHolds(root)
	if len(holds) != 1 || holds[0].Branch != "fm/b" {
		t.Fatalf("after release holds = %+v", holds)
	}
}

func TestHoldFits(t *testing.T) {
	held := BundleHold{Branch: "fm/a", ProductionLines: 40, Dirs: []string{"api", "pkg"}, Review: ReviewCheap}
	for _, tc := range []struct {
		name  string
		dirs  []string
		class ReviewClass
		lines int
		want  bool
	}{
		{"same directory, class and room", []string{"pkg"}, ReviewCheap, 560, true},
		{"over the limit together", []string{"pkg"}, ReviewCheap, 561, false},
		{"no directory in common", []string{"web"}, ReviewCheap, 10, false},
		{"another review class", []string{"pkg"}, ReviewStrong, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HoldFits(held, tc.dirs, tc.class, tc.lines, 600); got != tc.want {
				t.Fatalf("HoldFits = %v, want %v", got, tc.want)
			}
		})
	}
	strong := BundleHold{ProductionLines: 400, Dirs: []string{"pkg"}, Review: ReviewStrong}
	if !HoldFits(strong, []string{"pkg"}, ReviewStrong, 200, 600) || HoldFits(strong, []string{"pkg"}, ReviewStrong, 201, 600) {
		t.Fatal("the strong class does not share the limit of 600 combined production lines")
	}
}

func TestTopDirs(t *testing.T) {
	got := strings.Join(TopDirs([]string{"pkg/a.go", "main.go", "pkg/sub/b.go", "api/c.go"}), " ")
	if got != ". api pkg" {
		t.Fatalf("TopDirs = %q", got)
	}
}

func (f *rulesFixture) hold(t *testing.T, branch string, lines int, dirs []string, class ReviewClass, at time.Time) {
	t.Helper()
	if _, err := PutBundleHold(f.p.Root(), BundleHold{
		Repository: ProjectKey(fixtureUpstream), Branch: branch, Head: strings.Repeat("e", 40),
		ProductionLines: lines, Dirs: dirs, Review: class, At: at.UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheck_StopsWhenAHeldFixFitsThisBranch(t *testing.T) {
	f := newRulesFixture(t)
	f.hold(t, "fm/a", 40, []string{"pkg"}, ReviewCheap, time.Now().Add(-time.Hour))
	f.hold(t, "fm/web", 30, []string{"web"}, ReviewCheap, time.Now().Add(-time.Hour))

	res := f.check(t, map[string]string{"pkg/fix.go": lines(20, "// fix")})
	if got := stopRules(res); got != string(RuleHeldSibling) {
		t.Fatalf("stops = %q, want only %s", got, RuleHeldSibling)
	}
	if want := "fold fm/a (40 lines) into this run, or override"; res.Stops[0].Detail != want {
		t.Fatalf("detail = %q, want %q", res.Stops[0].Detail, want)
	}
	if len(res.Held) != 2 || len(res.Fitting) != 1 || res.Fitting[0].Branch != "fm/a" {
		t.Fatalf("held = %+v, fitting = %+v", res.Held, res.Fitting)
	}
	if !res.Stops[0].Overridable() {
		t.Fatal("held-sibling must be overridable")
	}
}

// Two held fixes that each fit a 450-line cheap branch do not fit together
// (450 + 90 + 90 = 630 is over the 600-line limit): only the oldest is
// named.
func TestCheck_HeldFixesMustFitTogether(t *testing.T) {
	f := newRulesFixture(t)
	f.hold(t, "fm/b", 90, []string{"pkg"}, ReviewCheap, time.Now().Add(-time.Hour))
	f.hold(t, "fm/a", 90, []string{"pkg"}, ReviewCheap, time.Now().Add(-2*time.Hour))

	res := f.check(t, map[string]string{"pkg/fix.go": lines(450, "// fix")})
	if res.Review != ReviewCheap || res.Change.ProductionLines != 450 {
		t.Fatalf("change = %d lines, %s review; want 450 cheap", res.Change.ProductionLines, res.Review)
	}
	if len(res.Held) != 2 || len(res.Fitting) != 1 || res.Fitting[0].Branch != "fm/a" {
		t.Fatalf("held = %+v, fitting = %+v; want only the oldest, fm/a, to fit", res.Held, res.Fitting)
	}
	if got := stopRules(res); got != string(RuleHeldSibling) {
		t.Fatalf("stops = %q, want only %s", got, RuleHeldSibling)
	}
	if want := "fold fm/a (90 lines) into this run, or override"; res.Stops[0].Detail != want {
		t.Fatalf("detail = %q, want %q", res.Stops[0].Detail, want)
	}
}

// A held fix already merged into this branch is folded in: it neither stops
// the run nor counts as waiting.
func TestCheck_HeldFixMergedIntoThisBranchIsFolded(t *testing.T) {
	f := newRulesFixture(t)
	git(t, f.work, "checkout", "-q", "-B", "fm/a", f.base)
	heldHead := commit(t, f.work, "fm/a", map[string]string{"pkg/a.go": lines(40, "// a")})
	if _, err := PutBundleHold(f.p.Root(), BundleHold{Repository: ProjectKey(fixtureUpstream), Branch: "fm/a", Head: heldHead, ProductionLines: 40, Dirs: []string{"pkg"}, Review: ReviewCheap}); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "checkout", "-q", "-B", "mine", f.base)
	commit(t, f.work, "mine", map[string]string{"pkg/b.go": lines(70, "// b")})
	git(t, f.work, "-c", "user.name=t", "-c", "user.email=t@example.com", "merge", "-q", "--no-edit", "fm/a")
	head := git(t, f.work, "rev-parse", "HEAD")

	res := Check(context.Background(), Input{
		Dir: f.work, Head: head, Branch: "mine", Base: f.base,
		Paths: f.p, DB: f.d, Repo: f.mine, ProjectKey: ProjectKey(f.mine.UpstreamURL),
	})
	if len(res.Stops) != 0 || len(res.Held) != 0 || len(res.Fitting) != 0 {
		t.Fatalf("folded hold still reported: stops=%q held=%+v fitting=%+v", stopRules(res), res.Held, res.Fitting)
	}
	if len(res.Folded) != 1 || res.Folded[0].Branch != "fm/a" {
		t.Fatalf("folded = %+v, want fm/a", res.Folded)
	}
}

func TestCheck_HeldFixThatDoesNotFitIsListedButDoesNotStop(t *testing.T) {
	f := newRulesFixture(t)
	f.hold(t, "fm/a", 590, []string{"pkg"}, ReviewCheap, time.Now())

	res := f.check(t, map[string]string{"pkg/fix.go": lines(20, "// fix")})
	if len(res.Stops) != 0 {
		t.Fatalf("stops = %q, want none: 590 + 20 is over the limit", stopRules(res))
	}
	if len(res.Held) != 1 || len(res.Fitting) != 0 {
		t.Fatalf("held = %+v, fitting = %+v", res.Held, res.Fitting)
	}
}

func TestCheck_OwnHoldIsNotASibling(t *testing.T) {
	f := newRulesFixture(t)
	f.hold(t, "mine", 20, []string{"pkg"}, ReviewCheap, time.Now())

	res := f.check(t, map[string]string{"pkg/fix.go": lines(20, "// fix")})
	if len(res.Stops) != 0 || len(res.Held) != 0 || res.OwnHold == nil {
		t.Fatalf("own hold read as a sibling: stops=%q held=%+v own=%v", stopRules(res), res.Held, res.OwnHold)
	}
}

func TestLiveBundleHolds_DropsHoldsThatEnteredValidationOrMerged(t *testing.T) {
	f := newRulesFixture(t)
	key := ProjectKey(fixtureUpstream)
	// fm/run is held, then a run of it is created: it entered validation.
	f.hold(t, "fm/run", 20, []string{"pkg"}, ReviewCheap, time.Now().Add(-time.Hour))
	if _, err := f.d.InsertRun(f.peer.ID, "refs/heads/fm/run", strings.Repeat("a", 40), f.base); err != nil {
		t.Fatal(err)
	}
	// fm/merged's head is already on the base.
	if _, err := PutBundleHold(f.p.Root(), BundleHold{Repository: key, Branch: "fm/merged", Head: f.base, ProductionLines: 5, Dirs: []string{"."}, Review: ReviewCheap}); err != nil {
		t.Fatal(err)
	}
	// fm/old had a run BEFORE it was held: it still stands.
	if _, err := f.d.InsertRun(f.peer.ID, "refs/heads/fm/old", strings.Repeat("b", 40), f.base); err != nil {
		t.Fatal(err)
	}
	f.hold(t, "fm/old", 20, []string{"pkg"}, ReviewCheap, time.Now().Add(time.Minute))

	live, dropped, err := LiveBundleHolds(context.Background(), LiveHoldsOptions{Root: f.p.Root(), DB: f.d, Dir: f.work, Key: key, BaseRef: "main", Persist: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].Branch != "fm/old" || len(dropped) != 2 {
		t.Fatalf("live = %+v, dropped = %+v", live, dropped)
	}
	stored, _ := ReadBundleHolds(f.p.Root())
	if len(stored) != 1 || stored[0].Branch != "fm/old" {
		t.Fatalf("dropped holds were not removed from the list: %+v", stored)
	}
}

func TestBundleHold_OverdueSignal(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := BundleHold{Branch: "fm/a", ProductionLines: 40, Dirs: []string{"pkg"}, At: now.Add(-(2*time.Hour + 10*time.Minute)).Format(time.RFC3339)}
	if !h.Overdue(now, 2*time.Hour) {
		t.Fatal("a hold of 2h10m is not overdue at a 2h limit")
	}
	if h.Overdue(now, 3*time.Hour) {
		t.Fatal("overdue under the limit")
	}
	if fresh := (BundleHold{At: now.Format(time.RFC3339)}); !fresh.Overdue(now, 0) {
		t.Fatal("max_wait 0 lets a hold wait")
	}
	if got, want := HeldSummary(h, now, 2*time.Hour), "fm/a (40 lines, pkg, 2h10m, hold overdue)"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

// The task limit counts this branch, its named tasks and every held fix
// picked so far; the same task held on two branches counts once.
func TestCheck_HeldFixesStayInsideTheTaskLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxTasks int
		heldTask []string
		want     int
	}{
		{"three tasks by default", 3, nil, 2},
		{"a project limited to two", 2, nil, 1},
		{"grouping disabled", 1, nil, 0},
		{"held branches of one task", 2, []string{"t-9"}, 3},
		{"a held bundle that is too large", 3, []string{"t-1", "t-2", "t-3"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRulesFixture(t)
			for i, branch := range []string{"fm/a", "fm/b", "fm/c"} {
				if _, err := PutBundleHold(f.p.Root(), BundleHold{
					Repository: ProjectKey(fixtureUpstream), Branch: branch, Head: strings.Repeat("e", 40),
					ProductionLines: 10, Dirs: []string{"pkg"}, Review: ReviewCheap, Tasks: tc.heldTask,
					At: time.Now().Add(time.Duration(i-5) * time.Minute).UTC().Format(time.RFC3339),
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.bundle = config.Bundle{MaxTasks: tc.maxTasks, MaxProductionLines: 600, MaxWait: time.Hour}
			res := f.check(t, map[string]string{"pkg/fix.go": lines(20, "// fix")})
			if len(res.Held) != 3 || len(res.Fitting) != tc.want {
				t.Fatalf("held = %d, fitting = %+v; want %d fitting", len(res.Held), res.Fitting, tc.want)
			}
		})
	}
}
