package db

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestReviewExtraFixRound_InsertGetAndOncePerRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := d.InsertRepo(t.TempDir(), "https://example.invalid/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "head1", "base1")
	if err != nil {
		t.Fatal(err)
	}
	step, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	round, err := d.InsertReviewStepRound(step.ID, 2, "auto_fix", nil, nil, "head1", 10)
	if err != nil {
		t.Fatal(err)
	}

	got, err := d.GetReviewExtraFixRound(run.ID)
	if err != nil || got != nil {
		t.Fatalf("initial GetReviewExtraFixRound = %+v, %v; want nil, nil", got, err)
	}

	want := ReviewExtraFixRound{
		RunID:        run.ID,
		StepResultID: step.ID,
		RoundID:      round.ID,
		AuthorizedBy: "supervisor-a",
		Reason:       "fix critical error before merge",
		FindingIDs:   []string{"R1", "R2"},
		AuthorizedAt: 1700000000,
	}
	if err := d.InsertReviewExtraFixRound(want); err != nil {
		t.Fatalf("InsertReviewExtraFixRound: %v", err)
	}
	got, err = d.GetReviewExtraFixRound(run.ID)
	if err != nil || got == nil {
		t.Fatalf("GetReviewExtraFixRound after insert = %+v, %v", got, err)
	}
	if got.AuthorizedBy != want.AuthorizedBy || got.Reason != want.Reason || got.AuthorizedAt != want.AuthorizedAt || !reflect.DeepEqual(got.FindingIDs, want.FindingIDs) {
		t.Fatalf("got = %+v, want %+v", got, want)
	}

	// Second insert for the same run must be refused by PRIMARY KEY (run_id).
	if err := d.InsertReviewExtraFixRound(want); !errors.Is(err, ErrReviewExtraFixRoundAlreadyUsed) {
		t.Fatalf("second InsertReviewExtraFixRound err = %v, want ErrReviewExtraFixRoundAlreadyUsed", err)
	}

	// Legacy read-only databases without review_extra_fix_rounds return nil, nil.
	if _, err := d.sql.Exec(`DROP TABLE review_extra_fix_rounds`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if got, err := ro.GetReviewExtraFixRound(run.ID); err != nil || got != nil {
		t.Fatalf("legacy read-only GetReviewExtraFixRound = %+v, %v; want nil, nil", got, err)
	}
}

func TestRecordExtraFixRoundDecision_AtomicAndOncePerRun(t *testing.T) {
	d := openTestDB(t)
	repo, err := d.InsertRepo(t.TempDir(), "https://example.invalid/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "head1", "base1")
	if err != nil {
		t.Fatal(err)
	}
	step, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	round, err := d.InsertReviewStepRound(step.ID, 2, "auto_fix", nil, nil, "head1", 10)
	if err != nil {
		t.Fatal(err)
	}

	ids := `["R1"]`
	userFindings := `{"findings":[{"id":"R1","severity":"error","file":"a.go","description":"bug"}]}`
	rec := ReviewExtraFixRound{
		RunID:        run.ID,
		StepResultID: step.ID,
		RoundID:      "missing-round",
		AuthorizedBy: "supervisor",
		Reason:       "fix R1",
		FindingIDs:   []string{"R1"},
	}
	// Unknown round ID rolls back the audit insert too.
	if _, err := d.RecordExtraFixRoundDecision("missing-round", &ids, &userFindings, types.ResponseOriginInteractive, rec); err == nil {
		t.Fatal("expected error for missing round ID")
	}
	if got, err := d.GetReviewExtraFixRound(run.ID); err != nil || got != nil {
		t.Fatalf("failed transaction leaked audit row: %+v, %v", got, err)
	}

	rec.RoundID = round.ID
	saved, err := d.RecordExtraFixRoundDecision(round.ID, &ids, &userFindings, types.ResponseOriginInteractive, rec)
	if err != nil {
		t.Fatalf("RecordExtraFixRoundDecision: %v", err)
	}
	if saved == nil || saved.AuthorizedAt == 0 || !reflect.DeepEqual(saved.FindingIDs, []string{"R1"}) {
		t.Fatalf("saved = %+v", saved)
	}

	rounds, err := d.GetRoundsByStep(step.ID)
	if err != nil || len(rounds) != 1 || rounds[0].SelectedFindingIDs == nil || *rounds[0].SelectedFindingIDs != ids {
		t.Fatalf("round selection not persisted atomically: %+v, %v", rounds, err)
	}

	// Second call on the same run fails with ErrReviewExtraFixRoundAlreadyUsed.
	if _, err := d.RecordExtraFixRoundDecision(round.ID, &ids, &userFindings, types.ResponseOriginInteractive, rec); !errors.Is(err, ErrReviewExtraFixRoundAlreadyUsed) {
		t.Fatalf("second RecordExtraFixRoundDecision err = %v, want ErrReviewExtraFixRoundAlreadyUsed", err)
	}
}

func TestGetLatestRunForBranch(t *testing.T) {
	d := openTestDB(t)
	repo, err := d.InsertRepo(t.TempDir(), "https://example.invalid/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.GetLatestRunForBranch(repo.ID, "feature"); err != nil || got != nil {
		t.Fatalf("empty branch = %+v, %v; want nil, nil", got, err)
	}
	r1, err := d.InsertRun(repo.ID, "feature", "h1", "b1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.InsertRun(repo.ID, "other", "h2", "b1"); err != nil {
		t.Fatal(err)
	}
	r2, err := d.InsertRun(repo.ID, "feature", "h3", "b1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.GetLatestRunForBranch(repo.ID, "feature")
	if err != nil || got == nil || got.ID != r2.ID || got.ID == r1.ID {
		t.Fatalf("GetLatestRunForBranch = %+v, %v; want %s", got, err, r2.ID)
	}
}
