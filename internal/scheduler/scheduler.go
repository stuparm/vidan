// Package scheduler decides when vidan reviews which pull request, and runs
// the reviewer.
//
// It takes the review queue and starts at most one run at a time: the first
// waiting pull request, in queue order, whose head vidan has not reviewed yet,
// that has been quiet since its last push, while the review budget allows.
// Every run is recorded as run.started and run.finished; run.started carries
// the inputs of the decision and what is reviewed, and the batch that
// finishes a run carries the findings and sections the reviewer reported.
//
// Money is bounded three ways: the budget (at most Count runs started in any
// Interval, counted from the journal, so a restart does not refill it), caps
// per head (MaxAttempts, MaxFailures, and the kinds that end a head at once),
// and a breaker (MaxFailuresInARow sessions failing in a row halt the
// scheduler until vidan restarts).
package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/queue"
)

// Unlimited is the budget count without a limit.
const Unlimited = -1

// Caps on one head, so that a head that fails cannot spend the budget again
// and again. They are constants, not settings: vidan queue computes with the
// settings the daemon recorded, and an older daemon recorded none of these.
const (
	// MaxAttempts is how many runs of one head the reviewer starts at most,
	// whatever their status.
	MaxAttempts = 4
	// MaxFailures is how many failed runs of one head whose session ran
	// (it took a turn or cost something) end that head.
	MaxFailures = 2
	// MaxFailuresInARow is how many failed sessions in a row halt the
	// scheduler: the environment is broken, not the pull requests.
	MaxFailuresInARow = 3
)

// terminalKinds end a head after one failed run: the same input would fail,
// and spend, the same again.
var terminalKinds = []string{event.ErrorBudget, event.ErrorTimeout, event.ErrorPrepare}

// ErrHalted is returned by Tick once the scheduler has halted.
var ErrHalted = errors.New("scheduler halted")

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
}

// State is where a waiting pull request stands for vidan.
type State string

// The states, in the order they are checked.
const (
	Reviewing   State = "reviewing"    // a run of it is open
	NoHead      State = "no head yet"  // its first push is not recorded yet
	Reviewed    State = "reviewed"     // vidan reviewed its head
	Failed      State = "failed"       // its head failed too often; it waits for a new push
	QuietPeriod State = "quiet period" // pushed less than Quiet ago
	Off         State = "off"          // the budget count is 0
	OverBudget  State = "over budget"  // ready, but the budget is spent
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
	Failures   int       // failed runs of its head whose session ran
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
	// The budget's window (the Interval up to now) and the runs the
	// reviewer started in it; zero unless the budget has a limit. NextSlot
	// is when the oldest of them leaves the window, when the budget is
	// spent.
	WindowStart, NextSlot time.Time
	RunsInWindow          int
	Open                  []Run // started and not finished, oldest first
	Next                  *Item // the run to start now, if any
}

// headStats is what the reviewer's runs say about one head.
type headStats struct {
	attempts, failures int
	terminal           bool
	reviewedAt         time.Time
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
	var inWindow []time.Time
	if s.Budget.Count > 0 {
		plan.WindowStart = now.Add(-s.Budget.Interval)
	}
	heads := make(map[string]*headStats)
	for id, r := range runs {
		f, done := finished[id]
		if !done {
			plan.Open = append(plan.Open, *r)
		}
		if r.Reviewer != s.Reviewer {
			continue
		}
		k := headKey(r.Repo, r.PR, r.Head)
		h := heads[k]
		if h == nil {
			h = &headStats{}
			heads[k] = h
		}
		h.attempts++
		if s.Budget.Count > 0 && r.StartedAt.After(plan.WindowStart) {
			inWindow = append(inWindow, r.StartedAt)
		}
		switch {
		case !done:
		case f.Status == event.RunSucceeded:
			if at := finishedAt[id]; at.After(h.reviewedAt) {
				h.reviewedAt = at
			}
		case f.Status == event.RunFailed:
			if slices.Contains(terminalKinds, f.ErrorKind) {
				h.terminal = true
			}
			if f.Turns > 0 || f.CostUSD > 0 {
				h.failures++
			}
		}
	}
	slices.SortFunc(plan.Open, func(a, b Run) int { return cmp.Or(a.StartedAt.Compare(b.StartedAt), strings.Compare(a.ID, b.ID)) })
	plan.RunsInWindow = len(inWindow)

	budgetLeft := s.Budget.Count == Unlimited || (s.Budget.Count > 0 && plan.RunsInWindow < s.Budget.Count)
	if s.Budget.Count > 0 && !budgetLeft {
		slices.SortFunc(inWindow, func(a, b time.Time) int { return a.Compare(b) })
		plan.NextSlot = inWindow[len(inWindow)-s.Budget.Count].Add(s.Budget.Interval)
	}
	next := -1
	for i, e := range q.Waiting {
		it := Item{Entry: e, Position: i + 1}
		h := heads[headKey(e.Repo, e.PR, e.Head)]
		if h == nil {
			h = &headStats{}
		}
		it.Attempts, it.Failures = h.attempts, h.failures
		switch {
		case slices.ContainsFunc(plan.Open, func(r Run) bool { return strings.EqualFold(r.Repo, e.Repo) && r.PR == e.PR }):
			it.State = Reviewing
		case e.Head == "":
			it.State = NoHead
		case !h.reviewedAt.IsZero():
			it.State, it.ReviewedAt = Reviewed, h.reviewedAt
		case h.terminal || h.failures >= MaxFailures || h.attempts >= MaxAttempts:
			it.State = Failed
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
	RunID     string // proposed; Prepare may change it
	Repo      string
	PR        int
	Head      string
	StartedAt time.Time // the run's start, to the second
}

// PrepareStatus is what Prepare found.
type PrepareStatus int

const (
	// CanRun: the run can start.
	CanRun PrepareStatus = iota
	// NotNow: nothing is recorded and no budget is spent; the pull request
	// is tried again at a later tick. For example its head moved, or GitHub
	// did not answer.
	NotNow
	// Unreviewable: the head cannot be reviewed, for example its diff is
	// over the limit. The run is recorded as failed (ErrorPrepare), which
	// ends the head.
	Unreviewable
)

// Prepared is a run a reviewer prepared, or why it could not.
type Prepared struct {
	Status PrepareStatus
	Err    error // why NotNow or Unreviewable
	// Blocked, with NotNow, says that no pull request can be prepared now
	// (for example the CLI's login expired), so the tick tries no other.
	Blocked bool
	RunID   string // the run's final ID, when the reviewer changed it
	// Review and Versions are recorded in run.started.
	Review   *event.RunReview
	Versions map[string]string
	// Session is the reviewer's own state, for Review and Close.
	Session any
}

// Outcome is what a run ended with. The scheduler records it in one batch:
// the findings, the sections and run.finished.
type Outcome struct {
	Finished event.RunFinished // HeadSHA is set by the scheduler
	Findings []event.Finding
	Sections []event.Section
}

// Reviewer reviews one head of a pull request.
type Reviewer interface {
	// Name is recorded with every run; only the configured reviewer's runs
	// count for the budget and as reviewed.
	Name() string
	// Prepare readies a run of job: it never records anything.
	Prepare(ctx context.Context, job Job) Prepared
	// Review runs a prepared run to its end and releases what Prepare
	// holds. A failure is an Outcome with a failed status, not an error.
	Review(ctx context.Context, job Job, p Prepared) Outcome
	// Close releases what Prepare holds, for a run that never started.
	Close(p Prepared)
}

// Noop is a reviewer that reviews nothing, to see what the scheduler would do
// without spending tokens.
type Noop struct{}

// Name implements Reviewer.
func (Noop) Name() string { return "noop" }

// Prepare implements Reviewer.
func (Noop) Prepare(context.Context, Job) Prepared { return Prepared{Status: CanRun} }

// Review implements Reviewer.
func (Noop) Review(context.Context, Job, Prepared) Outcome {
	return Outcome{Finished: event.RunFinished{Status: event.RunSucceeded}}
}

// Close implements Reviewer.
func (Noop) Close(Prepared) {}

// Scheduler starts runs, one at a time.
type Scheduler struct {
	journal  *journal.Journal
	reviewer Reviewer
	settings Settings
	versions map[string]string
	now      func() time.Time // the clock of the events (GitHub's)
	newID    func(repo string, pr int, head string, at time.Time) string
	log      *slog.Logger

	failedInARow int
	halted       error
}

// New returns a scheduler. versions are recorded with every run, e.g.
// {"vidan": "v0.1.0"}; now is the clock the events are recorded with; newID
// names a run.
func New(j *journal.Journal, reviewer Reviewer, s Settings, versions map[string]string, now func() time.Time,
	newID func(repo string, pr int, head string, at time.Time) string, log *slog.Logger) *Scheduler {
	s.Reviewer = reviewer.Name()
	return &Scheduler{journal: j, reviewer: reviewer, settings: s, versions: versions, now: now, newID: newID, log: log}
}

// Settings returns the settings the scheduler runs with.
func (s *Scheduler) Settings() Settings { return s.settings }

// Load reads the journal and computes the plan. me is the login of the account
// vidan watches GitHub as.
func Load(ctx context.Context, j *journal.Journal, rules queue.Rules, me string, s Settings, now time.Time) (Plan, error) {
	evs, err := j.Read(ctx, journal.Query{ExcludeTypes: event.ReviewLaneSkips})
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
	Outcome   *Outcome // what the run ended with, when one ran
	// Blocked says why no review can start until something is fixed, such
	// as the CLI's login; nil when nothing blocks.
	Blocked error
}

// Halted returns why the scheduler halted, nil while it runs. The tick that
// halts it returns no error: check Halted after every Tick.
func (s *Scheduler) Halted() error { return s.halted }

// Tick starts the next run, if the plan has one, and runs the reviewer.
//
// A run open in the journal at the start of a tick has no one running it:
// runs end within the tick that starts them. Such a run was left by a crash or
// a kill, and is finished as abandoned first, so that it cannot hold the
// queue.
//
// The tick prepares the waiting pull requests in queue order until one is
// ready or can never be reviewed; one that cannot be prepared now is skipped
// without spending anything. Once halted, Tick returns ErrHalted.
func (s *Scheduler) Tick(ctx context.Context, rules queue.Rules, me string) (Result, error) {
	if s.halted != nil {
		return Result{}, s.halted
	}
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

	for _, it := range plan.Items[plan.Next.Position-1:] {
		if it.State != Next && it.State != Ready {
			continue
		}
		if ctx.Err() != nil {
			return res, nil
		}
		at := s.now().UTC().Truncate(time.Second)
		job := Job{RunID: s.newID(it.Repo, it.PR, it.Head, at), Repo: it.Repo, PR: it.PR, Head: it.Head, StartedAt: at}
		p := s.reviewer.Prepare(ctx, job)
		if p.RunID != "" {
			job.RunID = p.RunID
		}
		switch p.Status {
		case NotNow:
			if p.Blocked { // nothing can be reviewed until this is fixed
				s.log.Error("reviews blocked", "reason", errText(p.Err))
				res.Blocked = errors.New(errText(p.Err))
				return res, nil
			}
			s.log.Info("review not now", "pr", fmt.Sprintf("%s#%d", it.Repo, it.PR), "head", it.Head, "reason", errText(p.Err))
			continue
		case Unreviewable:
			run, err := s.start(ctx, it, plan, me, job, p)
			if err != nil {
				return res, err
			}
			res.Run, res.Status = &run, event.RunFailed
			fin := event.RunFinished{HeadSHA: run.Head, Status: event.RunFailed, ErrorKind: event.ErrorPrepare, Error: errText(p.Err)}
			res.Outcome = &Outcome{Finished: fin}
			return res, s.finish(ctx, run, me, fin)
		}

		run, err := s.start(ctx, it, plan, me, job, p)
		if err != nil {
			s.reviewer.Close(p)
			return res, err
		}
		res.Run = &run
		s.log.Info("review started", "pr", fmt.Sprintf("%s#%d", run.Repo, run.PR), "head", run.Head, "run", run.ID)
		out := s.reviewer.Review(ctx, job, p)
		fin := &out.Finished
		fin.HeadSHA = run.Head
		if fin.Status == "" {
			fin.Status, fin.ErrorKind, fin.Error = event.RunFailed, event.ErrorReviewer, "the reviewer reported no status"
		}
		if ctx.Err() != nil && fin.Status != event.RunSucceeded { // vidan is stopping: no one runs it any more
			fin.Status, fin.ErrorKind = event.RunAbandoned, event.ErrorStopped
		}
		res.Status, res.Outcome = fin.Status, &out
		switch fin.Status {
		case event.RunSucceeded:
			s.failedInARow = 0
		case event.RunFailed:
			s.failedInARow++
		}
		err = s.finishOutcome(ctx, run, me, out)
		if s.failedInARow >= MaxFailuresInARow && s.halted == nil {
			s.halted = fmt.Errorf("%w: %d reviews failed in a row (the last: %s); fix the cause and restart vidan",
				ErrHalted, s.failedInARow, fin.Error)
		}
		return res, err
	}
	return res, nil
}

func (s *Scheduler) start(ctx context.Context, it Item, plan Plan, me string, job Job, p Prepared) (Run, error) {
	run := Run{ID: job.RunID, Repo: it.Repo, PR: it.PR, Head: it.Head, Reviewer: s.reviewer.Name(), StartedAt: job.StartedAt}
	decision := &event.RunDecision{
		Attempt: it.Attempts + 1, Position: it.Position, LastActivity: it.LastActivity, LastPush: it.LastPush,
		Quiet: s.settings.Quiet.String(), ReviewCount: s.settings.Budget.Count, IntervalStart: plan.WindowStart,
		RunsBefore: plan.RunsInWindow,
	}
	if s.settings.Budget.Count > 0 {
		decision.ReviewInterval = s.settings.Budget.Interval.String()
	}
	versions := maps.Clone(s.versions)
	if versions == nil {
		versions = map[string]string{}
	}
	maps.Copy(versions, p.Versions)
	payload := event.RunStarted{HeadSHA: it.Head, Reviewer: run.Reviewer, Versions: versions, Decision: decision, Review: p.Review}
	ev, err := s.event(event.TypeRunStarted, run.subject(), event.SourceEngine, me, it.HeadEventID, run.StartedAt, payload)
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
	ev, err := s.event(event.TypeRunFinished, r.subject(), event.SourceEngine, me, r.EventID, s.now(), fin)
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

// finishAttempts is how many times the batch that finishes a run is tried
// before run.finished is written alone.
const finishAttempts = 3

// finishOutcome records a run that ran: its findings, its sections and
// run.finished, in one batch, whatever ctx says. If the batch cannot be
// written, run.finished is written alone, so that a paid run is never left
// open. If its run.finished is not inserted, another process finished the
// run: the scheduler halts, since two processes are scheduling.
func (s *Scheduler) finishOutcome(ctx context.Context, r Run, me string, out Outcome) error {
	ctx = context.WithoutCancel(ctx)
	at := s.now()
	var evs []event.Event
	for i, f := range out.Findings {
		subject := r.subject()
		subject.FindingID = event.FindingID(r.ID, i+1)
		ev, err := s.event(event.TypeFindingReported, subject, event.SourceReviewer, me, r.EventID, at,
			event.FindingReported{HeadSHA: r.Head, Finding: f})
		if err != nil {
			return err
		}
		evs = append(evs, ev)
	}
	for i, sec := range out.Sections {
		ev, err := s.event(event.TypeSectionReported, r.subject(), event.SourceReviewer, me, r.EventID, at, sec, strconv.Itoa(i+1))
		if err != nil {
			return err
		}
		evs = append(evs, ev)
	}
	fin, err := s.event(event.TypeRunFinished, r.subject(), event.SourceEngine, me, r.EventID, at, out.Finished)
	if err != nil {
		return err
	}
	evs = append(evs, fin)

	var inserted []event.Event
	var writeErr error
	for attempt := range finishAttempts {
		if inserted, writeErr = s.journal.Write(ctx, journal.Batch{Events: evs}); writeErr == nil {
			break
		}
		if attempt < finishAttempts-1 {
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
		}
	}
	if writeErr != nil {
		alone := out.Finished
		alone.Status, alone.ErrorKind = event.RunFailed, event.ErrorVidan
		alone.Error = "recording the run: " + writeErr.Error()
		alone.Rejected, alone.NotChecked = nil, nil
		if err := s.finish(ctx, r, me, alone); err != nil {
			return fmt.Errorf("finish run %s: %w", r.ID, errors.Join(writeErr, err))
		}
		return fmt.Errorf("finish run %s: its findings were not recorded: %w", r.ID, writeErr)
	}
	if !slices.ContainsFunc(inserted, func(e event.Event) bool { return e.Type == event.TypeRunFinished }) {
		s.halted = fmt.Errorf("%w: run %s was already finished by another process; only one vidan may schedule", ErrHalted, r.ID)
		return s.halted
	}
	return nil
}

func (r Run) subject() event.Subject { return event.Subject{Repo: r.Repo, PR: r.PR, RunID: r.ID} }

func (s *Scheduler) event(t event.Type, subject event.Subject, source event.Source, me, causation string, at time.Time,
	payload any, parts ...string) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		DedupKey: event.DerivedKey(t, subject, parts...), Type: t, SchemaVersion: event.SchemaVersion(t),
		OccurredAt: at, Subject: subject, Source: source, Actor: me, Agent: event.AgentVidan,
		CausationID: causation, Data: data,
	}, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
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
