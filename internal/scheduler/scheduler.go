// Package scheduler decides when vidan reviews which pull request, and runs
// the reviewer.
//
// It takes the review queue and starts at most one run at a time: the first
// waiting pull request, in queue order, whose head vidan has not reviewed yet,
// that has been quiet since its last push, while the review budget of the
// current interval allows. Every run is recorded as run.started and
// run.finished; run.started carries the inputs of the decision.
package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/queue"
)

// Unlimited is the budget count without a limit.
const Unlimited = -1

// Budget is how many runs may start per interval.
type Budget struct {
	Count    int           // Unlimited, 0 for none, or a positive number
	Interval time.Duration // ignored unless Count is positive
}

// Settings are what the daemon schedules with.
type Settings struct {
	Reviewer string        `json:"reviewer"` // only this reviewer's runs count
	Budget   Budget        `json:"budget"`
	Quiet    time.Duration `json:"quiet"`
	// Start is when the daemon started: the first interval begins here, and a
	// restart begins a new one.
	Start time.Time `json:"start"`
}

// State is where a waiting pull request stands for vidan.
type State string

// The states, in the order they are checked.
const (
	Reviewing   State = "reviewing"    // a run of it is open
	NoHead      State = "no head yet"  // its first push is not recorded yet
	Reviewed    State = "reviewed"     // vidan reviewed its head
	QuietPeriod State = "quiet period" // pushed less than Quiet ago
	Off         State = "off"          // the budget count is 0
	OverBudget  State = "over budget"  // ready, but the interval's budget is spent
	Ready       State = "ready"        // ready; another goes first or a run is open
	Next        State = "next"         // starts at the next tick
)

// Item is a waiting pull request and its state.
type Item struct {
	queue.Entry
	Position   int // in the queue, from 1
	State      State
	QuietUntil time.Time // for QuietPeriod
	ReviewedAt time.Time // for Reviewed: when the run finished
	Attempts   int       // runs of its head by the reviewer so far
}

// Run is a run recorded in the journal.
type Run struct {
	ID        string
	Repo      string
	PR        int
	Head      string
	Reviewer  string
	StartedAt time.Time
	EventID   string // of its run.started
}

// Plan is the scheduler's view at one moment.
type Plan struct {
	Items []Item // the waiting pull requests, in queue order
	// The current interval and the runs the reviewer started in it; zero
	// unless the budget has a limit.
	IntervalStart, IntervalEnd time.Time
	RunsInInterval             int
	Open                       []Run // started and not finished, oldest first
	Next                       *Item // the run to start now, if any
}

// Compute computes the plan from the queue and the journal's run events, as of
// now.
//
// Runs of one-shot reviews (Source cli) are left out: they are never open,
// and one may have reviewed with only some of the skills or as of another
// time, so it neither marks a head as reviewed nor uses the budget.
func Compute(q queue.Queue, events []event.Event, s Settings, now time.Time) (Plan, error) {
	runs := make(map[string]*Run)
	finished := make(map[string]event.RunFinished)
	finishedAt := make(map[string]time.Time)
	for _, e := range events {
		if e.Source == event.SourceCLI {
			continue
		}
		switch e.Type {
		case event.TypeRunStarted:
			var p event.RunStarted
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return Plan{}, fmt.Errorf("seq %d (%s): %w", e.Seq, e.Type, err)
			}
			runs[e.Subject.RunID] = &Run{
				ID: e.Subject.RunID, Repo: e.Subject.Repo, PR: e.Subject.PR, Head: p.HeadSHA,
				Reviewer: p.Reviewer, StartedAt: e.OccurredAt, EventID: e.ID,
			}
		case event.TypeRunFinished:
			var p event.RunFinished
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return Plan{}, fmt.Errorf("seq %d (%s): %w", e.Seq, e.Type, err)
			}
			if _, done := finished[e.Subject.RunID]; !done { // the first one wins
				finished[e.Subject.RunID] = p
				finishedAt[e.Subject.RunID] = e.OccurredAt
			}
		}
	}

	var plan Plan
	if s.Budget.Count > 0 {
		k := max(now.Sub(s.Start)/s.Budget.Interval, 0)
		plan.IntervalStart = s.Start.Add(k * s.Budget.Interval)
		plan.IntervalEnd = plan.IntervalStart.Add(s.Budget.Interval)
	}
	reviewedAt := make(map[string]time.Time) // by headKey
	attempts := make(map[string]int)
	for id, r := range runs {
		f, done := finished[id]
		if !done {
			plan.Open = append(plan.Open, *r)
		}
		if r.Reviewer != s.Reviewer {
			continue
		}
		attempts[headKey(r.Repo, r.PR, r.Head)]++
		if s.Budget.Count > 0 && !r.StartedAt.Before(plan.IntervalStart) {
			plan.RunsInInterval++
		}
		if done && f.Status == event.RunSucceeded {
			k := headKey(r.Repo, r.PR, r.Head)
			if at := finishedAt[id]; at.After(reviewedAt[k]) {
				reviewedAt[k] = at
			}
		}
	}
	slices.SortFunc(plan.Open, func(a, b Run) int { return cmp.Or(a.StartedAt.Compare(b.StartedAt), strings.Compare(a.ID, b.ID)) })

	budgetLeft := s.Budget.Count == Unlimited || (s.Budget.Count > 0 && plan.RunsInInterval < s.Budget.Count)
	next := -1
	for i, e := range q.Waiting {
		it := Item{Entry: e, Position: i + 1, Attempts: attempts[headKey(e.Repo, e.PR, e.Head)]}
		switch {
		case slices.ContainsFunc(plan.Open, func(r Run) bool { return strings.EqualFold(r.Repo, e.Repo) && r.PR == e.PR }):
			it.State = Reviewing
		case e.Head == "":
			it.State = NoHead
		case !reviewedAt[headKey(e.Repo, e.PR, e.Head)].IsZero():
			it.State, it.ReviewedAt = Reviewed, reviewedAt[headKey(e.Repo, e.PR, e.Head)]
		case now.Before(e.LastPush.Add(s.Quiet)):
			it.State, it.QuietUntil = QuietPeriod, e.LastPush.Add(s.Quiet)
		case s.Budget.Count == 0:
			it.State = Off
		case !budgetLeft:
			it.State = OverBudget
		case len(plan.Open) > 0 || next >= 0:
			it.State = Ready
		default:
			it.State, next = Next, i
		}
		plan.Items = append(plan.Items, it)
	}
	if next >= 0 {
		plan.Next = &plan.Items[next]
	}
	return plan, nil
}

// headKey identifies a head of a pull request: one commit can head two.
func headKey(repo string, pr int, head string) string {
	return fmt.Sprintf("%s#%d@%s", strings.ToLower(repo), pr, head)
}

// Job is what a reviewer reviews.
type Job struct {
	RunID string
	Repo  string
	PR    int
	Head  string
}

// Reviewer reviews one head of a pull request.
type Reviewer interface {
	// Name is recorded with every run; only the configured reviewer's runs
	// count for the budget and as reviewed.
	Name() string
	Review(ctx context.Context, job Job) error
}

// Noop is a reviewer that reviews nothing, to see what the scheduler would do
// without spending tokens.
type Noop struct{}

// Name implements Reviewer.
func (Noop) Name() string { return "noop" }

// Review implements Reviewer.
func (Noop) Review(context.Context, Job) error { return nil }

// Scheduler starts runs, one at a time.
type Scheduler struct {
	journal  *journal.Journal
	reviewer Reviewer
	settings Settings
	versions map[string]string
	now      func() time.Time // the clock of the events (GitHub's)
	newID    func() string
	log      *slog.Logger
}

// New returns a scheduler. versions are recorded with every run, e.g.
// {"vidan": "v0.1.0"}; now is the clock the events are recorded with.
func New(j *journal.Journal, reviewer Reviewer, s Settings, versions map[string]string, now func() time.Time, log *slog.Logger) *Scheduler {
	s.Reviewer = reviewer.Name()
	return &Scheduler{
		journal: j, reviewer: reviewer, settings: s, versions: versions, now: now, log: log,
		newID: func() string { return ulid.Make().String() },
	}
}

// Settings returns the settings the scheduler runs with.
func (s *Scheduler) Settings() Settings { return s.settings }

// Load reads the journal and computes the plan. me is the login of the account
// vidan watches GitHub as.
func Load(ctx context.Context, j *journal.Journal, rules queue.Rules, me string, s Settings, now time.Time) (Plan, error) {
	evs, err := j.Read(ctx, journal.Query{ExcludeTypes: event.ReportTypes})
	if err != nil {
		return Plan{}, err
	}
	q, err := queue.Build(evs, rules, me, now)
	if err != nil {
		return Plan{}, err
	}
	return Compute(q, evs, s, now)
}

// Result is what one Tick did.
type Result struct {
	Plan      Plan // as of the start of the tick, after abandoning open runs
	Abandoned int  // open runs found and finished as abandoned
	Run       *Run // the run started, if any
	Status    string
}

// Tick starts the next run, if the plan has one, and runs the reviewer.
//
// A run open in the journal at the start of a tick has no one running it:
// runs end within the tick that starts them. Such a run was left by a crash or
// a kill, and is finished as abandoned first, so that it cannot hold the
// queue.
func (s *Scheduler) Tick(ctx context.Context, rules queue.Rules, me string) (Result, error) {
	if me == "" {
		return Result{}, errors.New("scheduler: the GitHub account is not known yet")
	}
	plan, err := Load(ctx, s.journal, rules, me, s.settings, s.now())
	if err != nil {
		return Result{}, err
	}
	var res Result
	if len(plan.Open) > 0 {
		for _, r := range plan.Open {
			if err := s.finish(ctx, r, me, event.RunFinished{HeadSHA: r.Head, Status: event.RunAbandoned}); err != nil {
				return res, err
			}
			res.Abandoned++
		}
		if plan, err = Load(ctx, s.journal, rules, me, s.settings, s.now()); err != nil {
			return res, err
		}
	}
	res.Plan = plan
	if plan.Next == nil {
		return res, nil
	}

	run, err := s.start(ctx, *plan.Next, plan, me)
	if err != nil {
		return res, err
	}
	res.Run = &run
	fin := event.RunFinished{HeadSHA: run.Head, Status: event.RunSucceeded}
	if err := s.reviewer.Review(ctx, Job{RunID: run.ID, Repo: run.Repo, PR: run.PR, Head: run.Head}); err != nil {
		fin.Status, fin.ErrorKind, fin.Error = event.RunFailed, event.ErrorReviewer, err.Error()
		if ctx.Err() != nil { // vidan is stopping: no one runs it any more
			fin.Status, fin.ErrorKind = event.RunAbandoned, event.ErrorStopped
		}
	}
	res.Status = fin.Status
	return res, s.finish(ctx, run, me, fin)
}

func (s *Scheduler) start(ctx context.Context, it Item, plan Plan, me string) (Run, error) {
	run := Run{ID: s.newID(), Repo: it.Repo, PR: it.PR, Head: it.Head, Reviewer: s.reviewer.Name(), StartedAt: s.now()}
	decision := &event.RunDecision{
		Attempt: it.Attempts + 1, Position: it.Position, LastActivity: it.LastActivity, LastPush: it.LastPush,
		Quiet: s.settings.Quiet.String(), ReviewCount: s.settings.Budget.Count, IntervalStart: plan.IntervalStart,
		RunsBefore: plan.RunsInInterval,
	}
	if s.settings.Budget.Count > 0 {
		decision.ReviewInterval = s.settings.Budget.Interval.String()
	}
	payload := event.RunStarted{HeadSHA: it.Head, Reviewer: run.Reviewer, Versions: s.versions, Decision: decision}
	ev, err := s.event(event.TypeRunStarted, run, me, it.HeadEventID, payload)
	if err != nil {
		return Run{}, err
	}
	inserted, err := s.journal.Append(ctx, ev)
	if err != nil {
		return Run{}, fmt.Errorf("start run of %s#%d: %w", run.Repo, run.PR, err)
	}
	if len(inserted) != 1 {
		return Run{}, fmt.Errorf("start run of %s#%d: run %s was not recorded", run.Repo, run.PR, run.ID)
	}
	run.EventID = inserted[0].ID
	return run, nil
}

// finish records the end of a run. It is written even when ctx has ended, so
// that a stopping daemon does not leave its run open; the first run.finished
// of a run wins.
func (s *Scheduler) finish(ctx context.Context, r Run, me string, fin event.RunFinished) error {
	ev, err := s.event(event.TypeRunFinished, r, me, r.EventID, fin)
	if err != nil {
		return err
	}
	inserted, err := s.journal.Append(context.WithoutCancel(ctx), ev)
	if err != nil {
		return fmt.Errorf("finish run %s: %w", r.ID, err)
	}
	if len(inserted) != 1 {
		s.log.Warn("run was already finished", "run", r.ID, "status", fin.Status)
	}
	return nil
}

func (s *Scheduler) event(t event.Type, r Run, me, causation string, payload any) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, err
	}
	subject := event.Subject{Repo: r.Repo, PR: r.PR, RunID: r.ID}
	return event.Event{
		DedupKey: event.DerivedKey(t, subject), Type: t, SchemaVersion: event.SchemaVersion(t),
		OccurredAt: s.now(), Subject: subject, Source: event.SourceEngine, Actor: me, Agent: event.AgentVidan,
		CausationID: causation, Data: data,
	}, nil
}

// settingsKey is the journal cursor that holds the settings of the running
// daemon, so that other commands show what it schedules with.
const settingsKey = "scheduler"

// SaveSettings records the settings the daemon schedules with.
func SaveSettings(ctx context.Context, j *journal.Journal, s Settings) error {
	value, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = j.Write(ctx, journal.Batch{Cursors: []journal.Cursor{{Key: settingsKey, Value: string(value)}}})
	return err
}

// LoadSettings returns the settings the daemon last recorded, and whether it
// recorded any.
func LoadSettings(ctx context.Context, j *journal.Journal) (Settings, bool, error) {
	value, ok, err := j.Cursor(ctx, settingsKey)
	if err != nil || !ok {
		return Settings{}, false, err
	}
	var s Settings
	if err := json.Unmarshal([]byte(value), &s); err != nil {
		return Settings{}, false, fmt.Errorf("scheduler settings: %w", err)
	}
	return s, true, nil
}
