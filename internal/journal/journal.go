// Package journal is vidan's append-only event log, stored in SQLite. Every
// fact is appended here first; all other state is derived from it.
//
// One goroutine owns all writes. It inserts each batch of events in a single
// transaction and, inside the same transaction, hands every newly inserted
// event to the Applier, so derived state never disagrees with the log.
package journal

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stuparm/vidan/internal/event"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// ErrClosed is returned by Append after Close.
var ErrClosed = errors.New("journal: closed")

// Applier updates derived state inside the transaction that inserts an event.
// It is called only for events that were actually inserted, never for
// duplicates, so state derived incrementally equals state rebuilt from the log.
// An error rolls back the whole batch.
type Applier interface {
	Apply(ctx context.Context, tx *sql.Tx, ev event.Event) error
}

// Option configures a Journal.
type Option func(*Journal)

// WithApplier sets the Applier. Without one, events are only stored.
func WithApplier(a Applier) Option { return func(j *Journal) { j.applier = a } }

// WithClock replaces time.Now, for tests.
func WithClock(now func() time.Time) Option { return func(j *Journal) { j.now = now } }

// Journal is the event log. It is safe for concurrent use.
type Journal struct {
	writer  *sql.DB // a single connection, used only by the writer goroutine
	reader  *sql.DB // read-only connections
	applier Applier
	now     func() time.Time
	entropy io.Reader // monotonic ULID entropy; not safe for concurrent use, so writer goroutine only

	requests  chan appendRequest
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

type appendRequest struct {
	ctx    context.Context
	events []event.Event
	result chan appendResult // buffered, so the writer never blocks on an abandoned request
}

type appendResult struct {
	inserted []event.Event
	err      error
}

// Open opens the journal at path, creating the database and applying pending
// migrations as needed. The caller must Close it.
func Open(ctx context.Context, path string, opts ...Option) (*Journal, error) {
	j := &Journal{
		now:      time.Now,
		entropy:  ulid.Monotonic(rand.Reader, 0),
		requests: make(chan appendRequest),
		quit:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	for _, opt := range opts {
		opt(j)
	}

	// BEGIN IMMEDIATE takes the write lock at the start of a transaction.
	// A deferred transaction that upgrades from read to write can fail with
	// SQLITE_BUSY_SNAPSHOT, which busy_timeout does not retry.
	writer, err := sql.Open("sqlite", dsn(path,
		"_journal_mode=WAL",
		"_synchronous=NORMAL",
		"_foreign_keys=1",
		"_txlock=immediate",
	))
	if err != nil {
		return nil, fmt.Errorf("journal: open %s: %w", path, err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := migrate(ctx, writer, j.now()); err != nil {
		writer.Close()
		return nil, err
	}

	// WAL mode is stored in the database file by now, so readers only need to
	// be read-only. mode=ro is not used: WAL readers must write the -shm file.
	reader, err := sql.Open("sqlite", dsn(path, "_query_only=1"))
	if err != nil {
		writer.Close()
		return nil, fmt.Errorf("journal: open %s for reading: %w", path, err)
	}
	reader.SetMaxOpenConns(4)

	j.writer, j.reader = writer, reader
	go j.writeLoop()
	return j, nil
}

// dsn builds a modernc.org/sqlite data source name. The driver applies
// _busy_timeout first and _query_only last, whatever their order here.
func dsn(path string, params ...string) string {
	params = append([]string{"_busy_timeout=5000"}, params...)
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + strings.Join(params, "&")
}

// Close stops the writer after the batch it is writing, if any, and closes the
// database. Appends after Close fail with ErrClosed.
func (j *Journal) Close() error {
	var err error
	j.closeOnce.Do(func() {
		close(j.quit)
		<-j.done
		err = errors.Join(j.writer.Close(), j.reader.Close())
	})
	return err
}

// Append validates the events and appends them in one transaction. An event
// whose dedup key is already in the journal is skipped, also within the same
// batch. Append returns the events actually inserted, with Seq, ID and
// ObservedAt assigned, and OccurredAt defaulted to ObservedAt when unset.
//
// If ctx ends after the batch reached the writer, Append returns ctx.Err() but
// the batch may still commit. Retrying is safe, because duplicates are skipped.
func (j *Journal) Append(ctx context.Context, events ...event.Event) ([]event.Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	for _, e := range events {
		if err := e.Validate(); err != nil {
			return nil, err
		}
	}

	req := appendRequest{ctx: ctx, events: events, result: make(chan appendResult, 1)}
	select {
	case j.requests <- req:
	case <-j.quit:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case res := <-req.result:
		return res.inserted, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (j *Journal) writeLoop() {
	defer close(j.done)
	for {
		select {
		case <-j.quit:
			return
		case req := <-j.requests:
			req.result <- j.write(req)
		}
	}
}

func (j *Journal) write(req appendRequest) appendResult {
	if err := req.ctx.Err(); err != nil {
		return appendResult{err: err}
	}
	// Once started, a batch runs to its end even if the caller gives up, so a
	// cancelled caller never leaves half a batch behind.
	ctx := context.WithoutCancel(req.ctx)

	tx, err := j.writer.BeginTx(ctx, nil)
	if err != nil {
		return appendResult{err: fmt.Errorf("journal: begin: %w", err)}
	}
	defer tx.Rollback() // a no-op after Commit

	inserted := make([]event.Event, 0, len(req.events))
	for _, e := range req.events {
		e, ok, err := j.insert(ctx, tx, e)
		if err != nil {
			return appendResult{err: err}
		}
		if !ok {
			continue
		}
		if j.applier != nil {
			if err := j.applier.Apply(ctx, tx, e); err != nil {
				return appendResult{err: fmt.Errorf("journal: apply %s (seq %d): %w", e.Type, e.Seq, err)}
			}
		}
		inserted = append(inserted, e)
	}
	if err := tx.Commit(); err != nil {
		return appendResult{err: fmt.Errorf("journal: commit: %w", err)}
	}
	return appendResult{inserted: inserted}
}

// insert inserts e unless its dedup key is already present, and reports
// whether it did.
//
// The key is checked before inserting, instead of using INSERT ... ON CONFLICT
// DO NOTHING, because SQLite consumes an AUTOINCREMENT value even for a row the
// conflict clause drops, which would leave gaps in seq. The check is race-free:
// the batch runs in an IMMEDIATE transaction, which holds the write lock, also
// against writers in other processes.
func (j *Journal) insert(ctx context.Context, tx *sql.Tx, e event.Event) (event.Event, bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE dedup_key = ?)`, e.DedupKey).Scan(&exists); err != nil {
		return e, false, fmt.Errorf("journal: check %s: %w", e.DedupKey, err)
	}
	if exists {
		return e, false, nil
	}

	now := j.now().UTC()
	id, err := ulid.New(ulid.Timestamp(now), j.entropy)
	if err != nil {
		return e, false, fmt.Errorf("journal: new id: %w", err)
	}
	e.ID = id.String()
	e.ObservedAt = now
	if e.OccurredAt.IsZero() {
		e.OccurredAt = now
	}
	e.OccurredAt = e.OccurredAt.UTC()

	subject, err := json.Marshal(e.Subject)
	if err != nil {
		return e, false, fmt.Errorf("journal: encode subject: %w", err)
	}

	const insertEvent = `INSERT INTO events (
		id, dedup_key, type, schema_version, observed_at, occurred_at, subject,
		source, actor, agent, performed_by_action_id, causation_id, correlation_id, data
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	RETURNING seq`
	err = tx.QueryRowContext(ctx, insertEvent,
		e.ID, e.DedupKey, string(e.Type), e.SchemaVersion, e.ObservedAt.UnixNano(), e.OccurredAt.UnixNano(), string(subject),
		string(e.Source), e.Actor, string(e.Agent), e.PerformedByActionID, e.CausationID, e.CorrelationID, string(e.Data),
	).Scan(&e.Seq)
	if err != nil {
		return e, false, fmt.Errorf("journal: insert %s: %w", e.Type, err)
	}
	return e, true, nil
}

// Has reports whether an event with the dedup key is in the journal.
func (j *Journal) Has(ctx context.Context, dedupKey string) (bool, error) {
	var exists bool
	if err := j.reader.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE dedup_key = ?)`, dedupKey).Scan(&exists); err != nil {
		return false, fmt.Errorf("journal: has %s: %w", dedupKey, err)
	}
	return exists, nil
}

// Query selects events from the journal, in seq order.
type Query struct {
	AfterSeq int64  // only events with a greater seq
	Repo     string // "owner/name"; empty means any repository
	PR       int    // only with Repo; 0 means any pull request
	Limit    int    // 0 means no limit
}

// Read returns the events matching q, in seq order.
func (j *Journal) Read(ctx context.Context, q Query) ([]event.Event, error) {
	query := `SELECT seq, id, dedup_key, type, schema_version, observed_at, occurred_at, subject,
		source, actor, agent, performed_by_action_id, causation_id, correlation_id, data
		FROM events WHERE seq > ?`
	args := []any{q.AfterSeq}
	if q.Repo != "" {
		query += ` AND repo = ?`
		args = append(args, q.Repo)
		if q.PR != 0 {
			query += ` AND pr = ?`
			args = append(args, q.PR)
		}
	}
	query += ` ORDER BY seq`
	if q.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, q.Limit)
	}

	rows, err := j.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("journal: read: %w", err)
	}
	defer rows.Close()

	var events []event.Event
	for rows.Next() {
		var (
			e                      event.Event
			typ, source, agent     string
			observedAt, occurredAt int64
			subject, data          string
		)
		if err := rows.Scan(&e.Seq, &e.ID, &e.DedupKey, &typ, &e.SchemaVersion, &observedAt, &occurredAt, &subject,
			&source, &e.Actor, &agent, &e.PerformedByActionID, &e.CausationID, &e.CorrelationID, &data); err != nil {
			return nil, fmt.Errorf("journal: read: %w", err)
		}
		if err := json.Unmarshal([]byte(subject), &e.Subject); err != nil {
			return nil, fmt.Errorf("journal: read seq %d: decode subject: %w", e.Seq, err)
		}
		e.Type, e.Source, e.Agent = event.Type(typ), event.Source(source), event.Agent(agent)
		e.ObservedAt, e.OccurredAt = time.Unix(0, observedAt).UTC(), time.Unix(0, occurredAt).UTC()
		e.Data = json.RawMessage(data)
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("journal: read: %w", err)
	}
	return events, nil
}
