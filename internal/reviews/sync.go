package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
)

// Version is the version of the derivation: bump it with every change to how
// events become rows, and with every migration that changes the review
// tables. The next Sync then rebuilds the tables from the journal.
const Version = 1

// ErrNewer is returned when the tables were built by a newer vidan.
var ErrNewer = errors.New("the review tables were built by a newer vidan")

// types are the event types the tables are derived from.
var types = []event.Type{event.TypeRunStarted, event.TypeRunFinished, event.TypeFindingReported, event.TypeSectionReported}

// syncState is the review_sync row.
type syncState struct{ version, seq int64 }

func readState(ctx context.Context, tx *sql.Tx) (syncState, error) {
	var st syncState
	if err := tx.QueryRowContext(ctx, `SELECT version, seq FROM review_sync WHERE id = 1`).Scan(&st.version, &st.seq); err != nil {
		return st, fmt.Errorf("reviews: read review_sync: %w", err)
	}
	if st.version > Version {
		return st, fmt.Errorf("%w (version %d; this vidan knows %d)", ErrNewer, st.version, Version)
	}
	return st, nil
}

// pending reports whether the tables lag the journal.
func pending(ctx context.Context, tx *sql.Tx, st syncState) (bool, error) {
	if st.version < Version {
		return true, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(types)), ", ")
	args := []any{st.seq}
	for _, t := range types {
		args = append(args, string(t))
	}
	var more bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE seq > ? AND type IN (`+marks+`))`, args...).Scan(&more)
	if err != nil {
		return false, fmt.Errorf("reviews: %w", err)
	}
	return more, nil
}

// Sync brings the review tables up to date with the journal: it applies the
// events recorded since the last Sync, or, when Version changed, deletes the
// tables' rows and applies every event again, in one transaction. It takes
// the journal's write lock only when there is something to apply.
func Sync(ctx context.Context, j *journal.Journal) error {
	var todo bool
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		st, err := readState(ctx, tx)
		if err != nil {
			return err
		}
		todo, err = pending(ctx, tx, st)
		return err
	})
	if err != nil || !todo {
		return err
	}
	return j.Update(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Read again under the lock: another process may have synced.
		st, err := readState(ctx, tx)
		if err != nil {
			return err
		}
		if st.version < Version {
			for _, table := range []string{"reviews", "review_findings", "review_sections"} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
					return fmt.Errorf("reviews: rebuild: %w", err)
				}
			}
			st.seq = 0
		}
		evs, err := journal.ReadTx(ctx, tx, journal.Query{AfterSeq: st.seq, Types: types})
		if err != nil {
			return err
		}
		for _, e := range evs {
			if err := apply(ctx, tx, e); err != nil {
				return fmt.Errorf("reviews: seq %d (%s v%d): %w", e.Seq, e.Type, e.SchemaVersion, err)
			}
			st.seq = e.Seq
		}
		_, err = tx.ExecContext(ctx, `UPDATE review_sync SET version = ?, seq = ? WHERE id = 1`, Version, st.seq)
		return err
	})
}

// apply derives rows from one event. A run.finished updates its run only
// once: the first one wins, as for the scheduler.
func apply(ctx context.Context, tx *sql.Tx, e event.Event) error {
	if v := e.SchemaVersion; v < 1 || v > event.SchemaVersion(e.Type) {
		return fmt.Errorf("schema version %d is unknown to this vidan", v)
	}
	switch e.Type {
	case event.TypeRunStarted:
		var p event.RunStarted
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		var kind, reviewAt, setHash any
		if p.Review != nil {
			kind, reviewAt, setHash = p.Review.Kind, stamp(p.Review.ReviewAt), p.Review.SetHash
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO reviews (
				run_id, seq, repo, pr, source, reviewer, head_sha, started_at, started_version, started,
				kind, review_at, set_hash
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (run_id) DO NOTHING`,
			e.Subject.RunID, e.Seq, e.Subject.Repo, e.Subject.PR, string(e.Source), p.Reviewer, p.HeadSHA,
			stamp(e.OccurredAt), e.SchemaVersion, string(e.Data), kind, reviewAt, setHash)
		return err

	case event.TypeRunFinished:
		var p event.RunFinished
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE reviews SET
				finished_at = ?, status = ?, error_kind = ?, model = ?, cost_usd = ?, finished_version = ?, finished = ?
			WHERE run_id = ? AND status IS NULL`,
			stamp(e.OccurredAt), p.Status, nullable(p.ErrorKind), nullable(p.Model), p.CostUSD, e.SchemaVersion, string(e.Data),
			e.Subject.RunID)
		return err

	case event.TypeFindingReported:
		var p event.FindingReported
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_findings (
				run_id, seq, finding_id, path, rule, severity, fingerprint, finding
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (run_id, seq) DO NOTHING`,
			e.Subject.RunID, e.Seq, e.Subject.FindingID, p.Path, p.Rule, p.Severity,
			Fingerprint(e.Subject.Repo, p.Finding), string(e.Data))
		return err

	case event.TypeSectionReported:
		var p event.Section
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO review_sections (run_id, seq, skill, title, section)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (run_id, seq) DO NOTHING`,
			e.Subject.RunID, e.Seq, p.Skill, p.Title, string(e.Data))
		return err
	}
	return nil
}

// Fingerprint identifies a finding across runs and heads: the same rule on
// the same symbol of the same file. Lines and wording change between runs,
// so they are left out.
func Fingerprint(repo string, f event.Finding) string {
	h := sha256.New()
	for _, part := range []string{strings.ToLower(repo), f.Rule, f.Path, f.Symbol} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
