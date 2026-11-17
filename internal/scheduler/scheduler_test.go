package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/queue"
)

var t0 = time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)

func at(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }

func settings() Settings {
	return Settings{Reviewer: "noop", Budget: Budget{Count: 2, Interval: time.Hour}, Quiet: 30 * time.Minute, Start: t0}
}

// waiting is a waiting pull request of acme/api pushed at minute pushed.
func waiting(pr int, head string, pushed int) queue.Entry {
	return queue.Entry{Repo: "acme/api", PR: pr, Head: head, LastPush: at(pushed), LastActivity: at(pushed)}
}

// runs builds run events.
type runs struct {
	events []event.Event
	n      int
}

func (r *runs) started(id string, pr int, head, reviewer string, minute int) *runs {
	data, _ := json.Marshal(event.RunStarted{HeadSHA: head, Reviewer: reviewer})
	r.n++
	r.events = append(r.events, event.Event{Seq: int64(r.n), ID: "ev-" + id, Type: event.TypeRunStarted, OccurredAt: at(minute),
		Subject: event.Subject{Repo: "acme/api", PR: pr, RunID: id}, Data: data})
	return r
}

func (r *runs) finished(id string, pr int, head, status string, minute int) *runs {
	data, _ := json.Marshal(event.RunFinished{HeadSHA: head, Status: status})
	r.n++
	r.events = append(r.events, event.Event{Seq: int64(r.n), Type: event.TypeRunFinished, OccurredAt: at(minute),
		Subject: event.Subject{Repo: "acme/api", PR: pr, RunID: id}, Data: data})
	return r
}

func (r *runs) run(id string, pr int, head, reviewer, status string, minute int) *runs {
	return r.started(id, pr, head, reviewer, minute).finished(id, pr, head, status, minute+1)
}

func states(p Plan) string {
	var out []string
	for _, it := range p.Items {
		out = append(out, fmt.Sprintf("#%d %s", it.PR, it.State))
	}
	return strings.Join(out, ", ")
}

func TestCompute(t *testing.T) {
	tests := []struct {
		name     string
		waiting  []queue.Entry
		runs     func(r *runs)
		settings func(s *Settings)
		now      int // minutes after t0
		want     string
	}{
		{"queue order, first ready goes next", []queue.Entry{waiting(1, "a", 0), waiting(2, "b", 0)}, nil, nil, 40,
			"#1 next, #2 ready"},
		{"no head yet", []queue.Entry{waiting(1, "", 0), waiting(2, "b", 0)}, nil, nil, 40,
			"#1 no head yet, #2 next"},
		{"quiet until the period has passed", []queue.Entry{waiting(1, "a", 20), waiting(2, "b", 10)}, nil, nil, 40,
			"#1 quiet period, #2 next"},
		{"reviewed head, then a new push", []queue.Entry{waiting(1, "a2", 0), waiting(2, "b", 0)}, func(r *runs) {
			r.run("r1", 1, "a1", "noop", event.RunSucceeded, 1).run("r2", 2, "b", "noop", event.RunSucceeded, 3)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next, #2 reviewed"},
		{"failed and abandoned runs do not review", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 1, "a", "noop", event.RunFailed, 1).run("r2", 1, "a", "noop", event.RunAbandoned, 3)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next"},
		{"the first finish wins", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.started("r1", 1, "a", "noop", 1).finished("r1", 1, "a", event.RunAbandoned, 2).finished("r1", 1, "a", event.RunSucceeded, 3)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next"},
		{"an unknown status ends a run without reviewing", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 1, "a", "noop", "exploded", 1)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next"},
		{"another reviewer's runs do not count", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 1, "a", "other", event.RunSucceeded, 1).run("r2", 1, "x", "other", event.RunSucceeded, 2).run("r3", 1, "y", "other", event.RunSucceeded, 3)
		}, nil, 40, "#1 next"},
		{"one-shot runs are left out", []queue.Entry{waiting(1, "a", 0), waiting(2, "b", 0)}, func(r *runs) {
			// Same reviewer name, a success on #1's head, an open run on #2:
			// none of it reviews, holds the queue or uses the budget.
			r.run("c1", 1, "a", "noop", event.RunSucceeded, 1).run("c2", 2, "b", "noop", event.RunSucceeded, 3).started("c3", 2, "b", "noop", 5)
			for i := range r.events {
				r.events[i].Source = event.SourceCLI
			}
		}, func(s *Settings) { s.Budget.Count = 1 }, 40, "#1 next, #2 ready"},
		{"one head of two pull requests", []queue.Entry{waiting(1, "same", 0), waiting(2, "same", 0)}, func(r *runs) {
			r.run("r1", 1, "same", "noop", event.RunSucceeded, 1)
		}, nil, 40, "#1 reviewed, #2 next"},
		{"an open run holds the queue", []queue.Entry{waiting(1, "a", 0), waiting(2, "b", 0)}, func(r *runs) {
			r.started("r1", 1, "a", "noop", 35)
		}, nil, 40, "#1 reviewing, #2 ready"},
		{"budget spent in this interval", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 2, "x", "noop", event.RunSucceeded, 61).run("r2", 3, "y", "noop", event.RunFailed, 70)
		}, nil, 90, "#1 over budget"},
		{"runs of the previous interval do not count", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 2, "x", "noop", event.RunSucceeded, 10).run("r2", 3, "y", "noop", event.RunSucceeded, 59)
		}, nil, 90, "#1 next"},
		{"reviews off", []queue.Entry{waiting(1, "a", 0), waiting(2, "", 0)}, nil, func(s *Settings) { s.Budget.Count = 0 }, 40,
			"#1 off, #2 no head yet"},
		{"no limit", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			for i := range 10 {
				r.run(fmt.Sprintf("r%d", i), 9, fmt.Sprintf("h%d", i), "noop", event.RunSucceeded, 31+i)
			}
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 50, "#1 next"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &runs{}
			if tt.runs != nil {
				tt.runs(r)
			}
			s := settings()
			if tt.settings != nil {
				tt.settings(&s)
			}
			plan, err := Compute(queue.Queue{Waiting: tt.waiting}, r.events, s, at(tt.now))
			if err != nil {
				t.Fatal(err)
			}
			if got := states(plan); got != tt.want {
				t.Errorf("states = %s, want %s", got, tt.want)
			}
			if (plan.Next != nil) != strings.Contains(tt.want, "next") {
				t.Errorf("Next = %+v, want it set only with a next item", plan.Next)
			}
		})
	}
}

func TestComputeIntervals(t *testing.T) {
	s := settings() // 2 per hour from t0
	r := (&runs{}).run("r1", 2, "x", "noop", event.RunSucceeded, 125)
	plan, err := Compute(queue.Queue{Waiting: []queue.Entry{waiting(1, "a", 0)}}, r.events, s, at(150))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.IntervalStart.Equal(at(120)) || !plan.IntervalEnd.Equal(at(180)) || plan.RunsInInterval != 1 {
		t.Errorf("interval %v–%v with %d runs; want 11:00–12:00 with 1", plan.IntervalStart, plan.IntervalEnd, plan.RunsInInterval)
	}
	// A clock behind the start counts as the first interval.
	plan, _ = Compute(queue.Queue{}, nil, s, at(-5))
	if !plan.IntervalStart.Equal(t0) {
		t.Errorf("interval start %v before the start, want %v", plan.IntervalStart, t0)
	}
	// Attempts count the reviewer's runs of the head.
	r = (&runs{}).run("r1", 1, "a", "noop", event.RunFailed, 31).run("r2", 1, "a", "noop", event.RunFailed, 33)
	s.Budget.Count = Unlimited
	plan, _ = Compute(queue.Queue{Waiting: []queue.Entry{waiting(1, "a", 0)}}, r.events, s, at(40))
	if plan.Next == nil || plan.Next.Attempts != 2 {
		t.Errorf("next = %+v, want 2 attempts so far", plan.Next)
	}
}

// fixture is a journal with pull requests, a scheduler on it, and a clock.
type fixture struct {
	t     *testing.T
	j     *journal.Journal
	s     *Scheduler
	now   time.Time
	ids   int
	rules queue.Rules
}

type reviewerFunc func(ctx context.Context, job Job) error

func (f reviewerFunc) Name() string                              { return "noop" }
func (f reviewerFunc) Review(ctx context.Context, job Job) error { return f(ctx, job) }

func newFixture(t *testing.T, budget Budget, reviewer Reviewer) *fixture {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	f := &fixture{t: t, j: j, now: at(60), rules: queue.Rules{Repos: map[string]*queue.RepoRules{"acme/api": {UntilReviewedBy: []string{"me"}}}, Window: 48 * time.Hour}}
	f.s = New(j, reviewer, Settings{Budget: budget, Quiet: 30 * time.Minute, Start: t0}, map[string]string{"vidan": "test"},
		func() time.Time { return f.now }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.s.newID = func() string { f.ids++; return fmt.Sprintf("run%d", f.ids) }
	return f
}

// pr records a discovered pull request of acme/api with one push at minute.
func (f *fixture) pr(number int, head string, minute int) {
	f.t.Helper()
	subject := event.Subject{Repo: "acme/api", PR: number}
	d, _ := json.Marshal(event.PRDiscovered{Title: "t", Author: "alice", State: "open", CreatedAt: at(minute)})
	h, _ := json.Marshal(event.HeadChanged{After: head, TimeSource: event.TimeSourceActivity})
	_, err := f.j.Append(context.Background(),
		event.Event{DedupKey: fmt.Sprintf("d%d", number), Type: event.TypePRDiscovered, SchemaVersion: 1, OccurredAt: at(minute),
			Subject: subject, Source: event.SourceGitHub, Actor: "alice", Agent: event.AgentHuman, Data: d},
		event.Event{DedupKey: fmt.Sprintf("h%d-%s", number, head), Type: event.TypeHeadChanged, SchemaVersion: 1, OccurredAt: at(minute),
			Subject: subject, Source: event.SourceGitHub, Actor: "alice", Agent: event.AgentHuman, Data: h})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) tick() Result {
	f.t.Helper()
	res, err := f.s.Tick(context.Background(), f.rules, "me")
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func (f *fixture) runEvents() []event.Event {
	f.t.Helper()
	evs, err := f.j.Read(context.Background(), journal.Query{})
	if err != nil {
		f.t.Fatal(err)
	}
	var out []event.Event
	for _, e := range evs {
		if e.Type == event.TypeRunStarted || e.Type == event.TypeRunFinished {
			out = append(out, e)
		}
	}
	return out
}

func TestTick(t *testing.T) {
	var jobs []Job
	f := newFixture(t, Budget{Count: 5, Interval: 24 * time.Hour}, reviewerFunc(func(_ context.Context, job Job) error {
		jobs = append(jobs, job)
		return nil
	}))
	f.pr(1, "a", 0)
	f.pr(2, "b", 10)

	res := f.tick()
	if res.Run == nil || res.Run.PR != 1 || res.Status != event.RunSucceeded || len(jobs) != 1 || jobs[0].Head != "a" {
		t.Fatalf("first tick = %+v, jobs %v; want #1 reviewed", res, jobs)
	}
	evs := f.runEvents()
	if len(evs) != 2 {
		t.Fatalf("%d run events, want started and finished", len(evs))
	}
	started, finished := evs[0], evs[1]
	var sp event.RunStarted
	if err := json.Unmarshal(started.Data, &sp); err != nil {
		t.Fatal(err)
	}
	if started.Source != event.SourceEngine || started.Agent != event.AgentVidan || started.Actor != "me" ||
		started.Subject.RunID != "run1" || started.CausationID == "" {
		t.Errorf("run.started envelope = %+v", started)
	}
	d := sp.Decision
	if sp.HeadSHA != "a" || sp.Reviewer != "noop" || sp.Versions["vidan"] != "test" || sp.Review != nil || d == nil ||
		d.Attempt != 1 || d.Position != 1 || d.ReviewCount != 5 || d.ReviewInterval != "24h0m0s" || !d.IntervalStart.Equal(t0) ||
		d.RunsBefore != 0 || d.Quiet != "30m0s" {
		t.Errorf("run.started = %+v, decision %+v", sp, d)
	}
	if started.SchemaVersion != 2 {
		t.Errorf("run.started schema version %d, want 2", started.SchemaVersion)
	}
	if finished.CausationID != started.ID || !strings.Contains(string(finished.Data), `"status":"succeeded"`) {
		t.Errorf("run.finished = %s (causation %s), want succeeded, caused by the start", finished.Data, finished.CausationID)
	}

	// The next tick takes the next pull request; then nothing is left.
	if res := f.tick(); res.Run == nil || res.Run.PR != 2 {
		t.Errorf("second tick = %+v, want #2", res)
	}
	if res := f.tick(); res.Run != nil {
		t.Errorf("third tick started %+v; both heads are reviewed", res.Run)
	}
	// A new push of #1 makes it ready again after the quiet period.
	f.pr(1, "a2", 70)
	f.now = at(90)
	if res := f.tick(); res.Run != nil {
		t.Errorf("tick in the quiet period started %+v", res.Run)
	}
	f.now = at(101)
	if res := f.tick(); res.Run == nil || res.Run.Head != "a2" {
		t.Errorf("tick after the quiet period = %+v, want the new head", res)
	}
}

func TestTickBudget(t *testing.T) {
	f := newFixture(t, Budget{Count: 1, Interval: time.Hour}, Noop{})
	f.pr(1, "a", 0)
	f.pr(2, "b", 0)
	f.tick()
	if res := f.tick(); res.Run != nil || res.Plan.Items[1].State != OverBudget {
		t.Errorf("second tick in the interval = %+v (%s)", res.Run, states(res.Plan))
	}
	f.now = at(121) // the next interval
	if res := f.tick(); res.Run == nil || res.Run.PR != 2 {
		t.Errorf("tick in the next interval = %+v, want #2", res.Run)
	}
}

func TestTickReviewerFailure(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, reviewerFunc(func(context.Context, Job) error { return errors.New("boom") }))
	f.pr(1, "a", 0)
	if res := f.tick(); res.Status != event.RunFailed {
		t.Errorf("status = %s, want failed", res.Status)
	}
	if evs := f.runEvents(); !strings.Contains(string(evs[1].Data), `"error_kind":"reviewer","error":"boom"`) {
		t.Errorf("run.finished = %s", evs[1].Data)
	}
}

func TestTickStopping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newFixture(t, Budget{Count: Unlimited}, reviewerFunc(func(context.Context, Job) error {
		cancel() // vidan is stopped while the reviewer runs
		return context.Canceled
	}))
	f.pr(1, "a", 0)
	res, err := f.s.Tick(ctx, f.rules, "me")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != event.RunAbandoned || len(f.runEvents()) != 2 {
		t.Errorf("status = %s with %d run events; want the run finished as abandoned although ctx ended", res.Status, len(f.runEvents()))
	}
}

func TestTickAbandonsOpenRuns(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, Noop{})
	f.pr(1, "a", 0)
	// A run left open by a crash.
	data, _ := json.Marshal(event.RunStarted{HeadSHA: "a", Reviewer: "noop"})
	if _, err := f.j.Append(context.Background(), event.Event{DedupKey: "crashed", Type: event.TypeRunStarted, SchemaVersion: 1, OccurredAt: at(40),
		Subject: event.Subject{Repo: "acme/api", PR: 1, RunID: "old"}, Source: event.SourceEngine, Actor: "me", Agent: event.AgentVidan, Data: data}); err != nil {
		t.Fatal(err)
	}
	res := f.tick()
	if res.Abandoned != 1 || res.Run == nil || res.Run.PR != 1 || res.Run.Head != "a" {
		t.Errorf("tick = %+v; want the old run abandoned and #1 reviewed again", res)
	}
	if res := f.tick(); res.Abandoned != 0 {
		t.Errorf("abandoned again: %+v", res)
	}
}

func TestTickNeedsTheAccount(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, Noop{})
	if _, err := f.s.Tick(context.Background(), f.rules, ""); err == nil {
		t.Error("a tick without the account ran")
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	f := newFixture(t, Budget{Count: 3, Interval: 2 * time.Hour}, Noop{})
	if _, ok, err := LoadSettings(context.Background(), f.j); ok || err != nil {
		t.Fatalf("settings before any = %v, %v", ok, err)
	}
	if err := SaveSettings(context.Background(), f.j, f.s.Settings()); err != nil {
		t.Fatal(err)
	}
	got, ok, err := LoadSettings(context.Background(), f.j)
	if err != nil || !ok || got.Reviewer != "noop" || got.Budget != (Budget{Count: 3, Interval: 2 * time.Hour}) || !got.Start.Equal(t0) || got.Quiet != 30*time.Minute {
		t.Errorf("LoadSettings = %+v, %v, %v", got, ok, err)
	}
}

func TestTickFinishFails(t *testing.T) {
	var f *fixture
	f = newFixture(t, Budget{Count: Unlimited}, reviewerFunc(func(context.Context, Job) error {
		return f.j.Close() // the journal goes away while the reviewer runs
	}))
	f.pr(1, "a", 0)
	if _, err := f.s.Tick(context.Background(), f.rules, "me"); err == nil {
		t.Error("a run.finished that could not be written is not reported")
	}
}

// BenchmarkCompute plans over a journal of 200 waiting pull requests and
// 2000 runs, about a year of daily reviews.
func BenchmarkCompute(b *testing.B) {
	var q queue.Queue
	for n := range 200 {
		q.Waiting = append(q.Waiting, waiting(n+1, fmt.Sprintf("h%d", n), 0))
	}
	r := &runs{}
	for n := range 2000 {
		r.run(fmt.Sprintf("r%d", n), n%200+1, fmt.Sprintf("old%d", n), "noop", event.RunSucceeded, n%60)
	}
	s := settings()
	for b.Loop() {
		if _, err := Compute(q, r.events, s, at(90)); err != nil {
			b.Fatal(err)
		}
	}
}
