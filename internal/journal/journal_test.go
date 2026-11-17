package journal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
)

func openTest(t *testing.T, path string, opts ...Option) *Journal {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "vidan.db")
	}
	j, err := Open(context.Background(), path, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func testEvent(key string) event.Event {
	return event.Event{
		DedupKey:      key,
		Type:          "test.happened",
		SchemaVersion: 1,
		Subject:       event.Subject{Repo: "acme/api", PR: 7},
		Source:        event.SourceGitHub,
		Actor:         "octocat",
		Agent:         event.AgentHuman,
		Data:          json.RawMessage(`{"n":1}`),
	}
}

// countingApplier records the dedup keys it was asked to apply.
type countingApplier struct {
	calls atomic.Int64
	mu    sync.Mutex
	keys  []string
	fail  string // dedup key whose Apply fails
}

func (a *countingApplier) Apply(_ context.Context, _ *sql.Tx, ev event.Event) error {
	if ev.DedupKey == a.fail {
		return errors.New("apply failed")
	}
	a.calls.Add(1)
	a.mu.Lock()
	a.keys = append(a.keys, ev.DedupKey)
	a.mu.Unlock()
	return nil
}

func readAll(t *testing.T, j *Journal) []event.Event {
	t.Helper()
	evs, err := j.Read(context.Background(), Query{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return evs
}

func TestAppendAssignsSeqIDAndTimes(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	j := openTest(t, "", WithClock(func() time.Time { return now }))

	occurred := time.Date(2026, 11, 7, 11, 59, 30, 0, time.FixedZone("CET", 3600))
	withTime := testEvent("a")
	withTime.OccurredAt = occurred

	got, err := j.Append(context.Background(), withTime, testEvent("b"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("inserted %d events, want 2", len(got))
	}
	if got[0].Seq != 1 || got[1].Seq != 2 {
		t.Errorf("seqs = %d, %d, want 1, 2", got[0].Seq, got[1].Seq)
	}
	if got[0].ID == "" || got[0].ID >= got[1].ID {
		t.Errorf("ids %q, %q are not increasing", got[0].ID, got[1].ID)
	}
	if !got[0].ObservedAt.Equal(now) {
		t.Errorf("observed_at = %v, want %v", got[0].ObservedAt, now)
	}
	if !got[0].OccurredAt.Equal(occurred) {
		t.Errorf("occurred_at = %v, want %v", got[0].OccurredAt, occurred)
	}
	if !got[1].OccurredAt.Equal(now) {
		t.Errorf("unset occurred_at = %v, want it defaulted to %v", got[1].OccurredAt, now)
	}
}

func TestDuplicatesAreSkippedAndNotApplied(t *testing.T) {
	applier := &countingApplier{}
	j := openTest(t, "", WithApplier(applier))
	ctx := context.Background()

	if _, err := j.Append(ctx, testEvent("a")); err != nil {
		t.Fatal(err)
	}
	// Again in a later batch, and twice within one batch.
	got, err := j.Append(ctx, testEvent("a"), testEvent("b"), testEvent("b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].DedupKey != "b" {
		t.Fatalf("inserted %+v, want only b", got)
	}
	if n := applier.calls.Load(); n != 2 {
		t.Errorf("Apply called %d times, want 2", n)
	}
	if n := len(readAll(t, j)); n != 2 {
		t.Errorf("journal has %d events, want 2", n)
	}
}

func TestApplyErrorRollsBackTheBatch(t *testing.T) {
	applier := &countingApplier{fail: "c"}
	j := openTest(t, "", WithApplier(applier))

	_, err := j.Append(context.Background(), testEvent("a"), testEvent("b"), testEvent("c"))
	if err == nil {
		t.Fatal("Append succeeded, want the Apply error")
	}
	if n := len(readAll(t, j)); n != 0 {
		t.Errorf("journal has %d events after a failed batch, want 0", n)
	}

	// The writer is still usable, and the rolled-back keys are free again.
	if _, err := j.Append(context.Background(), testEvent("a")); err != nil {
		t.Fatalf("Append after a failed batch: %v", err)
	}
	if n := len(readAll(t, j)); n != 1 {
		t.Errorf("journal has %d events, want 1", n)
	}
}

func TestInvalidEventIsRejectedBeforeWriting(t *testing.T) {
	j := openTest(t, "")
	bad := testEvent("bad")
	bad.Data = json.RawMessage(`{`)
	if _, err := j.Append(context.Background(), testEvent("good"), bad); err == nil {
		t.Fatal("Append accepted invalid JSON data")
	}
	if n := len(readAll(t, j)); n != 0 {
		t.Errorf("journal has %d events, want 0", n)
	}
}

func TestConcurrentAppends(t *testing.T) {
	applier := &countingApplier{}
	j := openTest(t, "", WithApplier(applier))

	const goroutines, perGoroutine, distinct = 8, 50, 100
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range perGoroutine {
				key := fmt.Sprintf("k%d", (g*perGoroutine+i)%distinct)
				if _, err := j.Append(context.Background(), testEvent(key)); err != nil {
					t.Errorf("Append: %v", err)
				}
			}
		})
	}
	wg.Wait()

	evs := readAll(t, j)
	if len(evs) != distinct {
		t.Fatalf("journal has %d events, want %d", len(evs), distinct)
	}
	if n := applier.calls.Load(); n != distinct {
		t.Errorf("Apply called %d times, want %d", n, distinct)
	}
	ids := make(map[string]bool)
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d, want %d", i, e.Seq, i+1)
		}
		if ids[e.ID] {
			t.Fatalf("duplicate id %s", e.ID)
		}
		ids[e.ID] = true
	}
}

func TestRoundTrip(t *testing.T) {
	j := openTest(t, "")
	in := event.Event{
		DedupKey:      event.NodeKey("PRR_kwDO"),
		Type:          "some.type_no_code_knows_yet",
		SchemaVersion: 3,
		OccurredAt:    time.Date(2026, 11, 7, 10, 0, 0, 123456789, time.UTC),
		Subject: event.Subject{
			Repo: "acme/api", PR: 42, RevisionID: "rev", RunID: "run",
			CheckID: "check", FindingID: "finding", ActionID: "action",
		},
		Source:              event.TriggerSource("cli"),
		Actor:               "vidan",
		Agent:               event.AgentVidan,
		PerformedByActionID: "action-1",
		CausationID:         "cause",
		CorrelationID:       "corr",
		Data:                json.RawMessage(`{"nested":{"list":[1,"two",null]},"unicode":"čćž"}`),
	}
	inserted, err := j.Append(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}

	out := readAll(t, j)
	if len(out) != 1 {
		t.Fatalf("read %d events, want 1", len(out))
	}
	got, want := out[0], inserted[0]
	if !got.ObservedAt.Equal(want.ObservedAt) || !got.OccurredAt.Equal(want.OccurredAt) {
		t.Errorf("times: got %v / %v, want %v / %v", got.ObservedAt, got.OccurredAt, want.ObservedAt, want.OccurredAt)
	}
	got.ObservedAt, got.OccurredAt = want.ObservedAt, want.OccurredAt
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("round trip changed the event:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

func TestReadQuery(t *testing.T) {
	j := openTest(t, "")
	ctx := context.Background()
	mk := func(key, repo string, pr int) event.Event {
		e := testEvent(key)
		e.Subject = event.Subject{Repo: repo, PR: pr}
		return e
	}
	other := mk("4", "acme/api", 7)
	other.Type = "test.other"
	if _, err := j.Append(ctx,
		mk("1", "acme/api", 7), mk("2", "acme/api", 8), mk("3", "acme/web", 7),
		other, mk("5", "", 0),
	); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		q    Query
		want []string
	}{
		{"all", Query{}, []string{"1", "2", "3", "4", "5"}},
		{"after", Query{AfterSeq: 3}, []string{"4", "5"}},
		{"repo", Query{Repo: "acme/api"}, []string{"1", "2", "4"}},
		{"pr", Query{Repo: "acme/api", PR: 7}, []string{"1", "4"}},
		{"limit", Query{Limit: 2}, []string{"1", "2"}},
		{"after and pr", Query{AfterSeq: 1, Repo: "acme/api", PR: 7}, []string{"4"}},
		{"types", Query{Types: []event.Type{"test.other", "test.none"}}, []string{"4"}},
		{"exclude types", Query{ExcludeTypes: []event.Type{"test.other"}}, []string{"1", "2", "3", "5"}},
		{"types and pr", Query{Repo: "acme/api", PR: 7, Types: []event.Type{"test.happened"}}, []string{"1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evs, err := j.Read(ctx, tt.q)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, e := range evs {
				keys = append(keys, e.DedupKey)
			}
			if fmt.Sprint(keys) != fmt.Sprint(tt.want) {
				t.Errorf("got %v, want %v", keys, tt.want)
			}
		})
	}
}

func TestReopenKeepsEventsAndMigratesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir with space", "vidan.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	first, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Append(context.Background(), testEvent("a")); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	j := openTest(t, path)
	if n := len(readAll(t, j)); n != 1 {
		t.Errorf("reopened journal has %d events, want 1", n)
	}
	var migrations int
	if err := j.reader.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&migrations); err != nil {
		t.Fatal(err)
	}
	files, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if migrations != len(files) {
		t.Errorf("schema_migrations has %d rows, want one per migration (%d)", migrations, len(files))
	}
	// A seq is never reused: the next event continues after the last one.
	got, err := j.Append(context.Background(), testEvent("b"))
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Seq != 2 {
		t.Errorf("seq after reopen = %d, want 2", got[0].Seq)
	}
}

func TestConnectionSettings(t *testing.T) {
	j := openTest(t, "")
	var mode string
	if err := j.reader.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	if _, err := j.reader.Exec(`CREATE TABLE should_fail (x INTEGER)`); err == nil {
		t.Error("the reader could write")
	}
}

func TestAppendAfterClose(t *testing.T) {
	j := openTest(t, "")
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Append(context.Background(), testEvent("a")); !errors.Is(err, ErrClosed) {
		t.Errorf("Append after Close = %v, want ErrClosed", err)
	}
	if err := j.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestAppendWithCancelledContext(t *testing.T) {
	j := openTest(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := j.Append(ctx, testEvent("a")); !errors.Is(err, context.Canceled) {
		t.Errorf("Append = %v, want context.Canceled", err)
	}
	if n := len(readAll(t, j)); n != 0 {
		t.Errorf("journal has %d events, want 0", n)
	}
}

// blockingApplier holds the first Apply until release is closed.
type blockingApplier struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (a *blockingApplier) Apply(context.Context, *sql.Tx, event.Event) error {
	a.once.Do(func() { close(a.started) })
	<-a.release
	return nil
}

func TestCloseWaitsForTheBatchInFlight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vidan.db")
	applier := &blockingApplier{started: make(chan struct{}), release: make(chan struct{})}
	j, err := Open(context.Background(), path, WithApplier(applier))
	if err != nil {
		t.Fatal(err)
	}

	appended := make(chan error, 1)
	go func() {
		_, err := j.Append(context.Background(), testEvent("a"))
		appended <- err
	}()
	<-applier.started

	closed := make(chan error, 1)
	go func() { closed <- j.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a batch was in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(applier.release)
	if err := <-appended; err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := len(readAll(t, openTest(t, path))); n != 1 {
		t.Errorf("journal has %d events after Close, want the in-flight one", n)
	}
}

func TestOpenDoesNotNeedTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vidan.db")
	openTest(t, path) // creates and migrates the database

	// Another process holds the write lock, as a running daemon may.
	other, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`)

	// Waiting for the lock would take busy_timeout (5 s).
	start := time.Now()
	j := openTest(t, path)
	if _, err := j.Read(context.Background(), Query{}); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Open and Read took %v while another writer held the lock", elapsed)
	}
}

func TestHas(t *testing.T) {
	j := openTest(t, "")
	ctx := context.Background()
	if _, err := j.Append(ctx, testEvent("a")); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{"a": true, "b": false} {
		got, err := j.Has(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Has(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestWriteSetsCursorsWithEvents(t *testing.T) {
	j := openTest(t, "")
	ctx := context.Background()

	if _, err := j.Write(ctx, Batch{Events: []event.Event{testEvent("a")}, Cursors: []Cursor{{Key: "src/x", Value: "1"}}}); err != nil {
		t.Fatal(err)
	}
	// A batch with only cursors, overwriting one and adding another.
	if _, err := j.Write(ctx, Batch{Cursors: []Cursor{{Key: "src/x", Value: "2"}, {Key: "src/y", Value: "3"}, {Key: "other", Value: "4"}}}); err != nil {
		t.Fatal(err)
	}

	if v, ok, err := j.Cursor(ctx, "src/x"); err != nil || !ok || v != "2" {
		t.Errorf("Cursor(src/x) = %q, %v, %v; want 2", v, ok, err)
	}
	if _, ok, err := j.Cursor(ctx, "missing"); err != nil || ok {
		t.Errorf("Cursor(missing) = %v, %v; want not set", ok, err)
	}
	got, err := j.Cursors(ctx, "src/")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[{src/x 2} {src/y 3}]" {
		t.Errorf("Cursors(src/) = %v", got)
	}
	if n := len(readAll(t, j)); n != 1 {
		t.Errorf("journal has %d events, want 1", n)
	}
}

func TestFailedBatchSetsNoCursor(t *testing.T) {
	j := openTest(t, "", WithApplier(&countingApplier{fail: "a"}))
	ctx := context.Background()
	if _, err := j.Write(ctx, Batch{Events: []event.Event{testEvent("a")}, Cursors: []Cursor{{Key: "k", Value: "v"}}}); err == nil {
		t.Fatal("Write succeeded, want the Apply error")
	}
	if _, ok, _ := j.Cursor(ctx, "k"); ok {
		t.Error("the cursor of a failed batch was set")
	}
	if _, err := j.Write(ctx, Batch{Cursors: []Cursor{{Key: "", Value: "v"}}}); err == nil {
		t.Error("Write accepted an empty cursor key")
	}
}

func TestUpdateAndView(t *testing.T) {
	j := openTest(t, "")
	ctx := context.Background()
	if _, err := j.Append(ctx, testEvent("a"), testEvent("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := j.writer.Exec(`CREATE TABLE derived (n INTEGER) STRICT`); err != nil {
		t.Fatal(err)
	}
	// Update sees the events in its transaction and commits what it writes.
	err := j.Update(ctx, func(ctx context.Context, tx *sql.Tx) error {
		evs, err := ReadTx(ctx, tx, Query{AfterSeq: 1})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO derived (n) VALUES (?)`, len(evs))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	// An error rolls everything back.
	failed := errors.New("failed")
	err = j.Update(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO derived (n) VALUES (99)`); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Errorf("Update = %v, want the fn's error", err)
	}
	var got []int
	err = j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT n FROM derived`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				return err
			}
			got = append(got, n)
		}
		return rows.Err()
	})
	if err != nil || fmt.Sprint(got) != "[1]" {
		t.Errorf("derived = %v, %v; want [1]", got, err)
	}
	// View is read-only.
	err = j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO derived (n) VALUES (2)`)
		return err
	})
	if err == nil {
		t.Error("View wrote")
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if err := j.Update(ctx, func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Errorf("Update after Close = %v, want ErrClosed", err)
	}
}
