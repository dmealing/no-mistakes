package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// ErrReviewExtraFixRoundAlreadyUsed is returned when a run already recorded its
// one supervisor-authorized extra Review fix round.
var ErrReviewExtraFixRoundAlreadyUsed = errors.New("extra review fix round already authorized for this run")

// ReviewExtraFixRound is the durable audit record for the single
// supervisor-authorized extra Review fix round permitted after
// review.max_fix_rounds is exhausted.
type ReviewExtraFixRound struct {
	RunID        string
	StepResultID string
	RoundID      string
	AuthorizedBy string
	Reason       string
	FindingIDs   []string
	AuthorizedAt int64
}

func (d *DB) hasTable(table string) bool {
	var name string
	err := d.sql.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
	return err == nil && name == table
}

func validateReviewExtraFixRound(rec ReviewExtraFixRound) (ReviewExtraFixRound, string, error) {
	rec.RunID = strings.TrimSpace(rec.RunID)
	rec.StepResultID = strings.TrimSpace(rec.StepResultID)
	rec.RoundID = strings.TrimSpace(rec.RoundID)
	rec.AuthorizedBy = strings.TrimSpace(rec.AuthorizedBy)
	rec.Reason = strings.TrimSpace(rec.Reason)
	if rec.RunID == "" || rec.StepResultID == "" || rec.RoundID == "" {
		return rec, "", fmt.Errorf("record extra review fix round: run_id, step_result_id, and round_id are required")
	}
	if rec.AuthorizedBy == "" {
		return rec, "", fmt.Errorf("record extra review fix round: authorized_by is required")
	}
	if rec.Reason == "" {
		return rec, "", fmt.Errorf("record extra review fix round: reason is required")
	}
	ids := make([]string, 0, len(rec.FindingIDs))
	seen := make(map[string]bool, len(rec.FindingIDs))
	for _, id := range rec.FindingIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return rec, "", fmt.Errorf("record extra review fix round: at least one finding ID is required")
	}
	rec.FindingIDs = ids
	if rec.AuthorizedAt == 0 {
		rec.AuthorizedAt = now()
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return rec, "", fmt.Errorf("encode extra review fix round finding IDs: %w", err)
	}
	return rec, string(encoded), nil
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}

// InsertReviewExtraFixRound persists the one-per-run supervisor authorization.
// A second insert for the same run fails with ErrReviewExtraFixRoundAlreadyUsed.
func (d *DB) InsertReviewExtraFixRound(rec ReviewExtraFixRound) error {
	rec, idsJSON, err := validateReviewExtraFixRound(rec)
	if err != nil {
		return err
	}
	_, err = d.sql.Exec(
		`INSERT INTO review_extra_fix_rounds (run_id, step_result_id, round_id, authorized_by, reason, finding_ids_json, authorized_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.RunID, rec.StepResultID, rec.RoundID, rec.AuthorizedBy, rec.Reason, idsJSON, rec.AuthorizedAt,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return ErrReviewExtraFixRoundAlreadyUsed
		}
		return fmt.Errorf("record extra review fix round: %w", err)
	}
	return nil
}

// RecordExtraFixRoundDecision atomically records both the parked round's user
// fix selection and the one-per-run supervisor authorization audit record.
func (d *DB) RecordExtraFixRoundDecision(roundID string, selectedFindingIDs *string, userFindingsJSON *string, origin types.ResponseOrigin, rec ReviewExtraFixRound) (*ReviewExtraFixRound, error) {
	rec, idsJSON, err := validateReviewExtraFixRound(rec)
	if err != nil {
		return nil, err
	}
	if selectedFindingIDs == nil || strings.TrimSpace(*selectedFindingIDs) == "" {
		return nil, fmt.Errorf("record extra review fix round decision: selected finding IDs are required")
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin extra review fix round decision: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO review_extra_fix_rounds (run_id, step_result_id, round_id, authorized_by, reason, finding_ids_json, authorized_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.RunID, rec.StepResultID, rec.RoundID, rec.AuthorizedBy, rec.Reason, idsJSON, rec.AuthorizedAt,
	); err != nil {
		if isUniqueConstraintErr(err) {
			return nil, ErrReviewExtraFixRoundAlreadyUsed
		}
		return nil, fmt.Errorf("record extra review fix round: %w", err)
	}

	source := RoundSelectionSourceUser
	res, err := tx.Exec(
		`UPDATE step_rounds SET selected_finding_ids = ?, selection_source = ?, user_findings_json = ?, response_origin = ? WHERE id = ?`,
		selectedFindingIDs, &source, userFindingsJSON, origin.OrUnknown(), roundID,
	)
	if err != nil {
		return nil, fmt.Errorf("record extra review fix round selection: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, fmt.Errorf("record extra review fix round selection: round %s not found", roundID)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit extra review fix round decision: %w", err)
	}
	return &rec, nil
}

// GetReviewExtraFixRound returns the supervisor-authorized extra Review fix
// round record for runID, or nil when none was recorded. Legacy read-only
// databases predating the table return nil, nil.
func (d *DB) GetReviewExtraFixRound(runID string) (*ReviewExtraFixRound, error) {
	if !d.hasTable("review_extra_fix_rounds") {
		return nil, nil
	}
	rec := &ReviewExtraFixRound{}
	var idsJSON string
	err := d.sql.QueryRow(
		`SELECT run_id, step_result_id, round_id, authorized_by, reason, finding_ids_json, authorized_at FROM review_extra_fix_rounds WHERE run_id = ?`,
		runID,
	).Scan(&rec.RunID, &rec.StepResultID, &rec.RoundID, &rec.AuthorizedBy, &rec.Reason, &idsJSON, &rec.AuthorizedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get extra review fix round: %w", err)
	}
	if err := json.Unmarshal([]byte(idsJSON), &rec.FindingIDs); err != nil {
		return nil, fmt.Errorf("decode extra review fix round finding IDs: %w", err)
	}
	return rec, nil
}

// GetLatestRunForBranch returns the most recent run for (repoID, branch), or
// nil when the branch has no recorded runs. Uses idx_runs_repo_branch_created_id.
func (d *DB) GetLatestRunForBranch(repoID, branch string) (*Run, error) {
	r := &Run{}
	err := scanRun(d.sql.QueryRow(
		`SELECT `+d.runColumns()+` FROM runs WHERE repo_id = ? AND branch = ? ORDER BY created_at DESC, id DESC LIMIT 1`,
		repoID, branch,
	), r)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get latest run for branch: %w", err)
	}
	return r, nil
}
