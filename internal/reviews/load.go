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

// LatestOfHead returns the ID of the newest run of a pull request's head
// that succeeded, by a reviewer that reviews (not the daemon's noop). The
// repository matches without regard to case. Call Sync first.
func LatestOfHead(ctx context.Context, j *journal.Journal, repo string, pr int, head string) (string, error) {
	var id string
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT run_id FROM reviews
			WHERE repo = ? AND pr = ? AND head_sha = ? AND reviewer <> 'noop' AND status = 'succeeded'
			ORDER BY seq DESC LIMIT 1`, repo, pr, head).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w of %s#%d at head %.10s that succeeded", ErrNotFound, repo, pr, head)
	}
	return id, err
}

// LatestEngineOfHead returns the ID of the daemon's newest succeeded run of
// a pull request's head by reviewer: the review that answers an ask made
// after it, as package queue decides (a one-shot review answers none). The
// repository matches without regard to case. Call Sync first.
func LatestEngineOfHead(ctx context.Context, j *journal.Journal, repo string, pr int, head, reviewer string) (string, error) {
	var id string
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT run_id FROM reviews
			WHERE repo = ? AND pr = ? AND head_sha = ? AND source = 'engine' AND reviewer = ? AND status = 'succeeded'
			ORDER BY seq DESC LIMIT 1`, repo, pr, head, reviewer).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w of %s#%d at head %.10s by the daemon that succeeded", ErrNotFound, repo, pr, head)
	}
	return id, err
}

// EngineRun is a run of the daemon, by its run.started seq.
type EngineRun struct {
	RunID string
	Seq   int64
	// Asked says the run answers an ask for a review (docs/asks.md): the
	// scheduler started it for an open ask (its decision says when), or an
	// ask names its head, as when the ask came while it ran.
	Asked bool
}

// SucceededEngineRuns returns the daemon's succeeded runs of repo by
// reviewer, whose run.started seq is greater than after, in seq order. The
// repository matches without regard to case. Call Sync first.
func SucceededEngineRuns(ctx context.Context, j *journal.Journal, repo, reviewer string, after int64) ([]EngineRun, error) {
	var out []EngineRun
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT r.run_id, r.seq,
				json_extract(r.started, '$.decision.asked') IS NOT NULL OR EXISTS (
					SELECT 1 FROM events e WHERE e.type = ? AND e.repo = r.repo COLLATE NOCASE
						AND e.pr = r.pr AND json_extract(e.data, '$.head_sha') = r.head_sha)
			FROM reviews r
			WHERE r.repo = ? AND r.source = 'engine' AND r.reviewer = ? AND r.status = 'succeeded' AND r.seq > ?
			ORDER BY r.seq`, string(event.TypeReviewAsked), repo, reviewer, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r EngineRun
			if err := rows.Scan(&r.RunID, &r.Seq, &r.Asked); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
