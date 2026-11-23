package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
)

// ErrNotFound is returned when no run matches.
var ErrNotFound = errors.New("no such review")

// Latest returns the ID of the newest succeeded run of a pull request whose
// reviewer reviews (not the daemon's noop), or of its newest run when none
// succeeded: a failed run does not hide the last good review. The repository
// matches without regard to case. Call Sync first.
func Latest(ctx context.Context, j *journal.Journal, repo string, pr int) (string, error) {
	var id string
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT run_id FROM reviews
			WHERE repo = ? AND pr = ? AND reviewer <> 'noop'
			ORDER BY status = 'succeeded' DESC, seq DESC LIMIT 1`, repo, pr).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w of %s#%d (the daemon's noop runs are left out)", ErrNotFound, repo, pr)
	}
	return id, err
}

// Load returns the report of a run as recorded. A run that is still open has
// no status. Call Sync first.
func Load(ctx context.Context, j *journal.Journal, runID string) (reviewer.Report, error) {
	var r reviewer.Report
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			startedAt string
			started   string
			finished  sql.NullString
		)
		err := tx.QueryRowContext(ctx, `SELECT repo, pr, started_at, started, finished FROM reviews WHERE run_id = ?`, runID).
			Scan(&r.Repo, &r.Number, &startedAt, &started, &finished)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: run %s", ErrNotFound, runID)
		}
		if err != nil {
			return err
		}
		r.RunID = runID
		if r.StartedAt, err = time.Parse(time.RFC3339Nano, startedAt); err != nil {
			return err
		}
		var s event.RunStarted
		if err := json.Unmarshal([]byte(started), &s); err != nil {
			return fmt.Errorf("run.started: %w", err)
		}
		r.HeadSHA, r.Reviewer = s.HeadSHA, s.Reviewer
		if v := s.Review; v != nil {
			r.Title, r.URL, r.Kind, r.MergeBase, r.ReviewAt = v.Title, v.URL, v.Kind, v.MergeBase, v.ReviewAt.UTC()
			r.Skills, r.SetHash, r.MinSeverity = v.Skills, v.SetHash, v.MinSeverity
		}
		if finished.Valid {
			var f event.RunFinished
			if err := json.Unmarshal([]byte(finished.String), &f); err != nil {
				return fmt.Errorf("run.finished: %w", err)
			}
			r.Status, r.ErrorKind, r.Error = f.Status, f.ErrorKind, f.Error
			r.Model, r.CLIVersion, r.Turns, r.DurationMS, r.CostUSD = f.Model, f.CLIVersion, f.Turns, f.DurationMS, f.CostUSD
			if f.Tokens != nil {
				r.Tokens = *f.Tokens
			}
			r.Summary, r.NotChecked, r.Rejected = f.Summary, f.NotChecked, f.Rejected
		}

		rows, err := tx.QueryContext(ctx, `SELECT finding FROM review_findings WHERE run_id = ? ORDER BY seq`, runID)
		if err != nil {
			return err
		}
		if err := scanJSON(rows, func(data []byte) error {
			var f event.FindingReported
			if err := json.Unmarshal(data, &f); err != nil {
				return fmt.Errorf("finding: %w", err)
			}
			r.Findings = append(r.Findings, f.Finding)
			return nil
		}); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT section FROM review_sections WHERE run_id = ? ORDER BY seq`, runID)
		if err != nil {
			return err
		}
		return scanJSON(rows, func(data []byte) error {
			var s event.Section
			if err := json.Unmarshal(data, &s); err != nil {
				return fmt.Errorf("section: %w", err)
			}
			r.Sections = append(r.Sections, s)
			return nil
		})
	})
	if err != nil {
		return reviewer.Report{}, err
	}
	r.Normalize()
	return r, nil
}

// scanJSON calls fn with the one text column of each row, and closes rows.
func scanJSON(rows *sql.Rows, fn func([]byte) error) error {
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return err
		}
		if err := fn([]byte(data)); err != nil {
			return err
		}
	}
	return rows.Err()
}
