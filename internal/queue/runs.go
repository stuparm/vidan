package queue

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
)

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
)

// TerminalKinds end a head after one failed run: the same input would fail,
// and spend, the same again.
var TerminalKinds = []string{event.ErrorBudget, event.ErrorTimeout, event.ErrorPrepare}

// Run is a review run the journal records: its run.started and the first
// run.finished.
type Run struct {
	ID        string
	Repo      string
	PR        int
	Head      string
	Reviewer  string
	StartedAt time.Time
	EventID   string // of its run.started
	Seq       int64  // of its run.started
	// Finished is the first run.finished, nil while the run is open.
	Finished   *event.RunFinished
	FinishedAt time.Time
}

// Runs reads the runs in events, by ID. Runs of one-shot reviews (Source cli)
// are left out: they are never open, and one may have reviewed with only some
// of the skills or as of another time, so it neither marks a head as reviewed
// nor uses the budget.
func Runs(events []event.Event) (map[string]*Run, error) {
	runs := make(map[string]*Run)
	finished := make(map[string]event.Event)
	for _, e := range events {
		if e.Source == event.SourceCLI {
			continue
		}
		switch e.Type {
		case event.TypeRunStarted:
			var p event.RunStarted
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return nil, fmt.Errorf("seq %d (%s): %w", e.Seq, e.Type, err)
			}
			runs[e.Subject.RunID] = &Run{
				ID: e.Subject.RunID, Repo: e.Subject.Repo, PR: e.Subject.PR, Head: p.HeadSHA,
				Reviewer: p.Reviewer, StartedAt: e.OccurredAt, EventID: e.ID, Seq: e.Seq,
			}
		case event.TypeRunFinished:
			if f, done := finished[e.Subject.RunID]; !done || e.Seq < f.Seq { // the first one wins
				finished[e.Subject.RunID] = e
			}
		}
	}
	for id, e := range finished {
		r := runs[id]
		if r == nil {
			continue
		}
		var p event.RunFinished
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return nil, fmt.Errorf("seq %d (%s): %w", e.Seq, e.Type, err)
		}
		r.Finished, r.FinishedAt = &p, e.OccurredAt
	}
	return runs, nil
}

// Succeeded reports whether the run finished as a success.
func (r *Run) Succeeded() bool { return r.Finished != nil && r.Finished.Status == event.RunSucceeded }

// HeadRuns is what the reviewer's runs say about one head.
type HeadRuns struct {
	Attempts, Failures int
	Terminal           bool
	// ReviewedAt is when its latest succeeded run finished, and ReviewedBy
	// that run; zero while no run succeeded.
	ReviewedAt time.Time
	ReviewedBy string
	// LastSeq is the run.started seq of its latest run.
	LastSeq int64
}

// Failed reports whether the head failed too often to be tried again.
func (h HeadRuns) Failed() bool {
	return h.Terminal || h.Failures >= MaxFailures || h.Attempts >= MaxAttempts
}

// Heads folds the runs of reviewer by head (see HeadKey). Other reviewers'
// runs do not count.
func Heads(runs map[string]*Run, reviewer string) map[string]*HeadRuns {
	heads := make(map[string]*HeadRuns)
	for _, r := range runs {
		if r.Reviewer != reviewer {
			continue
		}
		k := HeadKey(r.Repo, r.PR, r.Head)
		h := heads[k]
		if h == nil {
			h = &HeadRuns{}
			heads[k] = h
		}
		h.Attempts++
		h.LastSeq = max(h.LastSeq, r.Seq)
		switch f := r.Finished; {
		case f == nil:
		case f.Status == event.RunSucceeded:
			if r.FinishedAt.After(h.ReviewedAt) {
				h.ReviewedAt, h.ReviewedBy = r.FinishedAt, r.ID
			}
		case f.Status == event.RunFailed:
			if slices.Contains(TerminalKinds, f.ErrorKind) {
				h.Terminal = true
			}
			if f.Turns > 0 || f.CostUSD > 0 {
				h.Failures++
			}
		}
	}
	return heads
}

// HeadKey identifies a head of a pull request: one commit can head two.
func HeadKey(repo string, pr int, head string) string {
	return fmt.Sprintf("%s#%d@%s", strings.ToLower(repo), pr, head)
}
