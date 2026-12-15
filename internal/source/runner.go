package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// FailingAfter is how many polls in a row must fail before vidan adds a
// sources.failing notification. It is dismissed when the source answers.
const FailingAfter = 5

// Backoff after a failed poll: the first retry after minBackoff, each next
// one after twice as long, at most maxBackoff.
const (
	minBackoff = 5 * time.Second
	maxBackoff = 30 * time.Second
)

// Backoff is how long to wait after the fails-th failed poll in a row.
func Backoff(fails int) time.Duration {
	if fails <= 0 {
		return 0
	}
	d := minBackoff
	for i := 1; i < fails && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// CursorKey is the journal cursor of the source name: what it answered as
// its cursor, and when it last answered.
func CursorKey(name string) string { return "source:" + name }

// Cursor is the value of a source's journal cursor, set on every successful
// poll.
type Cursor struct {
	Cursor   string    `json:"cursor,omitempty"`
	PolledAt time.Time `json:"polled_at"`
}

// Result is what a successful poll recorded.
type Result struct {
	Answer   Answer
	PolledAt time.Time
	// Previous is when the source last answered before this poll; zero
	// for the first poll ever. A pipeline tells a gap in polling by it.
	Previous time.Time
	// Events are the item events of the poll.
	Events []event.Event
	// N is the number of each answered item's last event, counting Events.
	N      map[string]int
	Stderr string
}

// Runner polls one source and records its items. Poll and Run are not safe
// for concurrent use; Latest is.
type Runner struct {
	Name    string
	Source  config.Source
	Journal *journal.Journal
	// ItemsDir keeps the items' data, one file per SHA-256 (<sha>.json).
	ItemsDir string
	Log      *slog.Logger
	// Now replaces time.Now, for tests.
	Now func() time.Time
	// Ask answers a poll; nil runs the source's command (package Ask). A
	// session source's is set by the daemon, which runs sessions.
	Ask func(ctx context.Context, src config.Source, req Request) (Answer, string, error)
	// Decide, when set, adds events and cursors to the batch of a successful
	// poll, such as a pipeline's decisions on the items the poll records.
	// r.Events are the item events about to be written with them. An error
	// fails the poll: nothing is written.
	Decide func(ctx context.Context, r Result) (journal.Batch, error)
	// Recorded, when set, is told which events the poll's batch inserted,
	// once it is written: the journal drops an event whose dedup key it
	// holds, silently.
	Recorded func(inserted []event.Event)

	state     *State // nil until loaded, and again after a write went wrong
	fails     int
	firstFail time.Time
	lastFail  time.Time
	noteID    string
	problems  string // the last answer's problems, logged when they change

	mu         sync.Mutex
	latest     []Item
	latestAt   time.Time
	latestSeen bool
	// latestPresent are the keys of the items present after the last poll
	// (State.PresentKeys): what it reported, dropped although there, or missed
	// too few times to be gone.
	latestPresent map[string]bool
}

// Run polls the source every Source.Every until ctx ends; after a failed
// poll, it waits Backoff instead.
//
// Outside the source's Days and Hours it does not poll: it looks again every
// Every, on the wall clock, since a timer stops while the machine sleeps.
func (r *Runner) Run(ctx context.Context) {
	for {
		start := time.Now()
		var err error
		if r.Source.Polls(r.now()) {
			_, err = r.Poll(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		wait := time.Duration(r.Source.Every) - time.Since(start)
		if err != nil {
			wait = r.retry()
		}
		t := time.NewTimer(max(wait, 0))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Poll polls the source once and records what changed, with the source's
// cursor, in one journal batch. A failed poll writes nothing, but for one
// found only after the batch committed: an item event another writer had
// recorded first, whose batch keeps the rest (the cursor, the other events,
// Decide's). The FailingAfter-th failure in a row adds a notification. When
// ctx ends, Poll returns ctx's error and counts no failure.
func (r *Runner) Poll(ctx context.Context) (res Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			r.state = nil
			err = fmt.Errorf("source %s: panic: %v", r.Name, p)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			r.failed(ctx, err, res.Stderr)
		} else {
			r.recovered(ctx)
		}
	}()

	prev, err := r.cursor(ctx)
	if err != nil {
		return Result{}, err
	}
	res.PolledAt, res.Previous = r.now().UTC(), prev.PolledAt
	req := Request{Op: "poll", Protocol: Protocol, Cursor: prev.Cursor, Now: res.PolledAt}
	ask := r.Ask
	if ask == nil {
		ask = Ask
	}
	res.Answer, res.Stderr, err = ask(ctx, r.Source, req)
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, fmt.Errorf("source %s: %w", r.Name, err)
	}
	r.logProblems(res.Answer)

	if r.state == nil {
		if r.state, err = Load(ctx, r.Journal, r.Name); err != nil {
			return res, err
		}
	}
	changes, err := r.state.Changes(res.Answer, res.PolledAt)
	if err != nil {
		return res, err
	}
	res.Events, res.N = changes.Events, changes.N
	if err := r.saveData(changes.Data); err != nil {
		return res, err
	}
	value, err := json.Marshal(Cursor{Cursor: res.Answer.Cursor, PolledAt: res.PolledAt})
	if err != nil {
		return res, err
	}
	batch := journal.Batch{Events: slices.Clone(changes.Events), Cursors: []journal.Cursor{{Key: CursorKey(r.Name), Value: string(value)}}}
	if r.Decide != nil {
		more, err := r.Decide(ctx, res)
		if err != nil {
			return res, err
		}
		batch.Events = append(batch.Events, more.Events...)
		batch.Cursors = append(batch.Cursors, more.Cursors...)
	}

	// Once the poll is done, it is recorded even if ctx ends meanwhile, so
	// that the state in memory matches the journal.
	inserted, err := r.Journal.Write(context.WithoutCancel(ctx), batch)
	if err != nil {
		r.state = nil // the batch may have committed: read the journal again
		return res, fmt.Errorf("source %s: record the poll: %w", r.Name, err)
	}
	if r.Recorded != nil {
		r.Recorded(inserted)
	}
	if missing := notInserted(changes.Events, inserted); missing != "" {
		// Another writer recorded this item's event: the state is behind.
		r.state = nil
		return res, fmt.Errorf("source %s: the item event %s was already in the journal; the source's state is read again", r.Name, missing)
	}
	if err := r.state.Commit(changes); err != nil {
		r.state = nil
		return res, err
	}

	present := r.state.PresentKeys()
	r.mu.Lock()
	r.latest, r.latestAt, r.latestSeen, r.latestPresent = res.Answer.Items, res.PolledAt, true, present
	r.mu.Unlock()
	if len(changes.Events) > 0 {
		var seen, changed, gone int
		for _, e := range changes.Events {
			switch e.Type {
			case event.TypeItemSeen:
				seen++
			case event.TypeItemChanged:
				changed++
			case event.TypeItemGone:
				gone++
			}
		}
		r.log().Info("source polled", "source", r.Name, "items", len(res.Answer.Items), "present", r.state.Present(),
			"seen", seen, "changed", changed, "gone", gone)
	}
	return res, nil
}

// Gone reports whether the item key is gone after the last successful
// poll, as its item.gone says: one the poll could not read, or missed too
// few times, is not. Before the first poll nothing is gone.
func (r *Runner) Gone(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latestSeen && !r.latestPresent[key]
}

// Latest returns the items of the last successful poll, with their data,
// and when it was; ok is false before the first.
func (r *Runner) Latest() (items []Item, at time.Time, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.latest), r.latestAt, r.latestSeen
}

// cursor reads the source's journal cursor; zero when it was never polled.
func (r *Runner) cursor(ctx context.Context) (Cursor, error) {
	raw, ok, err := r.Journal.Cursor(ctx, CursorKey(r.Name))
	if err != nil || !ok {
		return Cursor{}, err
	}
	var c Cursor
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Cursor{}, fmt.Errorf("source %s: read its cursor: %w", r.Name, err)
	}
	return c, nil
}

// saveData writes each item's data to ItemsDir/<sha>.json, unless a file of
// that name is there: the name is the content's hash.
func (r *Runner) saveData(data map[string][]byte) error {
	if len(data) == 0 {
		return nil
	}
	if err := os.MkdirAll(r.ItemsDir, 0o700); err != nil {
		return err
	}
	for sha, b := range data {
		path := filepath.Join(r.ItemsDir, sha+".json")
		if _, err := os.Stat(path); err == nil {
			continue
		}
		tmp, err := os.CreateTemp(r.ItemsDir, ".item-*")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(b)
		if err := errors.Join(werr, tmp.Close()); err != nil {
			os.Remove(tmp.Name())
			return err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			os.Remove(tmp.Name())
			return err
		}
	}
	return nil
}

// notInserted returns the dedup key of the first of want that inserted does
// not hold, or "".
func notInserted(want, inserted []event.Event) string {
	got := make(map[string]bool, len(inserted))
	for _, e := range inserted {
		got[e.DedupKey] = true
	}
	for _, e := range want {
		if !got[e.DedupKey] {
			return e.DedupKey
		}
	}
	return ""
}

// failed counts a failed poll and, at the FailingAfter-th in a row, adds a
// notification for this run of failures. A failure long after the previous
// one starts a new run: the machine slept in between (a laptop asleep wakes
// now and then without a network), or the daemon was stopped.
func (r *Runner) failed(ctx context.Context, err error, stderr string) {
	now := r.now().Round(0) // the wall clock: the monotonic one stops while the machine sleeps
	if r.fails > 0 && now.Sub(r.lastFail) > r.awakeGap() {
		r.fails = 0
	}
	r.lastFail = now
	r.fails++
	if r.fails == 1 {
		r.firstFail = now.UTC()
	}
	r.log().Warn("source poll failed", "source", r.Name, "fails", r.fails, "retry_in", r.retry().String(),
		"err", err, "stderr", stderr)
	if r.fails != FailingAfter || r.noteID != "" {
		return
	}
	body := err.Error()
	if s := strings.TrimSpace(stderr); s != "" {
		body += "\n\nWhat the source wrote to stderr:\n" + s
	}
	body += fmt.Sprintf("\n\n%d polls in a row failed. vidan keeps polling, at most %s apart, and clears this note when the source answers again.",
		FailingAfter, r.longestRetry())
	n := inbox.Notification{
		Kind:  inbox.KindSourcesFailing,
		Title: fmt.Sprintf("source %s is failing: %s", r.Name, err),
		Body:  body,
		// One note per run of failures: no event marks a failure, so its
		// first one's time tells runs apart.
		Key: "sources.failing:" + r.Name + ":" + r.firstFail.Format(time.RFC3339Nano),
	}
	id, _, aerr := inbox.Add(context.WithoutCancel(ctx), r.Journal, n, inbox.Engine, r.now())
	if aerr != nil {
		r.log().Error("a notification could not be added to the inbox", "kind", n.Kind, "source", r.Name, "err", aerr)
		return
	}
	r.noteID = id
}

// retry is how long to wait after the r.fails-th failed poll in a row: the
// Backoff, but never less than Every for a session source, whose every poll
// is a paid session.
func (r *Runner) retry() time.Duration {
	if r.Source.Session != nil {
		return max(Backoff(r.fails), time.Duration(r.Source.Every))
	}
	return Backoff(r.fails)
}

// longestRetry is the longest wait between two polls of a failing source.
func (r *Runner) longestRetry() time.Duration {
	if r.Source.Session != nil {
		return max(maxBackoff, time.Duration(r.Source.Every))
	}
	return maxBackoff
}

// awakeGap is the longest time between two failed polls of an awake
// daemon: the longest retry, a poll that runs to its timeout, and a margin.
func (r *Runner) awakeGap() time.Duration {
	return r.longestRetry() + time.Duration(r.Source.Timeout) + 2*time.Minute
}

// recovered ends a run of failures and dismisses its notification.
func (r *Runner) recovered(ctx context.Context) {
	if r.fails >= FailingAfter {
		r.log().Info("source answers again", "source", r.Name, "after_fails", r.fails)
	}
	r.fails = 0
	if r.noteID == "" {
		return
	}
	e, err := inbox.DismissEvent(r.noteID, "the source answers again", inbox.Engine, r.now())
	if err == nil {
		_, err = r.Journal.Append(context.WithoutCancel(ctx), e)
	}
	if err != nil {
		r.log().Error("a notification could not be dismissed", "source", r.Name, "notification", r.noteID, "err", err)
		return
	}
	r.noteID = ""
}

// logProblems logs an answer's problems when they differ from the last
// answer's, so that a source with a lasting problem does not fill the log.
func (r *Runner) logProblems(a Answer) {
	dropped, cut, removed := a.Counts()
	summary := ""
	if len(a.Problems) > 0 {
		p := a.Problems[0]
		summary = fmt.Sprintf("%d dropped, %d cut, %d removed; first: item %d %s: %s", dropped, cut, removed, p.Index, p.Action, p.Reason)
	}
	if summary != r.problems && summary != "" {
		r.log().Warn("source answered items with problems", "source", r.Name, "dropped", dropped, "cut", cut,
			"removed", removed, "first", summary)
	}
	r.problems = summary
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.New(slog.DiscardHandler)
}
