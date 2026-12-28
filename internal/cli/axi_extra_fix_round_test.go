package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestAxiRespond_ExtraFixRoundFlagsValidation(t *testing.T) {
	for name, args := range map[string][]string{
		"missing authorized-by": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--reason", "fix R1", "--findings", "R1", "--wait", "3s",
		},
		"blank authorized-by": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--authorized-by", "   ", "--reason", "fix R1", "--findings", "R1", "--wait", "3s",
		},
		"missing reason": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--authorized-by", "lead", "--findings", "R1", "--wait", "3s",
		},
		"missing findings": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--authorized-by", "lead", "--reason", "fix R1", "--wait", "3s",
		},
		"combined with --yes": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--authorized-by", "lead", "--reason", "fix R1", "--findings", "R1", "--yes", "--wait", "3s",
		},
		"combined with --add-finding": {
			"axi", "respond", "--action", "fix", "--allow-extra-fix-round",
			"--authorized-by", "lead", "--reason", "fix R1", "--findings", "R1",
			"--add-finding", `{"description":"extra","action":"auto-fix"}`, "--wait", "3s",
		},
		"non-fix action": {
			"axi", "respond", "--action", "approve", "--allow-extra-fix-round",
			"--authorized-by", "lead", "--reason", "fix R1", "--findings", "R1", "--wait", "3s",
		},
		"authorized-by without allow flag": {
			"axi", "respond", "--action", "fix", "--authorized-by", "lead", "--findings", "R1", "--wait", "3s",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var responded atomic.Bool
			fx := newAxiTimeoutFixture(t, axiTimeoutOpts{
				respond: func(context.Context, json.RawMessage) (interface{}, error) {
					responded.Store(true)
					return &ipc.RespondResult{OK: true}, nil
				},
			})
			fx.setGetRun(func(context.Context, int) (*ipc.RunInfo, error) { return fx.awaiting(), nil })

			out, err := executeCmd(args...)
			var ee *exitError
			if !errors.As(err, &ee) || ee.code != 2 {
				t.Fatalf("error = %v, want exit 2\n%s", err, out)
			}
			if responded.Load() {
				t.Fatal("invalid extra-fix-round flags must be refused before calling daemon")
			}
		})
	}
}

func TestAxiRespond_ExtraFixRoundForwardsAndEchoesAudit(t *testing.T) {
	var got ipc.RespondParams
	var responded atomic.Bool
	fx := newAxiTimeoutFixture(t, axiTimeoutOpts{
		respond: func(_ context.Context, raw json.RawMessage) (interface{}, error) {
			if err := json.Unmarshal(raw, &got); err != nil {
				return nil, err
			}
			responded.Store(true)
			return &ipc.RespondResult{
				OK:      true,
				Fixed:   []string{"R1"},
				Ignored: []string{"R2"},
				ExtraFixRound: &ipc.ReviewExtraFixRoundInfo{
					AuthorizedBy: "lead",
					Reason:       "fix critical R1",
					FindingIDs:   []string{"R1"},
					AuthorizedAt: 1700000000,
				},
			}, nil
		},
	})
	fx.setGetRun(func(context.Context, int) (*ipc.RunInfo, error) {
		if responded.Load() {
			r := fx.completed()
			r.ReviewExtraFixRound = &ipc.ReviewExtraFixRoundInfo{
				AuthorizedBy: "lead",
				Reason:       "fix critical R1",
				FindingIDs:   []string{"R1"},
				AuthorizedAt: 1700000000,
			}
			return r, nil
		}
		return fx.awaiting(), nil
	})

	out, err := executeCmd(
		"axi", "respond",
		"--action", "fix",
		"--allow-extra-fix-round",
		"--authorized-by", "  lead  ",
		"--reason", "  fix critical R1  ",
		"--findings", "R1",
		"--wait", "3s",
	)
	if err != nil {
		t.Fatalf("respond: %v\n%s", err, out)
	}
	if got.ExtraFixRound == nil || got.ExtraFixRound.AuthorizedBy != "lead" || got.ExtraFixRound.Reason != "fix critical R1" {
		t.Fatalf("forwarded ExtraFixRound = %+v", got.ExtraFixRound)
	}
	if got.ApprovalReason != "" {
		t.Fatalf("ApprovalReason must stay empty for extra fix round, got %q", got.ApprovalReason)
	}
	if strings.Join(got.FindingIDs, ",") != "R1" {
		t.Fatalf("forwarded findings = %v, want [R1]", got.FindingIDs)
	}
	for _, want := range []string{"extra_fix_round:", "authorized_by: lead", "reason: fix critical R1", "review_extra_fix_round:", "outcome: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestAxiStatus_ShowsReviewExtraFixRoundAudit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("NM_HOME", home)
	p, err := paths.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	wd := t.TempDir()
	cliGit(t, wd, "init", "-b", "feature/audit")
	cliGit(t, wd, "config", "user.email", "test@example.invalid")
	cliGit(t, wd, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(wd, "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, wd, "add", ".")
	cliGit(t, wd, "commit", "-m", "init")
	head := cliGit(t, wd, "rev-parse", "HEAD")

	repo, err := d.InsertRepo(wd, "https://example.invalid/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature/audit", head, head)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	round, err := d.InsertReviewStepRound(sr.ID, 2, "auto_fix", nil, nil, head, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.InsertReviewExtraFixRound(db.ReviewExtraFixRound{
		RunID:        run.ID,
		StepResultID: sr.ID,
		RoundID:      round.ID,
		AuthorizedBy: "supervisor-x",
		Reason:       "fix error R1 inside run",
		FindingIDs:   []string{"R1", "R3"},
		AuthorizedAt: 1700000000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(run.ID, types.RunCompleted); err != nil {
		t.Fatal(err)
	}

	orig, _ := os.Getwd()
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	out, err := executeCmd("axi", "status", "--run", run.ID)
	if err != nil {
		t.Fatalf("axi status: %v\n%s", err, out)
	}
	for _, want := range []string{
		"review_extra_fix_round:",
		"authorized_by: supervisor-x",
		"reason: fix error R1 inside run",
		"R1,R3",
		`authorized_at: "2023-11-14T22:13:20Z"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("axi status missing %q:\n%s", want, out)
		}
	}
}

func TestAxiRun_StartHintWhenPreviousRunEndedAtRoundLimit(t *testing.T) {
	exhaustedJSON := `{"findings":[{"id":"R1","severity":"error","file":"a.go","description":"bug","action":"auto-fix"},{"id":"review-fix-rounds-exhausted","severity":"warning","action":"ask-user","description":"fix_rounds_exhausted: Review used 1/1 fix rounds"}]}`

	seedPrevRun := func(t *testing.T, p *paths.Paths, status types.RunStatus, findingsJSON string) string {
		t.Helper()
		d, err := db.Open(p.DB())
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		repos, err := d.GetRepos()
		if err != nil || len(repos) == 0 {
			t.Fatalf("repos: %v, %v", repos, err)
		}
		r, err := d.InsertRun(repos[0].ID, "feature/omit", strings.Repeat("1", 40), strings.Repeat("0", 40))
		if err != nil {
			t.Fatal(err)
		}
		sr, err := d.InsertStepResult(r.ID, types.StepReview)
		if err != nil {
			t.Fatal(err)
		}
		if findingsJSON != "" {
			if err := d.SetStepFindings(sr.ID, findingsJSON); err != nil {
				t.Fatal(err)
			}
			if _, err := d.InsertReviewStepRound(sr.ID, 2, "auto_fix", &findingsJSON, nil, strings.Repeat("1", 40), 1); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.UpdateRunStatus(r.ID, status); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}

	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, p *paths.Paths)
		wantHint bool
	}{
		{
			name:     "aborted at fix_rounds_exhausted shows hint",
			setup:    func(t *testing.T, p *paths.Paths) { seedPrevRun(t, p, types.RunFailed, exhaustedJSON) },
			wantHint: true,
		},
		{
			name:     "completed after review-fix-rounds-exhausted shows hint",
			setup:    func(t *testing.T, p *paths.Paths) { seedPrevRun(t, p, types.RunCompleted, exhaustedJSON) },
			wantHint: true,
		},
		{
			name:     "clean completed run shows no hint",
			setup:    func(t *testing.T, p *paths.Paths) { seedPrevRun(t, p, types.RunCompleted, "") },
			wantHint: false,
		},
		{
			name: "newer clean run supersedes older exhausted run",
			setup: func(t *testing.T, p *paths.Paths) {
				seedPrevRun(t, p, types.RunFailed, exhaustedJSON)
				seedPrevRun(t, p, types.RunCompleted, "")
			},
			wantHint: false,
		},
		{
			name:     "no previous run shows no hint",
			setup:    func(t *testing.T, p *paths.Paths) {},
			wantHint: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launched, p := triageRunFixture(t)
			tc.setup(t, p)

			var stdout, stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.Flags().String(triageOverrideFlag, "", "")
			_ = runAxiRunWithLaunchProof(cmd, false, nil, "ship the widget", "", false, "", "", 2*time.Second)

			if len(*launched) == 0 {
				t.Fatalf("expected run launch; stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
			}
			gotErr := stderr.String()
			gotOut := stdout.String()
			if tc.wantHint {
				for _, want := range []string{"--allow-extra-fix-round", "--authorized-by", "--reason", "--findings"} {
					if !strings.Contains(gotErr, want) {
						t.Errorf("start stderr hint missing %q:\n%s", want, gotErr)
					}
					if !strings.Contains(gotOut, want) {
						t.Errorf("start stdout hint missing %q:\n%s", want, gotOut)
					}
				}
				if !strings.Contains(gotOut, "review_round_limit_hint:") {
					t.Errorf("stdout missing review_round_limit_hint field:\n%s", gotOut)
				}
			} else {
				if strings.Contains(gotErr, "--allow-extra-fix-round") || strings.Contains(gotOut, "review_round_limit_hint:") {
					t.Errorf("unexpected hint when previous run did not end at round limit:\nstdout=%s\nstderr=%s", gotOut, gotErr)
				}
			}
		})
	}
}

// postMergeRunFixture builds a real git repo + fake daemon where the current
// branch ("feature/omit") has a completed previous run at the validated head,
// and optionally merges main cleanly, with a production conflict, or adds a
// require-no-mistakes workflow.
func postMergeRunFixture(t *testing.T, setupBranch func(t *testing.T, wd string) (gatedSHA string)) (*[]string, *paths.Paths) {
	t.Helper()
	launched, p := triageRunFixture(t)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	gatedSHA := setupBranch(t, wd)

	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repos, err := d.GetRepos()
	if err != nil || len(repos) == 0 {
		t.Fatalf("repos: %v, %v", repos, err)
	}
	baseSHA := cliGit(t, wd, "rev-parse", "main")
	r, err := d.InsertRun(repos[0].ID, "feature/omit", gatedSHA, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(r.ID, types.RunCompleted); err != nil {
		t.Fatal(err)
	}
	return launched, p
}

func TestAxiRun_AutoPostMergeCheck(t *testing.T) {
	t.Run("auto-skip on clean merge after passed run", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			gated := cliGit(t, wd, "rev-parse", "HEAD")
			// Advance main with an unrelated file and merge cleanly into feature/omit.
			cliGit(t, wd, "checkout", "main")
			if err := os.WriteFile(filepath.Join(wd, "other.txt"), []byte("main advance\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "other.txt")
			cliGit(t, wd, "commit", "-m", "advance main")
			cliGit(t, wd, "checkout", "feature/omit")
			cliGit(t, wd, "merge", "--no-ff", "-m", "merge main", "main")
			return gated
		})

		out, err := runAxiRunForTriageTest(t, nil)
		if err != nil {
			t.Fatalf("clean post-merge should exit 0 without starting a run, got err=%v\n%s", err, out)
		}
		if len(*launched) != 0 {
			t.Fatalf("clean post-merge must NOT launch a new run, launched=%v\n%s", *launched, out)
		}
		for _, want := range []string{"verdict: no new run", "clean merge", "--triage-override"} {
			if !strings.Contains(out, want) {
				t.Fatalf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("auto-skip on docs-only conflict resolution after passed run", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			if err := os.WriteFile(filepath.Join(wd, "README.md"), []byte("feature docs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "README.md")
			cliGit(t, wd, "commit", "-m", "feature docs")
			gated := cliGit(t, wd, "rev-parse", "HEAD")

			cliGit(t, wd, "checkout", "main")
			if err := os.WriteFile(filepath.Join(wd, "README.md"), []byte("main docs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "README.md")
			cliGit(t, wd, "commit", "-m", "main docs")

			cliGit(t, wd, "checkout", "feature/omit")
			_ = runGitAllowFail(wd, "merge", "main")
			if err := os.WriteFile(filepath.Join(wd, "README.md"), []byte("combined docs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "README.md")
			cliGit(t, wd, "commit", "-m", "resolve docs conflict")
			return gated
		})

		out, err := runAxiRunForTriageTest(t, nil)
		if err != nil {
			t.Fatalf("docs-only post-merge should exit 0 without starting a run, got err=%v\n%s", err, out)
		}
		if len(*launched) != 0 {
			t.Fatalf("docs-only post-merge must NOT launch a new run, launched=%v\n%s", *launched, out)
		}
		if !strings.Contains(out, "verdict: no new run") {
			t.Fatalf("output missing verdict: no new run:\n%s", out)
		}
	})

	t.Run("proceeds on production conflict resolution", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			// Feature modifies app.go (already exists or added on both sides).
			if err := os.WriteFile(filepath.Join(wd, "app.go"), []byte("package app\nfunc V() int { return 1 }\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "app.go")
			cliGit(t, wd, "commit", "-m", "feature app.go")
			gated := cliGit(t, wd, "rev-parse", "HEAD")

			cliGit(t, wd, "checkout", "main")
			if err := os.WriteFile(filepath.Join(wd, "app.go"), []byte("package app\nfunc V() int { return 2 }\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "app.go")
			cliGit(t, wd, "commit", "-m", "main app.go")

			cliGit(t, wd, "checkout", "feature/omit")
			// Conflict on app.go, hand-resolved in production code.
			_ = runGitAllowFail(wd, "merge", "main")
			if err := os.WriteFile(filepath.Join(wd, "app.go"), []byte("package app\nfunc V() int { return 3 }\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "app.go")
			cliGit(t, wd, "commit", "-m", "resolve prod conflict")
			return gated
		})

		out, _ := runAxiRunForTriageTest(t, nil)
		if len(*launched) == 0 {
			t.Fatalf("prod conflict resolution must proceed to launch a new run:\n%s", out)
		}
		if strings.Contains(out, "verdict: no new run") {
			t.Fatalf("prod conflict must not emit no new run:\n%s", out)
		}
	})

	t.Run("proceeds on non-merge HEAD", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			gated := cliGit(t, wd, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(wd, "extra.go"), []byte("package app\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "extra.go")
			cliGit(t, wd, "commit", "-m", "ordinary commit on top of validated head")
			return gated
		})

		out, _ := runAxiRunForTriageTest(t, nil)
		if len(*launched) == 0 {
			t.Fatalf("non-merge HEAD must proceed to launch a new run:\n%s", out)
		}
		if strings.Contains(out, "verdict: no new run") {
			t.Fatalf("non-merge HEAD must not emit no new run:\n%s", out)
		}
	})

	t.Run("proceeds when require-no-mistakes workflow is present", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			wfDir := filepath.Join(wd, ".github", "workflows")
			if err := os.MkdirAll(wfDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wfDir, "enforce.yml"), []byte("jobs:\n  gate:\n    steps:\n      - uses: org/repo/.github/actions/require-no-mistakes@v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", ".github/workflows/enforce.yml")
			cliGit(t, wd, "commit", "-m", "add enforce workflow")
			gated := cliGit(t, wd, "rev-parse", "HEAD")

			cliGit(t, wd, "checkout", "main")
			if err := os.WriteFile(filepath.Join(wd, "other.txt"), []byte("main advance\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "other.txt")
			cliGit(t, wd, "commit", "-m", "advance main")

			cliGit(t, wd, "checkout", "feature/omit")
			cliGit(t, wd, "merge", "--no-ff", "-m", "merge main", "main")
			return gated
		})

		out, _ := runAxiRunForTriageTest(t, nil)
		if len(*launched) == 0 {
			t.Fatalf("repo with require-no-mistakes workflow must proceed to launch a new run:\n%s", out)
		}
		if strings.Contains(out, "verdict: no new run") {
			t.Fatalf("repo with require-no-mistakes workflow must not emit no new run:\n%s", out)
		}
	})

	t.Run("proceeds with --triage-override", func(t *testing.T) {
		launched, _ := postMergeRunFixture(t, func(t *testing.T, wd string) string {
			gated := cliGit(t, wd, "rev-parse", "HEAD")
			cliGit(t, wd, "checkout", "main")
			if err := os.WriteFile(filepath.Join(wd, "other.txt"), []byte("main advance\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cliGit(t, wd, "add", "other.txt")
			cliGit(t, wd, "commit", "-m", "advance main")
			cliGit(t, wd, "checkout", "feature/omit")
			cliGit(t, wd, "merge", "--no-ff", "-m", "merge main", "main")
			return gated
		})

		reason := "want full validation anyway"
		out, _ := runAxiRunForTriageTest(t, &reason)
		if len(*launched) == 0 {
			t.Fatalf("--triage-override must proceed to launch a new run:\n%s", out)
		}
		if strings.Contains(out, "verdict: no new run") {
			t.Fatalf("--triage-override must not emit no new run:\n%s", out)
		}
	})
}

func runGitAllowFail(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	return cmd.Run()
}
