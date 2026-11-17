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

	requests  chan writeRequest
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

type writeRequest struct {
	ctx    context.Context
	batch  Batch
	update func(context.Context, *sql.Tx) error // instead of batch, for Update
	result chan writeResult                     // buffered, so the writer never blocks on an abandoned request
}

type writeResult struct {
	inserted []event.Event
	err      error
}

// Cursor is a value a producer keeps next to the journal, such as how far it
// has read a source. Cursors are not events: rebuilding derived state leaves
// them alone.
type Cursor struct {
	Key   string
	Value string
}

// Batch is what one Write commits atomically.
type Batch struct {
	Events []event.Event
	// Cursors are set in the same transaction, so a producer's position can
	// never disagree with the events it recorded.
	Cursors []Cursor
}

// Open opens the journal at path, creating the database and applying pending
// migrations as needed. The caller must Close it.
func Open(ctx context.Context, path string, opts ...Option) (*Journal, error) {
	j := &Journal{
		now:      time.Now,
		entropy:  ulid.Monotonic(rand.Reader, 0),
		requests: make(chan writeRequest),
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

// Append writes events: see Write.
func (j *Journal) Append(ctx context.Context, events ...event.Event) ([]event.Event, error) {
	return j.Write(ctx, Batch{Events: events})
}

// Write validates the batch and commits it in one transaction. An event whose
// dedup key is already in the journal is skipped, also within the same batch.
// Write returns the events actually inserted, with Seq, ID and ObservedAt
// assigned, and OccurredAt defaulted to ObservedAt when unset.
//
// If ctx ends after the batch reached the writer, Write returns ctx.Err() but
// the batch may still commit. Retrying is safe, because duplicates are skipped
// and cursors are simply set again.
func (j *Journal) Write(ctx context.Context, b Batch) ([]event.Event, error) {
	if len(b.Events) == 0 && len(b.Cursors) == 0 {
		return nil, nil
	}
	for _, e := range b.Events {
		if err := e.Validate(); err != nil {
			return nil, err
		}
	}
	for _, c := range b.Cursors {
		if c.Key == "" {
			return nil, errors.New("journal: cursor key is empty")
		}
	}

	res := j.send(ctx, writeRequest{ctx: ctx, batch: b, result: make(chan writeResult, 1)})
	return res.inserted, res.err
}

// Update runs fn in one IMMEDIATE transaction on the writer, for state derived
// from the log and kept next to it, such as the review tables. fn must not
// insert events or set cursors, and must not call Write, Append or Update: the
// writer is busy running fn, so they would wait for it forever.
//
// As with Write, once fn has started it runs to its end even if ctx ends, and
// Update then returns ctx.Err().
func (j *Journal) Update(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	return j.send(ctx, writeRequest{ctx: ctx, update: fn, result: make(chan writeResult, 1)}).err
}

// send hands req to the writer and waits for its result.
func (j *Journal) send(ctx context.Context, req writeRequest) writeResult {
	select {
	case j.requests <- req:
	case <-j.quit:
		return writeResult{err: ErrClosed}
	case <-ctx.Done():
		return writeResult{err: ctx.Err()}
	}
	select {
	case res := <-req.result:
		return res
	case <-ctx.Done():
		return writeResult{err: ctx.Err()}
	}
}

// View runs fn in one read-only transaction, so that all it reads is one
// snapshot of the database.
func (j *Journal) View(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	tx, err := j.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("journal: begin read: %w", err)
	}
	defer tx.Rollback()
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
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

func (j *Journal) write(req writeRequest) writeResult {
	if err := req.ctx.Err(); err != nil {
		return writeResult{err: err}
	}
	// Once started, a batch runs to its end even if the caller gives up, so a
	// cancelled caller never leaves half a batch behind.
	ctx := context.WithoutCancel(req.ctx)

	tx, err := j.writer.BeginTx(ctx, nil)
	if err != nil {
		return writeResult{err: fmt.Errorf("journal: begin: %w", err)}
	}
	defer tx.Rollback() // a no-op after Commit

	if req.update != nil {
		if err := req.update(ctx, tx); err != nil {
			return writeResult{err: err}
		}
		if err := tx.Commit(); err != nil {
			return writeResult{err: fmt.Errorf("journal: commit: %w", err)}
		}
		return writeResult{}
	}

	inserted := make([]event.Event, 0, len(req.batch.Events))
	for _, e := range req.batch.Events {
		e, ok, err := j.insert(ctx, tx, e)
		if err != nil {
			return writeResult{err: err}
		}
		if !ok {
			continue
		}
		if j.applier != nil {
			if err := j.applier.Apply(ctx, tx, e); err != nil {
				return writeResult{err: fmt.Errorf("journal: apply %s (seq %d): %w", e.Type, e.Seq, err)}
			}
		}
		inserted = append(inserted, e)
	}
	const setCursor = `INSERT INTO cursors (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`
	for _, c := range req.batch.Cursors {
		if _, err := tx.ExecContext(ctx, setCursor, c.Key, c.Value, j.now().UnixNano()); err != nil {
			return writeResult{err: fmt.Errorf("journal: set cursor %s: %w", c.Key, err)}
		}
	}
	if err := tx.Commit(); err != nil {
		return writeResult{err: fmt.Errorf("journal: commit: %w", err)}
	}
	return writeResult{inserted: inserted}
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

// Cursor returns the value of the cursor key, and whether it is set.
func (j *Journal) Cursor(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := j.reader.QueryRowContext(ctx, `SELECT value FROM cursors WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("journal: cursor %s: %w", key, err)
	}
	return value, true, nil
}

// Cursors returns every cursor whose key starts with prefix, ordered by key.
func (j *Journal) Cursors(ctx context.Context, prefix string) ([]Cursor, error) {
	rows, err := j.reader.QueryContext(ctx,
		`SELECT key, value FROM cursors WHERE substr(key, 1, length(?1)) = ?1 ORDER BY key`, prefix)
	if err != nil {
		return nil, fmt.Errorf("journal: cursors %s: %w", prefix, err)
	}
	defer rows.Close()
	var cursors []Cursor
	for rows.Next() {
		var c Cursor
		if err := rows.Scan(&c.Key, &c.Value); err != nil {
			return nil, fmt.Errorf("journal: cursors %s: %w", prefix, err)
		}
		cursors = append(cursors, c)
	}
	return cursors, rows.Err()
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
	// Types, when not empty, are the only types read; ExcludeTypes are
	// never read.
	Types, ExcludeTypes []event.Type
}

// Read returns the events matching q, in seq order.
func (j *Journal) Read(ctx context.Context, q Query) ([]event.Event, error) {
	return read(ctx, j.reader, q)
}

// ReadTx is Read inside a transaction of View or Update.
func ReadTx(ctx context.Context, tx *sql.Tx, q Query) ([]event.Event, error) {
	return read(ctx, tx, q)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func read(ctx context.Context, db querier, q Query) ([]event.Event, error) {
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
	typeList := func(types []event.Type) string {
		marks := make([]string, len(types))
		for i, t := range types {
			marks[i] = "?"
			args = append(args, string(t))
		}
		return "(" + strings.Join(marks, ", ") + ")"
	}
	if len(q.Types) > 0 {
		query += ` AND type IN ` + typeList(q.Types)
	}
	if len(q.ExcludeTypes) > 0 {
		query += ` AND type NOT IN ` + typeList(q.ExcludeTypes)
	}
	query += ` ORDER BY seq`
	if q.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, q.Limit)
	}

	rows, err := db.QueryContext(ctx, query, args...)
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
