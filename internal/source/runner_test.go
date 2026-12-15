package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// fakeSource is a source script that answers what the test last set, or
// fails while the test says so.
type fakeSource struct {
	t   *testing.T
	out string
}

func newRunner(t *testing.T) (*Runner, *fakeSource, *journal.Journal) {
	t.Helper()
	src, out := script(t, `echo poll >> "$OUT/polls"
if [ -f "$OUT/fail" ]; then echo "the server is down" >&2; exit 1; fi
cat "$OUT/answer"`)
	j := openJournal(t)
	clock := t0
	r := &Runner{Name: "alerts", Source: src, Journal: j, ItemsDir: filepath.Join(t.TempDir(), "items"),
		Now: func() time.Time { clock = clock.Add(time.Minute); return clock }}
	return r, &fakeSource{t: t, out: out}, j
}

func (f *fakeSource) answer(items ...string) {
	f.t.Helper()
	body := `{"complete":true,"cursor":"c","items":[` + strings.Join(items, ",") + `]}`
	if err := os.WriteFile(filepath.Join(f.out, "answer"), []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeSource) fail(on bool) {
	f.t.Helper()
	path := filepath.Join(f.out, "fail")
	if on {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	os.Remove(path)
}

func raw(key string) string {
	return `{"key":"` + key + `","occurred_at":"2026-12-07T09:00:00Z","data":{ "k": "` + key + `" }}`
}

func types(evs []event.Event) string {
	var s []string
	for _, e := range evs {
		s = append(s, strings.TrimPrefix(string(e.Type), "item."))
	}
	return strings.Join(s, " ")
}

func cursorOf(t *testing.T, j *journal.Journal) (Cursor, bool) {
	t.Helper()
	v, ok, err := j.Cursor(context.Background(), CursorKey("alerts"))
	if err != nil {
		t.Fatal(err)
	}
	var c Cursor
	if ok {
		if err := json.Unmarshal([]byte(v), &c); err != nil {
			t.Fatal(err)
		}
	}
	return c, ok
}

func itemEvents(t *testing.T, j *journal.Journal) []event.Event {
	t.Helper()
	evs, err := j.Read(context.Background(), journal.Query{Types: itemTypes})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestRunnerPoll(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"), raw("b"))
	res, err := r.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if types(res.Events) != "seen seen" || !res.Previous.IsZero() {
		t.Fatalf("events %s, previous %v", types(res.Events), res.Previous)
	}
	if got := itemEvents(t, j); types(got) != "seen seen" {
		t.Errorf("journal holds %s", types(got))
	}
	c, ok := cursorOf(t, j)
	if !ok || c.Cursor != "c" || !c.PolledAt.Equal(res.PolledAt) {
		t.Errorf("cursor %+v %v, want polled at %v", c, ok, res.PolledAt)
	}
	// The data, compacted, under its hash, and named by the event.
	var p event.Item
	json.Unmarshal(res.Events[0].Data, &p)
	sum := sha256.Sum256([]byte(`{"k":"a"}`))
	if p.DataSHA != hex.EncodeToString(sum[:]) {
		t.Errorf("data sha %s", p.DataSHA)
	}
	if got := read(t, filepath.Join(r.ItemsDir, p.DataSHA+".json")); got != `{"k":"a"}` {
		t.Errorf("data file %q", got)
	}

	// The same answer: no events, but the cursor moves.
	res2, err := r.Poll(ctx)
	if err != nil || len(res2.Events) != 0 || !res2.Previous.Equal(res.PolledAt) {
		t.Fatalf("second poll: %s, previous %v, %v", types(res2.Events), res2.Previous, err)
	}
	if c, _ := cursorOf(t, j); !c.PolledAt.Equal(res2.PolledAt) {
		t.Errorf("cursor polled at %v, want %v", c.PolledAt, res2.PolledAt)
	}
	// b missed twice: gone, and Gone says so only then.
	src.answer(raw("a"))
	if res, _ := r.Poll(ctx); len(res.Events) != 0 {
		t.Errorf("one miss wrote %s", types(res.Events))
	}
	if r.Gone("b") || r.Gone("a") {
		t.Errorf("gone after one miss: a %v, b %v", r.Gone("a"), r.Gone("b"))
	}
	if res, _ := r.Poll(ctx); types(res.Events) != "gone" {
		t.Errorf("two misses wrote %q", types(res.Events))
	}
	if !r.Gone("b") || r.Gone("a") {
		t.Errorf("gone after two misses: a %v, b %v", r.Gone("a"), r.Gone("b"))
	}
	items, at, ok := r.Latest()
	if !ok || len(items) != 1 || items[0].Key != "a" || string(items[0].Data) != `{"k":"a"}` || at.IsZero() {
		t.Errorf("latest %+v %v %v", items, at, ok)
	}
}

// TestRunnerFailures: a failed poll writes nothing (no events, no cursor, no
// miss); the FailingAfter-th in a row adds one note, which the next answer
// dismisses.
func TestRunnerFailures(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	if _, err := r.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	before, _ := cursorOf(t, j)
	src.answer() // a is missing, but the polls fail
	src.fail(true)
	for i := 1; i <= FailingAfter+2; i++ {
		_, err := r.Poll(ctx)
		if err == nil || !strings.Contains(err.Error(), "source alerts: the source failed: exit status 1: the server is down") {
			t.Fatalf("poll %d: %v", i, err)
		}
		open, _ := inbox.Load(ctx, j, false)
		want := 0
		if i >= FailingAfter {
			want = 1
		}
		if len(open) != want {
			t.Fatalf("after %d failures: %d notes, want %d", i, len(open), want)
		}
		if want == 1 && (open[0].Kind != inbox.KindSourcesFailing || !strings.Contains(open[0].Title, "source alerts is failing") ||
			!strings.Contains(open[0].Body, "the server is down")) {
			t.Errorf("note %+v", open[0])
		}
	}
	if c, _ := cursorOf(t, j); c != before {
		t.Errorf("a failed poll moved the cursor: %+v", c)
	}
	if got := itemEvents(t, j); len(got) != 1 {
		t.Errorf("journal holds %s", types(got))
	}
	// Recovery: the note goes; the failures counted no miss, so a is
	// missed once now and gone only at the next poll.
	src.fail(false)
	if res, err := r.Poll(ctx); err != nil || len(res.Events) != 0 {
		t.Fatalf("recovery: %s, %v", types(res.Events), err)
	}
	if open, _ := inbox.Load(ctx, j, false); len(open) != 0 {
		t.Errorf("the note is still open: %+v", open)
	}
	if res, _ := r.Poll(ctx); types(res.Events) != "gone" {
		t.Errorf("got %q, want gone", types(res.Events))
	}
	// A new run of failures is a new note.
	src.fail(true)
	for range FailingAfter {
		r.Poll(ctx)
	}
	if all, _ := inbox.Load(ctx, j, true); len(all) != 2 {
		t.Errorf("%d notes in all, want 2", len(all))
	}
}

// TestRunnerFailuresWhileAsleep: failures far apart, as a laptop asleep
// polls in its short wakes, never add up to a note; the same failures close
// together do.
func TestRunnerFailuresWhileAsleep(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	src.fail(true)
	clock := t0
	step := 20 * time.Minute
	r.Now = func() time.Time { return clock }
	for i := 1; i <= 3*FailingAfter; i++ {
		clock = clock.Add(step)
		if _, err := r.Poll(ctx); err == nil {
			t.Fatalf("poll %d: no error", i)
		}
	}
	if open, _ := inbox.Load(ctx, j, false); len(open) != 0 {
		t.Fatalf("asleep: %d notes, want none", len(open))
	}
	step = Backoff(FailingAfter)
	for range FailingAfter {
		clock = clock.Add(step)
		r.Poll(ctx)
	}
	if open, _ := inbox.Load(ctx, j, false); len(open) != 1 {
		t.Fatalf("awake: %d notes, want 1", len(open))
	}
}

// TestRunnerShutdown: a poll that ctx ends is no failure.
func TestRunnerShutdown(t *testing.T) {
	r, src, _ := newRunner(t)
	src.answer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Poll(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v", err)
	}
	if r.fails != 0 {
		t.Errorf("fails %d", r.fails)
	}
}

// TestRunnerCollision: when an item event is already in the journal, the
// state is read again from it, and the next poll goes on from there.
func TestRunnerCollision(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	if _, err := r.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// Someone else writes a's gone.
	other := NewState("alerts")
	c, _ := other.Changes(answer(item("a", "")), t0)
	other.Commit(c)
	c, _ = other.Changes(answer(), t0)
	other.Commit(c)
	c, _ = other.Changes(answer(), t0)
	if _, err := j.Append(ctx, c.Events...); err != nil || types(c.Events) != "gone" {
		t.Fatal(err, types(c.Events))
	}
	src.answer()
	r.Poll(ctx)
	if _, err := r.Poll(ctx); err == nil || !strings.Contains(err.Error(), "already in the journal") {
		t.Fatalf("err %v", err)
	}
	src.answer(raw("a"))
	res, err := r.Poll(ctx)
	if err != nil || types(res.Events) != "seen" {
		t.Fatalf("%s, %v", types(res.Events), err)
	}
	var p event.Item
	json.Unmarshal(res.Events[0].Data, &p)
	if p.N != 3 {
		t.Errorf("n %d, want 3", p.N)
	}
}

// TestRunnerWriteError: when the write fails, the state is read again, so
// the events are written by the next poll.
func TestRunnerWriteError(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	r.Decide = func(context.Context, Result) (journal.Batch, error) {
		return journal.Batch{Events: []event.Event{{Type: "broken"}}}, nil // fails validation: nothing is written
	}
	if _, err := r.Poll(ctx); err == nil || !strings.Contains(err.Error(), "record the poll") {
		t.Fatalf("err %v", err)
	}
	if r.state != nil {
		t.Error("the state was kept")
	}
	r.Decide = nil
	if res, err := r.Poll(ctx); err != nil || types(res.Events) != "seen" {
		t.Fatalf("%s, %v", types(res.Events), err)
	}
	if got := itemEvents(t, j); types(got) != "seen" {
		t.Errorf("journal %s", types(got))
	}
}

// TestRunnerPanic: a panic in a poll is a failed poll, not a crash, and the
// state is read again.
func TestRunnerPanic(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	r.Decide = func(context.Context, Result) (journal.Batch, error) { panic("a bug") }
	if _, err := r.Poll(ctx); err == nil || !strings.Contains(err.Error(), "panic: a bug") {
		t.Fatalf("err %v", err)
	}
	if r.fails != 1 || r.state != nil {
		t.Errorf("fails %d, state kept: %v", r.fails, r.state != nil)
	}
	r.Decide = nil
	if res, err := r.Poll(ctx); err != nil || types(res.Events) != "seen" {
		t.Fatalf("%s, %v", types(res.Events), err)
	}
	if got := itemEvents(t, j); types(got) != "seen" {
		t.Errorf("journal %s", types(got))
	}
}

// TestRunnerDecide: Decide's events and cursors go into the poll's batch,
// Recorded hears what was inserted, and Result.N numbers every answered item.
func TestRunnerDecide(t *testing.T) {
	ctx := context.Background()
	r, src, j := newRunner(t)
	src.answer(raw("a"))
	var saw Result
	var recorded []event.Event
	r.Decide = func(_ context.Context, res Result) (journal.Batch, error) {
		saw = res
		e, _, err := inbox.NewEvent(inbox.Notification{Title: "decided", Key: "decided"}, inbox.Engine, res.PolledAt)
		return journal.Batch{Events: []event.Event{e}, Cursors: []journal.Cursor{{Key: "decider", Value: "1"}}}, err
	}
	r.Recorded = func(inserted []event.Event) { recorded = inserted }
	res, err := r.Poll(ctx)
	if err != nil || types(res.Events) != "seen" || types(saw.Events) != "seen" || res.N["a"] != 1 {
		t.Fatalf("%s %s %v %v", types(res.Events), types(saw.Events), res.N, err)
	}
	all, _ := j.Read(ctx, journal.Query{})
	if len(all) != 2 || all[1].Type != event.TypeNotificationCreated {
		t.Errorf("journal %+v", all)
	}
	if v, ok, _ := j.Cursor(ctx, "decider"); !ok || v != "1" {
		t.Errorf("Decide's cursor = %q, %v", v, ok)
	}
	if len(recorded) != 2 {
		t.Errorf("recorded %d events, want 2", len(recorded))
	}
	// The same decision again: the journal drops it, and Recorded hears so.
	src.answer(raw("a"), raw("b"))
	res, err = r.Poll(ctx)
	if err != nil || types(recorded) != "seen" || res.N["a"] != 1 || res.N["b"] != 1 {
		t.Errorf("recorded %s, N %v, %v", types(recorded), res.N, err)
	}
}

func TestRun(t *testing.T) {
	r, src, _ := newRunner(t)
	src.answer(raw("a"))
	r.Source.Every = 0
	ctx, cancel := context.WithCancel(context.Background())
	var polls atomic.Int32
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(src.out, "polls"))
		if polls.Store(int32(strings.Count(string(b), "poll"))); polls.Load() >= 3 {
			break
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}
	if polls.Load() < 3 {
		t.Errorf("%d polls", polls.Load())
	}
}

func TestBackoff(t *testing.T) {
	for fails, want := range map[int]time.Duration{0: 0, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		4: 30 * time.Second, 5: 30 * time.Second, 100: 30 * time.Second} {
		if got := Backoff(fails); got != want {
			t.Errorf("Backoff(%d) = %s, want %s", fails, got, want)
		}
	}
}

// TestRunOutsideHours: outside its days and hours a source is not polled.
func TestRunOutsideHours(t *testing.T) {
	var asked atomic.Int32
	sunday := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	r := &Runner{Name: "asks", Journal: openJournal(t), ItemsDir: t.TempDir(), Now: func() time.Time { return sunday },
		Source: config.Source{Every: 0, Days: "mon-fri"},
		Ask: func(context.Context, config.Source, Request) (Answer, string, error) {
			asked.Add(1)
			return Answer{Complete: true}, "", nil
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r.Run(ctx)
	if asked.Load() != 0 {
		t.Errorf("asked %d times on a Sunday", asked.Load())
	}
	monday := sunday.Add(24 * time.Hour)
	r.Now = func() time.Time { return monday }
	if _, err := r.Poll(context.Background()); err != nil || asked.Load() != 1 {
		t.Errorf("Poll through Ask = %v, %d asks; want the runner's Ask used", err, asked.Load())
	}
}

// TestRetry: a session source never retries sooner than its Every, and its
// awake gap allows for that.
func TestRetry(t *testing.T) {
	r := &Runner{Source: config.Source{Every: config.Span(3 * time.Minute), Timeout: config.Span(2 * time.Minute)}}
	r.fails = 1
	if got := r.retry(); got != Backoff(1) {
		t.Errorf("exec retry = %s", got)
	}
	r.Source.Session = &config.SourceSession{}
	if got := r.retry(); got != 3*time.Minute {
		t.Errorf("session retry = %s, want every", got)
	}
	if got := r.awakeGap(); got != 7*time.Minute {
		t.Errorf("session awake gap = %s, want every + timeout + 2m", got)
	}
}
