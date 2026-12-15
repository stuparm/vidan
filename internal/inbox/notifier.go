package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
)

// The kinds of vidan's own notifications.
const (
	KindReviewPosted   = "review.posted"    // the daemon posted a review on its pull request
	KindReviewDone     = "review.done"      // the daemon reviewed a pull request; the review is not posted (yet)
	KindReviewFailed   = "review.failed"    // a daemon review failed
	KindPostFailed     = "post.failed"      // a review could not be posted
	KindReviewsHalted  = "reviews.halted"   // the scheduler stopped starting reviews
	KindReviewsBlocked = "reviews.blocked"  // no review can start until something is fixed
	KindVidan          = "vidan"            // about vidan itself, such as a restart it needs
	KindSourcesFailing = "sources.failing"  // a source's polls keep failing
	KindReviewAsked    = "review.asked"     // an ask for a review was accepted; the review follows
	KindAskEnded       = "review.ask_ended" // an ask ended without a review of its own (docs/asks.md)

	KindGitHubUnreachable   = "github.unreachable"    // GitHub has not answered for a while, the machine awake
	KindPipelinesOverBudget = "pipelines.over_budget" // a pipeline's budget is spent: groups get no job for now
	KindVidanError          = "vidan.error"           // vidan logged an error: something in vidan itself went wrong
)

// cursorKey is the journal cursor holding the seq up to which the notifier
// has turned facts into notifications.
const cursorKey = "inbox:seq"

// StartCursor sets the notifier's cursor to the journal's last seq when it
// is not set yet, so that a first start does not notify about the past.
func StartCursor(ctx context.Context, j *journal.Journal) error {
	if _, ok, err := j.Cursor(ctx, cursorKey); err != nil || ok {
		return err
	}
	last, err := LastSeq(ctx, j)
	if err != nil {
		return err
	}
	_, err = j.Write(ctx, journal.Batch{Cursors: []journal.Cursor{{Key: cursorKey, Value: strconv.FormatInt(last, 10)}}})
	return err
}

// Notifier turns the daemon's facts into notifications:
//   - a review run that succeeded: review.done, unless its comment was posted
//     in the meantime;
//   - a comment posted with a review: review.posted;
//   - a review run that failed: review.failed.
//
// An abandoned run (vidan was stopped or killed) does not notify: the daemon
// reviews the head again. Facts from the command line (one-shot reviews,
// posts by hand) never notify: the user saw them happen. A success clears the
// pull request's older review notifications, and a failure its older
// failures, so that the inbox holds one line per pull request.
//
// The notifier reads the run's own events, not the review tables, so it
// takes no lock to read and works next to a vidan of another version. A fact
// it cannot read is logged and skipped: one bad event never stops the inbox.
type Notifier struct {
	Journal *journal.Journal
	Log     *slog.Logger // nil logs nothing
}

// Pass turns the facts recorded since the last pass into notifications, and
// writes them with the moved cursor in one batch, so that a crash neither
// loses nor repeats one. It returns how many notifications it added.
func (n *Notifier) Pass(ctx context.Context, now time.Time) (int, error) {
	value, ok, err := n.Journal.Cursor(ctx, cursorKey)
	if err != nil || !ok {
		return 0, err
	}
	after, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("journal cursor %s %q: %w", cursorKey, value, err)
	}
	facts, err := n.Journal.Read(ctx, journal.Query{AfterSeq: after,
		Types: []event.Type{event.TypeRunFinished, event.TypeCommentPosted, event.TypeClosed, event.TypeMerged}})
	if err != nil || len(facts) == 0 {
		return 0, err
	}
	open, err := Load(ctx, n.Journal, false)
	if err != nil {
		return 0, err
	}
	// Runs whose comment is among these facts notify once, as posted; and
	// a run the poster could not post is told by its post.failed line,
	// which says why (the poster's pass runs before this one): its review
	// line is not added, but still clears what it would have.
	posted := make(map[string]bool)
	for _, e := range facts {
		if e.Type == event.TypeCommentPosted && e.Source == event.SourceEngine {
			posted[e.Subject.RunID] = true
		}
	}
	notPosted := make(map[string]bool)
	for _, old := range open {
		if old.Kind == KindPostFailed && old.Source == event.SourceEngine && old.RunID != "" {
			notPosted[old.RunID] = true
		}
	}

	var batch journal.Batch
	dismissed := make(map[string]bool)
	for _, e := range facts {
		if e.Type == event.TypeClosed || e.Type == event.TypeMerged {
			// An ask still waiting for its review ends with its pull request.
			for _, old := range open {
				// A close from before the ask (the first tracking pass of a
				// pull request records its whole history) ends nothing.
				if dismissed[old.ID] || old.Kind != KindReviewAsked || old.Source != event.SourceEngine ||
					old.PR != e.Subject.PR || !strings.EqualFold(old.Repo, e.Subject.Repo) || e.OccurredAt.Before(old.At) {
					continue
				}
				evs, err := askEnded(old, "closed before its review", now)
				if err != nil {
					return 0, err
				}
				batch.Events = append(batch.Events, evs...)
				dismissed[old.ID] = true
			}
			continue
		}
		if e.Source != event.SourceEngine || e.Subject.RunID == "" {
			continue
		}
		if e.Type == event.TypeRunFinished && posted[e.Subject.RunID] {
			continue
		}
		told := e.Type == event.TypeRunFinished && notPosted[e.Subject.RunID]
		note, ok, err := n.notification(ctx, e)
		if err != nil {
			n.log().Warn("a fact could not be turned into a notification; skipped", "seq", e.Seq, "type", e.Type, "err", err)
			continue
		}
		if !ok {
			continue
		}
		// Stamped with when the fact happened, so that one caught up after a
		// restart shows its real age.
		ev, id, err := NewEvent(note, Engine, e.OccurredAt)
		if err != nil {
			n.log().Warn("a notification could not be built; skipped", "seq", e.Seq, "type", e.Type, "err", err)
			continue
		}
		for _, old := range open {
			if dismissed[old.ID] || !supersedes(note, old) || (told && old.Kind == KindPostFailed && old.RunID == e.Subject.RunID) {
				continue
			}
			d, err := DismissEvent(old.ID, "superseded by a newer notification of the pull request", Engine, now)
			if err != nil {
				return 0, err
			}
			batch.Events = append(batch.Events, d)
			dismissed[old.ID] = true
		}
		if told {
			continue
		}
		batch.Events = append(batch.Events, ev)
		// What this pass adds can be superseded later in the same pass.
		open = append(open, Item{ID: id, Kind: note.Kind, Repo: note.Repo, PR: note.PR, Source: event.SourceEngine})
	}
	batch.Cursors = []journal.Cursor{{Key: cursorKey, Value: strconv.FormatInt(facts[len(facts)-1].Seq, 10)}}
	inserted, err := n.Journal.Write(ctx, batch)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, e := range inserted {
		if e.Type == event.TypeNotificationCreated {
			added++
		}
	}
	return added, nil
}

func (n *Notifier) log() *slog.Logger {
	if n.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return n.Log
}

// supersedes reports whether the new notification makes the open one
// obsolete: both are vidan's, about the same pull request, and the new one
// is a success (which clears every older review notification) or a failure
// (which clears only older failures).
func supersedes(newer Notification, old Item) bool {
	if old.Source != event.SourceEngine || old.PR == 0 || old.PR != newer.PR || !strings.EqualFold(old.Repo, newer.Repo) {
		return false
	}
	switch newer.Kind {
	case KindReviewDone, KindReviewPosted:
		return old.Kind == KindReviewDone || old.Kind == KindReviewPosted || old.Kind == KindReviewFailed || old.Kind == KindPostFailed ||
			old.Kind == KindReviewAsked || old.Kind == KindAskEnded
	case KindReviewFailed:
		return old.Kind == KindReviewFailed || old.Kind == KindReviewAsked
	}
	return false
}

// askEnded dismisses the notification of an ask that waited for its review,
// and adds one that tells why it ended without one.
func askEnded(old Item, why string, now time.Time) ([]event.Event, error) {
	d, err := DismissEvent(old.ID, why, Engine, now)
	if err != nil {
		return nil, err
	}
	ev, _, err := NewEvent(Notification{Kind: KindAskEnded, Title: old.Title + " · " + why, Body: old.Body,
		URL: old.URL, Repo: old.Repo, PR: old.PR, Key: "ended:" + old.ID}, Engine, now)
	if err != nil {
		return nil, err
	}
	return []event.Event{d, ev}, nil
}

// notification is the notification a fact gives, if any.
func (n *Notifier) notification(ctx context.Context, e event.Event) (Notification, bool, error) {
	r, err := runReport(ctx, n.Journal, e.Subject)
	if err != nil {
		return Notification{}, false, err
	}
	if r.Reviewer == "noop" {
		return Notification{}, false, nil
	}
	note := Notification{Repo: r.Repo, PR: r.Number, RunID: r.RunID, URL: PRURL(r), Key: "run:" + r.RunID}
	switch e.Type {
	case event.TypeCommentPosted:
		var c event.CommentPosted
		if err := json.Unmarshal(e.Data, &c); err != nil {
			return Notification{}, false, err
		}
		note.Kind, note.Key = KindReviewPosted, "comment:"+e.ID
		note.Title, note.Body = ReviewTitle(r, Findings(r)), ReviewBody(r)
		if CheckURL(c.URL) == nil {
			note.URL = c.URL
		}
		return note, true, nil
	case event.TypeRunFinished:
		var f event.RunFinished
		if err := json.Unmarshal(e.Data, &f); err != nil {
			return Notification{}, false, err
		}
		switch f.Status {
		case event.RunSucceeded:
			note.Kind = KindReviewDone
			note.Title, note.Body = ReviewTitle(r, Findings(r)), ReviewBody(r)
			return note, true, nil
		case event.RunFailed:
			reason := f.ErrorKind
			if reason == "" {
				reason = f.Status
			}
			note.Kind = KindReviewFailed
			note.Title, note.Body = ReviewTitle(r, "failed: "+reason), f.Error
			return note, true, nil
		}
	}
	return Notification{}, false, nil // abandoned or cancelled: the head is reviewed again
}

// runReport reads what a notification says about a run straight from the
// run's events: its reviewer, the pull request's title and URL (from the run,
// else from the pull request's discovery), its findings and how it ended.
func runReport(ctx context.Context, j *journal.Journal, s event.Subject) (reviewer.Report, error) {
	r := reviewer.Report{RunID: s.RunID, Repo: s.Repo, Number: s.PR}
	if s.Repo == "" || s.PR == 0 {
		return r, fmt.Errorf("run %s has no pull request", s.RunID)
	}
	evs, err := j.Read(ctx, journal.Query{Repo: s.Repo, PR: s.PR,
		Types: []event.Type{event.TypePRDiscovered, event.TypeRunStarted, event.TypeFindingReported, event.TypeRunFinished}})
	if err != nil {
		return r, err
	}
	started := false
	var discovered event.PRDiscovered
	for _, e := range evs {
		switch {
		case e.Type == event.TypePRDiscovered:
			_ = json.Unmarshal(e.Data, &discovered) // a fallback only
		case e.Subject.RunID != s.RunID:
		case e.Type == event.TypeRunStarted:
			var p event.RunStarted
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return r, fmt.Errorf("run.started: %w", err)
			}
			started = true
			r.Reviewer, r.HeadSHA = p.Reviewer, p.HeadSHA
			if p.Review != nil {
				r.Title, r.URL = p.Review.Title, p.Review.URL
			}
		case e.Type == event.TypeFindingReported:
			var f event.FindingReported
			if err := json.Unmarshal(e.Data, &f); err != nil {
				return r, fmt.Errorf("finding.reported: %w", err)
			}
			r.Findings = append(r.Findings, f.Finding)
		case e.Type == event.TypeRunFinished && r.Status == "": // the first one wins
			var f event.RunFinished
			if err := json.Unmarshal(e.Data, &f); err != nil {
				return r, fmt.Errorf("run.finished: %w", err)
			}
			r.Status, r.ErrorKind, r.Error, r.Summary = f.Status, f.ErrorKind, f.Error, f.Summary
		}
	}
	if !started {
		return r, fmt.Errorf("run %s has no run.started", s.RunID)
	}
	if r.Title == "" {
		r.Title = discovered.Title
	}
	if r.URL == "" {
		r.URL = discovered.URL
	}
	return r, nil
}

// ReviewTitle is the title of a notification about r: the pull request,
// what happened, and the pull request's title.
func ReviewTitle(r reviewer.Report, what string) string {
	name := r.Repo
	if _, after, ok := strings.Cut(name, "/"); ok {
		name = after
	}
	title := name + " " + what
	if r.Number > 0 {
		title = fmt.Sprintf("%s#%d %s", name, r.Number, what)
	}
	if t := OneLine(r.Title); t != "" {
		title += " · " + t
	}
	return title
}

// PRURL is the pull request's web address: as recorded, else built from its
// repository and number.
func PRURL(r reviewer.Report) string {
	if CheckURL(r.URL) == nil {
		return r.URL
	}
	if r.Repo != "" && r.Number > 0 {
		return fmt.Sprintf("https://github.com/%s/pull/%d", r.Repo, r.Number)
	}
	return ""
}

// Findings says how many findings r has, in words.
func Findings(r reviewer.Report) string {
	switch len(r.Findings) {
	case 0:
		return "no findings"
	case 1:
		return "1 finding"
	}
	return fmt.Sprintf("%d findings", len(r.Findings))
}

// ReviewBody is a review's summary and one line per finding.
func ReviewBody(r reviewer.Report) string {
	var b strings.Builder
	if s := strings.TrimSpace(r.Summary); s != "" {
		b.WriteString(s)
		b.WriteString("\n")
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "\n%s %s (%s:%d)", f.Severity, OneLine(f.Title), f.Path, f.LineStart)
	}
	return b.String()
}

// ClearDaemonNotes clears the open notifications an earlier daemon added
// about itself (halted, blocked, a restart it needed, a failing source,
// GitHub not answering): a new daemon starts fresh, and says so again if the
// cause is still there. It returns how many it cleared.
func ClearDaemonNotes(ctx context.Context, j *journal.Journal, at time.Time) (int, error) {
	open, err := Load(ctx, j, false)
	if err != nil {
		return 0, err
	}
	var evs []event.Event
	for _, it := range open {
		if it.Source != event.SourceEngine {
			continue
		}
		switch it.Kind {
		case KindReviewsHalted, KindReviewsBlocked, KindVidan, KindSourcesFailing, KindGitHubUnreachable:
			d, err := DismissEvent(it.ID, "vidan run restarted", Engine, at)
			if err != nil {
				return 0, err
			}
			evs = append(evs, d)
		}
	}
	inserted, err := j.Append(ctx, evs...)
	return len(inserted), err
}
