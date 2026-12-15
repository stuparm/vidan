package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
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
	return Settings{Reviewer: "noop", Budget: Budget{Count: 2, Interval: time.Hour}, Quiet: 30 * time.Minute}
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

// failed records a noop run of acme/api that failed with kind, after a
// session of turns turns.
func (r *runs) failed(id string, pr int, head, kind string, turns, minute int) *runs {
	r.started(id, pr, head, "noop", minute)
	data, _ := json.Marshal(event.RunFinished{HeadSHA: head, Status: event.RunFailed, ErrorKind: kind, Turns: turns})
	r.n++
	r.events = append(r.events, event.Event{Seq: int64(r.n), Type: event.TypeRunFinished, OccurredAt: at(minute + 1),
		Subject: event.Subject{Repo: "acme/api", PR: pr, RunID: id}, Data: data})
	return r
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
		{"budget spent in the last interval", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 2, "x", "noop", event.RunSucceeded, 61).run("r2", 3, "y", "noop", event.RunFailed, 70)
		}, nil, 90, "#1 over budget"},
		{"runs older than the interval do not count", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.run("r1", 2, "x", "noop", event.RunSucceeded, 10).run("r2", 3, "y", "noop", event.RunSucceeded, 59)
		}, nil, 90, "#1 next"},
		{"two failed sessions end a head", []queue.Entry{waiting(1, "a", 0), waiting(2, "b", 0)}, func(r *runs) {
			r.failed("r1", 1, "a", event.ErrorCLI, 3, 31).failed("r2", 1, "a", event.ErrorSchema, 5, 33)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 failed, #2 next"},
		{"failures without a session do not count", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			r.failed("r1", 1, "a", event.ErrorInit, 0, 31).failed("r2", 1, "a", event.ErrorCLI, 0, 33)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next"},
		{"a budget, timeout or prepare failure ends a head at once", []queue.Entry{waiting(1, "a", 0), waiting(2, "b", 0), waiting(3, "c", 0), waiting(4, "d", 0)}, func(r *runs) {
			r.failed("r1", 1, "a", event.ErrorBudget, 9, 31).failed("r2", 2, "b", event.ErrorTimeout, 9, 32).failed("r3", 3, "c", event.ErrorPrepare, 0, 33)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 failed, #2 failed, #3 failed, #4 next"},
		{"four attempts end a head", []queue.Entry{waiting(1, "a", 0)}, func(r *runs) {
			for i := range 4 {
				r.run(fmt.Sprintf("r%d", i), 1, "a", "noop", event.RunAbandoned, 31+2*i)
			}
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 failed"},
		{"a new push starts over", []queue.Entry{waiting(1, "a2", 0)}, func(r *runs) {
			r.failed("r1", 1, "a", event.ErrorBudget, 9, 31)
		}, func(s *Settings) { s.Budget.Count = Unlimited }, 40, "#1 next"},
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

func TestComputeWindow(t *testing.T) {
	s := settings() // 2 per hour
	r := (&runs{}).run("r1", 2, "x", "noop", event.RunSucceeded, 125)
	plan, err := Compute(queue.Queue{Waiting: []queue.Entry{waiting(1, "a", 0)}}, r.events, s, at(150))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.WindowStart.Equal(at(90)) || plan.RunsInWindow != 1 || !plan.NextSlot.IsZero() {
		t.Errorf("window from %v with %d runs, next slot %v; want from 10:30 with 1, a slot free", plan.WindowStart, plan.RunsInWindow, plan.NextSlot)
	}
	// Spent: the next slot comes when the oldest run leaves the window.
	r.run("r2", 3, "y", "noop", event.RunSucceeded, 140)
	plan, _ = Compute(queue.Queue{Waiting: []queue.Entry{waiting(1, "a", 0)}}, r.events, s, at(150))
	if plan.RunsInWindow != 2 || !plan.NextSlot.Equal(at(185)) || plan.Items[0].State != OverBudget {
		t.Errorf("%d runs, next slot %v, %s; want 2, 12:05, over budget", plan.RunsInWindow, plan.NextSlot, states(plan))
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

// fakeReviewer prepares and reviews with functions; nil ones are ready and
// succeed.
type fakeReviewer struct {
	prepare  func(ctx context.Context, job Job) Prepared
	review   func(ctx context.Context, job Job, p Prepared) Outcome
	prepared []string // "#pr@head" of every Prepare call
	closed   int
}

func (f *fakeReviewer) Name() string { return "noop" }

func (f *fakeReviewer) Prepare(ctx context.Context, job Job) Prepared {
	f.prepared = append(f.prepared, fmt.Sprintf("#%d@%s", job.PR, job.Head))
	if f.prepare != nil {
		return f.prepare(ctx, job)
	}
	return Prepared{Status: CanRun}
}

func (f *fakeReviewer) Review(ctx context.Context, job Job, p Prepared) Outcome {
	if f.review != nil {
		return f.review(ctx, job, p)
	}
	return Outcome{Finished: event.RunFinished{Status: event.RunSucceeded}}
}

func (f *fakeReviewer) Close(Prepared) { f.closed++ }

func newFixture(t *testing.T, budget Budget, reviewer Reviewer) *fixture {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	f := &fixture{t: t, j: j, now: at(60), rules: queue.Rules{Repos: map[string]*queue.RepoRules{"acme/api": {UntilReviewedBy: []string{"me"}}}, Window: 48 * time.Hour}}
	f.s = f.newScheduler(budget, reviewer)
	return f
}

// newScheduler starts a scheduler on the fixture's journal, as a restart of
// vidan does.
func (f *fixture) newScheduler(budget Budget, reviewer Reviewer) *Scheduler {
	return New(f.j, reviewer, Settings{Budget: budget, Quiet: 30 * time.Minute}, map[string]string{"vidan": "test"},
		func() time.Time { return f.now },
		func(string, int, string, time.Time) string { f.ids++; return fmt.Sprintf("run%d", f.ids) },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	f := newFixture(t, Budget{Count: 5, Interval: 24 * time.Hour}, &fakeReviewer{review: func(_ context.Context, job Job, _ Prepared) Outcome {
		jobs = append(jobs, job)
		return Outcome{Finished: event.RunFinished{Status: event.RunSucceeded}}
	}})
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
		d.Attempt != 1 || d.Position != 1 || d.ReviewCount != 5 || d.ReviewInterval != "24h0m0s" || !d.IntervalStart.Equal(at(60-24*60)) ||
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
	// A restart does not refill the budget.
	f.s = f.newScheduler(Budget{Count: 1, Interval: time.Hour}, Noop{})
	if res := f.tick(); res.Run != nil {
		t.Errorf("tick after a restart started %+v; the budget is spent", res.Run)
	}
	f.now = at(121) // the first run has left the window
	if res := f.tick(); res.Run == nil || res.Run.PR != 2 {
		t.Errorf("tick an interval later = %+v, want #2", res.Run)
	}
}

func failing(kind, msg string, turns int) *fakeReviewer {
	return &fakeReviewer{review: func(context.Context, Job, Prepared) Outcome {
		return Outcome{Finished: event.RunFinished{Status: event.RunFailed, ErrorKind: kind, Error: msg, Turns: turns}}
	}}
}

func TestTickReviewerFailure(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, failing(event.ErrorCLI, "boom", 2))
	f.pr(1, "a", 0)
	if res := f.tick(); res.Status != event.RunFailed {
		t.Errorf("status = %s, want failed", res.Status)
	}
	if evs := f.runEvents(); !strings.Contains(string(evs[1].Data), `"error_kind":"cli","error":"boom"`) {
		t.Errorf("run.finished = %s", evs[1].Data)
	}
}

func TestTickRecordsTheOutcome(t *testing.T) {
	review := &event.RunReview{Title: "t", Kind: "open", SetHash: "h"}
	f := newFixture(t, Budget{Count: Unlimited}, &fakeReviewer{
		prepare: func(_ context.Context, job Job) Prepared {
			return Prepared{Status: CanRun, RunID: job.RunID + "-2", Review: review, Versions: map[string]string{"claude": "9.9.9"}}
		},
		review: func(context.Context, Job, Prepared) Outcome {
			return Outcome{
				Finished: event.RunFinished{Status: event.RunSucceeded, Turns: 4, CostUSD: 0.5, Summary: "ok"},
				Findings: []event.Finding{{Rule: "g/G1", Severity: "P1", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "x"}},
				Sections: []event.Section{{Skill: "g", Title: "s1"}, {Skill: "g", Title: "s2"}},
			}
		},
	})
	f.pr(1, "a", 0)
	res := f.tick()
	if res.Run == nil || res.Run.ID != "run1-2" || res.Outcome == nil || res.Outcome.Finished.Turns != 4 {
		t.Fatalf("tick = %+v", res)
	}
	evs, err := f.j.Read(context.Background(), journal.Query{Types: []event.Type{event.TypeRunStarted, event.TypeFindingReported, event.TypeSectionReported, event.TypeRunFinished}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range evs {
		got = append(got, fmt.Sprintf("%s %s %s %s", e.Type, e.Source, e.Subject.RunID, e.Subject.FindingID))
		if e.Type != event.TypeRunStarted && e.CausationID != evs[0].ID {
			t.Errorf("%s is not caused by run.started", e.Type)
		}
	}
	want := []string{"run.started engine run1-2 ", "finding.reported reviewer run1-2 run1-2/f1",
		"section.reported reviewer run1-2 ", "section.reported reviewer run1-2 ", "run.finished engine run1-2 "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("events = %q, want %q", got, want)
	}
	var sp event.RunStarted
	if err := json.Unmarshal(evs[0].Data, &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Review == nil || sp.Review.SetHash != "h" || sp.Versions["claude"] != "9.9.9" || sp.Versions["vidan"] != "test" {
		t.Errorf("run.started = %+v", sp)
	}
	if !evs[0].OccurredAt.Equal(at(60)) {
		t.Errorf("run.started at %v, want the tick's time to the second", evs[0].OccurredAt)
	}
}

func TestTickNotNow(t *testing.T) {
	r := &fakeReviewer{prepare: func(_ context.Context, job Job) Prepared {
		if job.PR == 1 {
			return Prepared{Status: NotNow, Err: errors.New("the head moved")}
		}
		return Prepared{Status: CanRun}
	}}
	f := newFixture(t, Budget{Count: 1, Interval: time.Hour}, r)
	f.pr(1, "a", 0)
	f.pr(2, "b", 0)
	res := f.tick()
	if res.Run == nil || res.Run.PR != 2 || strings.Join(r.prepared, ",") != "#1@a,#2@b" {
		t.Errorf("tick = %+v after preparing %v; want #1 skipped and #2 reviewed", res.Run, r.prepared)
	}
	if evs := f.runEvents(); len(evs) != 2 || evs[0].Subject.PR != 2 {
		t.Errorf("%d run events; #1 must leave none", len(evs))
	}

	// Blocked: no other pull request is tried.
	r2 := &fakeReviewer{prepare: func(context.Context, Job) Prepared {
		return Prepared{Status: NotNow, Blocked: true, Err: errors.New("the login expired")}
	}}
	f = newFixture(t, Budget{Count: Unlimited}, r2)
	f.pr(1, "a", 0)
	f.pr(2, "b", 0)
	res = f.tick()
	if res.Run != nil || len(r2.prepared) != 1 || len(f.runEvents()) != 0 {
		t.Errorf("blocked tick ran %+v after preparing %v", res.Run, r2.prepared)
	}
	if res.Blocked == nil || res.Blocked.Error() != "the login expired" {
		t.Errorf("Blocked = %v, want the reason", res.Blocked)
	}
}

func TestTickUnreviewable(t *testing.T) {
	r := &fakeReviewer{prepare: func(_ context.Context, job Job) Prepared {
		if job.PR == 1 {
			return Prepared{Status: Unreviewable, Err: errors.New("the diff is over the limit")}
		}
		return Prepared{Status: CanRun}
	}}
	f := newFixture(t, Budget{Count: Unlimited}, r)
	f.pr(1, "a", 0)
	f.pr(2, "b", 0)
	if res := f.tick(); res.Run == nil || res.Run.PR != 1 || res.Status != event.RunFailed {
		t.Fatalf("tick = %+v", res)
	}
	if evs := f.runEvents(); len(evs) != 2 || !strings.Contains(string(evs[1].Data), `"error_kind":"prepare"`) {
		t.Errorf("run events %d, finished %s", len(evs), evs[len(evs)-1].Data)
	}
	res := f.tick()
	if res.Run == nil || res.Run.PR != 2 || res.Plan.Items[0].State != Failed {
		t.Errorf("second tick = %+v (%s); want #1 failed and #2 reviewed", res.Run, states(res.Plan))
	}
}

func TestTickBreaker(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, failing(event.ErrorCLI, "usage limit", 1))
	for n := range 4 {
		f.pr(n+1, fmt.Sprintf("h%d", n), 0)
	}
	for range MaxFailuresInARow - 1 {
		f.tick()
	}
	if f.s.Halted() != nil {
		t.Fatal("halted before the breaker trips")
	}
	res, err := f.s.Tick(context.Background(), f.rules, "me")
	if err != nil || res.Status != event.RunFailed {
		t.Fatalf("third failure = %+v, %v", res, err)
	}
	// The tick that trips the breaker returns no error; Halted says it.
	if !errors.Is(f.s.Halted(), ErrHalted) {
		t.Errorf("Halted() = %v after the tripping tick", f.s.Halted())
	}
	if _, err := f.s.Tick(context.Background(), f.rules, "me"); !errors.Is(err, ErrHalted) {
		t.Errorf("tick after %d failures in a row = %v, want ErrHalted", MaxFailuresInARow, err)
	}
	if n := len(f.runEvents()); n != 2*MaxFailuresInARow {
		t.Errorf("%d run events, want %d", n, 2*MaxFailuresInARow)
	}
}

func TestTickAnotherProcessFinished(t *testing.T) {
	var f *fixture
	f = newFixture(t, Budget{Count: Unlimited}, &fakeReviewer{review: func(_ context.Context, job Job, _ Prepared) Outcome {
		// Another scheduler abandons this run while it reviews.
		data, _ := json.Marshal(event.RunFinished{HeadSHA: job.Head, Status: event.RunAbandoned})
		subject := event.Subject{Repo: job.Repo, PR: job.PR, RunID: job.RunID}
		if _, err := f.j.Append(context.Background(), event.Event{DedupKey: event.DerivedKey(event.TypeRunFinished, subject),
			Type: event.TypeRunFinished, SchemaVersion: 2, Subject: subject, Source: event.SourceEngine, Actor: "me",
			Agent: event.AgentVidan, Data: data}); err != nil {
			f.t.Fatal(err)
		}
		return Outcome{Finished: event.RunFinished{Status: event.RunSucceeded}}
	}})
	f.pr(1, "a", 0)
	if _, err := f.s.Tick(context.Background(), f.rules, "me"); !errors.Is(err, ErrHalted) {
		t.Errorf("Tick = %v, want ErrHalted", err)
	}
}

func TestTickStopping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newFixture(t, Budget{Count: Unlimited}, &fakeReviewer{review: func(context.Context, Job, Prepared) Outcome {
		cancel() // vidan is stopped while the reviewer runs
		return Outcome{Finished: event.RunFinished{Status: event.RunFailed, ErrorKind: event.ErrorCLI, Error: "interrupted"}}
	}})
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
	if err != nil || !ok || got.Reviewer != "noop" || got.Budget != (Budget{Count: 3, Interval: 2 * time.Hour}) || got.Quiet != 30*time.Minute {
		t.Errorf("LoadSettings = %+v, %v, %v", got, ok, err)
	}
}

func TestTickFinishFails(t *testing.T) {
	var f *fixture
	f = newFixture(t, Budget{Count: Unlimited}, &fakeReviewer{review: func(context.Context, Job, Prepared) Outcome {
		_ = f.j.Close() // the journal goes away while the reviewer runs
		return Outcome{Finished: event.RunFinished{Status: event.RunSucceeded}}
	}})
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

// TestTickIgnoresPipelineEvents: events of sources and pipelines, an open
// job among them, change neither the plan nor what a tick abandons.
func TestTickIgnoresPipelineEvents(t *testing.T) {
	f := newFixture(t, Budget{Count: Unlimited}, Noop{})
	f.pr(1, "a", 0)
	settings := Settings{Budget: Budget{Count: Unlimited}, Quiet: 30 * time.Minute, Reviewer: "noop"}
	before, err := Load(context.Background(), f.j, f.rules, "me", settings, f.now)
	if err != nil {
		t.Fatal(err)
	}
	job := event.JobID(at(50), "team-alerts", "g", event.JobTriage)
	item := event.Subject{Item: event.ItemRef("alerts", "k1")}
	add := func(ty event.Type, key string, subject event.Subject, src event.Source, data any) {
		t.Helper()
		b, _ := json.Marshal(data)
		if _, err := f.j.Append(context.Background(), event.Event{DedupKey: key, Type: ty, SchemaVersion: event.SchemaVersion(ty),
			OccurredAt: at(50), Subject: subject, Source: src, Actor: "vidan", Agent: event.AgentVidan, Data: b}); err != nil {
			t.Fatal(err)
		}
	}
	add(event.TypeItemSeen, event.ItemKey("alerts", "k1", 1), item, event.TriggerSource("alerts"), event.Item{Source: "alerts", Key: "k1", N: 1, Group: "g", Title: "t", OccurredAt: at(50)})
	add(event.TypeJobQueued, event.JobKey(job, 1), event.Subject{Job: job}, event.SourceEngine, event.JobQueued{N: 1, Pipeline: "team-alerts", Group: "g", Kind: event.JobTriage})
	add(event.TypeJobStarted, event.JobKey(job, 2), event.Subject{Job: job}, event.SourceEngine, event.JobStarted{N: 2, Pipeline: "team-alerts", Group: "g", Kind: event.JobTriage, Attempt: 1})
	add(event.TypeDeliveryStarted, event.JobKey(job, 3), event.Subject{Job: job}, event.SourceEngine, event.DeliveryStarted{N: 3, Kind: event.DeliverReport, Mode: event.DeliverySkill, Level: event.LevelDry, Attempt: 1})

	after, err := Load(context.Background(), f.j, f.rules, "me", settings, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("pipeline events changed the plan:\nbefore %+v\nafter  %+v", before, after)
	}
	res := f.tick()
	if res.Abandoned != 0 || res.Run == nil || res.Run.PR != 1 {
		t.Errorf("tick = %+v; want nothing abandoned (an open job is not a run) and #1 reviewed", res)
	}
}

// TestTickAsked: an ask makes a pull request of an author who is not listed
// wait; it is reviewed at once (no quiet period), the job says it was asked,
// the run's decision records when, and its success answers the ask.
func TestTickAsked(t *testing.T) {
	var jobs []Job
	f := newFixture(t, Budget{Count: 5, Interval: 24 * time.Hour}, &fakeReviewer{prepare: func(_ context.Context, job Job) Prepared {
		jobs = append(jobs, job)
		return Prepared{Status: CanRun}
	}})
	f.rules.Authors, f.rules.OwnPRs = []string{"me"}, true
	f.pr(1, "a", 59) // alice's, pushed a minute ago
	if res := f.tick(); res.Run != nil || len(res.Plan.Items) != 0 {
		t.Fatalf("before the ask: tick = %+v, want nothing waiting", res)
	}

	d, _ := json.Marshal(event.ReviewAsked{Source: "asks", Key: "m1", HeadSHA: "a"})
	if _, err := f.j.Append(context.Background(), event.Event{DedupKey: "ask1", Type: event.TypeReviewAsked, SchemaVersion: 1,
		OccurredAt: at(60), Subject: event.Subject{Repo: "acme/api", PR: 1}, Source: event.SourceEngine, Actor: "vidan",
		Agent: event.AgentVidan, Data: d}); err != nil {
		t.Fatal(err)
	}
	res := f.tick()
	if res.Run == nil || res.Run.PR != 1 || res.Status != event.RunSucceeded || len(jobs) != 1 || !jobs[0].Asked {
		t.Fatalf("asked tick = %+v, jobs %+v; want #1 reviewed at once, as asked", res, jobs)
	}
	var sp event.RunStarted
	if err := json.Unmarshal(f.runEvents()[0].Data, &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Decision == nil || !sp.Decision.Asked.Equal(at(60)) {
		t.Errorf("decision = %+v, want asked at %v", sp.Decision, at(60))
	}

	f.now = at(120)
	f.pr(1, "b", 119) // a later push: the ask is answered, alice is not listed
	if res := f.tick(); res.Run != nil || len(res.Plan.Items) != 0 {
		t.Fatalf("after the answer: tick = %+v, want nothing waiting", res)
	}
}
