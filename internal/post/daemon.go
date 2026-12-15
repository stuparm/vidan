package post

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
)

// cursorPrefix starts the journal cursor of each repository, which holds
// where the daemon's posting stands: "off", or the seq after which its
// reviews are posted (every run up to it is settled).
const cursorPrefix = "post:"

// askCursorPrefix starts the second cursor of each repository: "off", or the
// seq of pr.review_asked after which the asks are settled. An ask on a head
// reviewed before it gets that review posted (docs/asks.md).
const askCursorPrefix = "post-asks:"

const cursorOff = "off"

// maxAttempts is how often a run is tried before a failure that neither is
// permanent nor clears settles it.
const maxAttempts = 5

// StartCursors sets, as the daemon starts, each repository's posting cursors
// (runs and asks, each on its own): "off" for one that does not post, so that
// turning posting on later never posts the reviews of the time it was off;
// and for one that posts but was off (or new, or from before a cursor
// existed), the journal's last seq, so that only reviews and asks from now on
// are posted. A posting repository keeps its cursors across restarts, which
// posts a review whose post a stop or crash cut off. No daemon run is open
// across a start, so no run can fall below the cursor unposted.
func StartCursors(ctx context.Context, j *journal.Journal, repos, posting []string) error {
	on := map[string]bool{}
	for _, r := range posting {
		on[r] = true
	}
	last, err := lastSeq(ctx, j)
	if err != nil {
		return err
	}
	var cursors []journal.Cursor
	for _, repo := range repos {
		for _, key := range []string{cursorPrefix + repo, askCursorPrefix + repo} {
			value, ok, err := j.Cursor(ctx, key)
			if err != nil {
				return err
			}
			switch {
			case !on[repo] && value != cursorOff:
				cursors = append(cursors, journal.Cursor{Key: key, Value: cursorOff})
			case on[repo] && (!ok || value == cursorOff):
				cursors = append(cursors, journal.Cursor{Key: key, Value: strconv.FormatInt(last, 10)})
			}
		}
	}
	if len(cursors) == 0 {
		return nil
	}
	_, err = j.Write(ctx, journal.Batch{Cursors: cursors})
	return err
}

func lastSeq(ctx context.Context, j *journal.Journal) (int64, error) {
	var seq int64
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&seq)
	})
	return seq, err
}

// Daemon posts the reviews the daemon ran, for the repositories with
// review.post. Each pass walks a repository's succeeded runs after its
// cursor in seq order and moves the cursor past every run it settles: posted,
// already posted, refused, a permanent error, or maxAttempts failures. A
// rate limit or any other failure stops the repository's walk, so the next
// pass starts from that run.
//
// A run that answers an ask is posted whoever wrote the pull request, and
// one that cannot be posted is told in the inbox, so that an ask never ends
// in silence. Then the pass walks the repository's asks after their own
// cursor: an ask on a head reviewed before it gets that review posted (the
// run walk saw it before the ask, and refused it if the pull request is
// someone else's). Both walks may reach one run; a head gets one comment.
type Daemon struct {
	GitHub   GitHub
	Journal  *journal.Journal
	Repos    []string // the repositories that post
	Reviewer string   // the configured reviewer, whose runs are posted
	Header   string   // review.comment_header
	StateDir string
	Log      *slog.Logger
	Now      func() time.Time

	attempts  map[string]int // run ID or ask -> failed attempts in this process
	notBefore time.Time      // a rate limit's end
}

// Pass posts what is due. login is the token's account. It returns an error
// only when the journal fails; a failed post is logged.
func (d *Daemon) Pass(ctx context.Context, login string) error {
	if ctx.Err() != nil || login == "" || d.now().Before(d.notBefore) {
		return nil
	}
	if err := reviews.Sync(ctx, d.Journal); err != nil {
		return err
	}
	for _, repo := range d.Repos {
		stop, err := d.passRepo(ctx, repo, login)
		if err != nil || stop {
			return err
		}
	}
	return nil
}

// step is where a walk stands after one due review.
type step int

const (
	settled  step = iota // the review is settled: the walk goes on
	stopRepo             // this repository's walk ends; the next pass tries again
	stopPass             // the whole pass ends (a rate limit, the lock held, vidan stopping)
)

// passRepo walks repo's due runs, then its asks; stop says the whole pass
// must end.
func (d *Daemon) passRepo(ctx context.Context, repo, login string) (stop bool, err error) {
	st, err := d.passRuns(ctx, repo, login)
	if err != nil || st != settled {
		return st == stopPass, err
	}
	st, err = d.passAsks(ctx, repo, login)
	return st == stopPass, err
}

// cursorAt reads a posting cursor; on is false while it is missing or off.
func (d *Daemon) cursorAt(ctx context.Context, key string) (after int64, on bool, err error) {
	value, ok, err := d.Journal.Cursor(ctx, key)
	if err != nil || !ok || value == cursorOff {
		return 0, false, err
	}
	after, err = strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("journal cursor %s %q: %w", key, value, err)
	}
	return after, true, nil
}

// passRuns walks repo's succeeded runs after its cursor.
func (d *Daemon) passRuns(ctx context.Context, repo, login string) (step, error) {
	key := cursorPrefix + repo
	after, on, err := d.cursorAt(ctx, key)
	if err != nil || !on {
		return settled, err
	}
	runs, err := reviews.SucceededEngineRuns(ctx, d.Journal, repo, d.Reviewer, after)
	if err != nil {
		return settled, err
	}
	for _, run := range runs {
		st, err := d.postOne(ctx, repo, login, due{cursor: key, seq: run.Seq, runID: run.RunID, asked: run.Asked, attempt: run.RunID})
		if err != nil || st != settled {
			return st, err
		}
	}
	return settled, nil
}

// passAsks walks repo's asks after their cursor. An ask whose head has a
// succeeded review gets that review posted; one whose head has none yet is
// settled with nothing to do, since the run that answers it is posted by the
// run walk.
func (d *Daemon) passAsks(ctx context.Context, repo, login string) (step, error) {
	key := askCursorPrefix + repo
	after, on, err := d.cursorAt(ctx, key)
	if err != nil || !on {
		return settled, err
	}
	// Every repository's asks: the journal matches a repository by its
	// exact spelling, and an ask has GitHub's.
	asks, err := d.Journal.Read(ctx, journal.Query{AfterSeq: after, Types: []event.Type{event.TypeReviewAsked}})
	if err != nil {
		return settled, err
	}
	for _, e := range asks {
		if !strings.EqualFold(e.Subject.Repo, repo) {
			continue
		}
		runID, err := d.answer(ctx, e)
		if err != nil {
			return settled, err
		}
		if runID == "" {
			if _, err := d.Journal.Write(context.WithoutCancel(ctx), journal.Batch{
				Cursors: []journal.Cursor{{Key: key, Value: strconv.FormatInt(e.Seq, 10)}}}); err != nil {
				return settled, err
			}
			continue
		}
		st, err := d.postOne(ctx, repo, login, due{cursor: key, seq: e.Seq, runID: runID, asked: true,
			attempt: "ask " + strconv.FormatInt(e.Seq, 10)})
		if err != nil || st != settled {
			return st, err
		}
	}
	return settled, nil
}

// answer returns the daemon's newest succeeded review of the head an ask
// names, or "" when there is none (or the ask cannot be read).
func (d *Daemon) answer(ctx context.Context, e event.Event) (string, error) {
	var a event.ReviewAsked
	if err := json.Unmarshal(e.Data, &a); err != nil || a.HeadSHA == "" {
		d.Log.Warn("an ask could not be read; skipped", "seq", e.Seq, "err", err)
		return "", nil
	}
	runID, err := reviews.LatestEngineOfHead(ctx, d.Journal, e.Subject.Repo, e.Subject.PR, a.HeadSHA, d.Reviewer)
	if errors.Is(err, reviews.ErrNotFound) {
		return "", nil
	}
	return runID, err
}

// due is one review a walk would post.
type due struct {
	cursor  string // the walk's cursor, moved to seq once the review is settled
	seq     int64
	runID   string
	asked   bool   // the review answers an ask
	attempt string // what its failed attempts are counted by
}

// postOne posts one due review and settles it, unless the walk must stop
// first.
func (d *Daemon) postOne(ctx context.Context, repo, login string, it due) (step, error) {
	if ctx.Err() != nil {
		return stopPass, nil
	}
	report, err := reviews.Load(ctx, d.Journal, it.runID)
	pr := fmt.Sprintf("%s run %s", repo, it.runID)
	var out Outcome
	if err == nil {
		pr = fmt.Sprintf("%s#%d", report.Repo, report.Number)
		out, err = Review(ctx, d.GitHub, d.Journal, Request{
			Report: report, Header: d.Header, StateDir: d.StateDir, Source: event.SourceEngine,
			Unattended: true, Asked: it.asked, Login: login,
		})
	}
	if err != nil {
		if ctx.Err() != nil {
			return stopPass, nil
		}
		if wait, limited := github.RateLimitWait(err); limited {
			d.notBefore = d.now().Add(wait)
			d.Log.Warn("posting waits for a GitHub rate limit", "pr", pr, "run", it.runID, "wait", wait.String())
			return stopPass, nil
		}
		if github.Unreachable(err) {
			// No network, as when the machine wakes from sleep: no
			// attempt is spent, and the next pass tries again.
			d.Log.Warn("posting waits: GitHub did not answer", "pr", pr, "run", it.runID, "err", err)
			return stopPass, nil
		}
		if d.attempts == nil {
			d.attempts = map[string]int{}
		}
		d.attempts[it.attempt]++
		if !Permanent(err) && d.attempts[it.attempt] < maxAttempts {
			d.Log.Warn("posting failed; trying again with the next pass", "pr", pr, "run", it.runID,
				"attempt", d.attempts[it.attempt], "err", err)
			return stopRepo, nil
		}
		d.Log.Error("posting failed; the review is not posted", "pr", pr, "run", it.runID,
			"attempts", d.attempts[it.attempt], "err", err)
	}
	// The notifier (package inbox) tells of every review, posted or not; a
	// review that could not be posted, or an asked one that was refused, is
	// told here, with the cursor, and its line replaces the review's.
	batch := journal.Batch{Cursors: []journal.Cursor{{Key: it.cursor, Value: strconv.FormatInt(it.seq, 10)}}}
	why := ""
	if err != nil {
		why = err.Error()
	} else {
		switch out.Status {
		case Busy:
			return stopPass, nil
		case Posted:
			d.Log.Info("review posted", "pr", pr, "head", report.HeadSHA[:10], "run", it.runID, "asked", it.asked, "url", out.URL)
		default:
			d.Log.Info("review not posted", "pr", pr, "head", report.HeadSHA[:10], "run", it.runID, "asked", it.asked,
				"reason", out.Reason, "url", out.URL)
			if it.asked && out.Status == Refused {
				why = out.Reason
			}
		}
	}
	if why != "" {
		evs, nerr := d.notPosted(ctx, repo, it.runID, report, why)
		if nerr != nil {
			d.Log.Warn("the post failure could not be added to the inbox", "pr", pr, "run", it.runID, "err", nerr)
		}
		batch.Events = append(batch.Events, evs...)
	}
	delete(d.attempts, it.attempt)
	if _, err := d.Journal.Write(context.WithoutCancel(ctx), batch); err != nil {
		return settled, err
	}
	return settled, nil
}

func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// notPosted is the notification of a review that the daemon could not (or,
// asked, would not) post, with why; it dismisses the review's own open line,
// which it repeats, so that the pull request keeps one line.
func (d *Daemon) notPosted(ctx context.Context, repo, runID string, r reviewer.Report, why string) ([]event.Event, error) {
	if r.Repo == "" {
		r.Repo, r.RunID = repo, runID // its report could not be read
	}
	now := d.now()
	body := "Not posted: " + why + "."
	if b := inbox.ReviewBody(r); b != "" {
		body += "\n\n" + b
	}
	ev, _, err := inbox.NewEvent(inbox.Notification{
		Kind: inbox.KindPostFailed, Title: inbox.ReviewTitle(r, "not posted"), Body: body, URL: inbox.PRURL(r),
		Repo: r.Repo, PR: r.Number, RunID: r.RunID, Key: "post:" + runID,
	}, inbox.Engine, now)
	if err != nil {
		return nil, err
	}
	evs := []event.Event{ev}
	open, err := inbox.Load(ctx, d.Journal, false)
	if err != nil {
		return evs, err
	}
	for _, old := range open {
		if old.Kind != inbox.KindReviewDone || old.Source != event.SourceEngine || old.RunID != runID {
			continue
		}
		dismiss, err := inbox.DismissEvent(old.ID, "replaced by why its review was not posted", inbox.Engine, now)
		if err != nil {
			return evs, err
		}
		evs = append(evs, dismiss)
	}
	return evs, nil
}
