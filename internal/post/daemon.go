package post

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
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

const cursorOff = "off"

// maxAttempts is how often a run is tried before a failure that neither is
// permanent nor clears settles it.
const maxAttempts = 5

// StartCursors sets, as the daemon starts, each repository's posting cursor:
// "off" for one that does not post, so that turning posting on later never
// posts the reviews of the time it was off; and for one that posts but was
// off (or new), the journal's last seq, so that only reviews from now on are
// posted. A posting repository keeps its cursor across restarts, which posts
// a review whose post a stop or crash cut off. No daemon run is open across a
// start, so no run can fall below the cursor unposted.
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
		key := cursorPrefix + repo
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
type Daemon struct {
	GitHub   GitHub
	Journal  *journal.Journal
	Repos    []string // the repositories that post
	Reviewer string   // the configured reviewer, whose runs are posted
	Header   string   // review.comment_header
	StateDir string
	Log      *slog.Logger
	Now      func() time.Time

	attempts  map[string]int // run ID -> failed attempts in this process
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

// passRepo walks repo's due runs; stop says the whole pass must end (a rate
// limit, the lock held, vidan stopping).
func (d *Daemon) passRepo(ctx context.Context, repo, login string) (stop bool, err error) {
	key := cursorPrefix + repo
	value, ok, err := d.Journal.Cursor(ctx, key)
	if err != nil || !ok || value == cursorOff {
		return false, err
	}
	after, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false, fmt.Errorf("journal cursor %s %q: %w", key, value, err)
	}
	runs, err := reviews.SucceededEngineRuns(ctx, d.Journal, repo, d.Reviewer, after)
	if err != nil {
		return false, err
	}
	for _, run := range runs {
		if ctx.Err() != nil {
			return true, nil
		}
		report, err := reviews.Load(ctx, d.Journal, run.RunID)
		pr := fmt.Sprintf("%s run %s", repo, run.RunID)
		var out Outcome
		if err == nil {
			pr = fmt.Sprintf("%s#%d", report.Repo, report.Number)
			out, err = Review(ctx, d.GitHub, d.Journal, Request{
				Report: report, Header: d.Header, StateDir: d.StateDir, Source: event.SourceEngine,
				Unattended: true, Login: login,
			})
		}
		if err != nil {
			if ctx.Err() != nil {
				return true, nil
			}
			if wait, limited := github.RateLimitWait(err); limited {
				d.notBefore = d.now().Add(wait)
				d.Log.Warn("posting waits for a GitHub rate limit", "pr", pr, "run", run.RunID, "wait", wait.String())
				return true, nil
			}
			if github.Unreachable(err) {
				// No network, as when the machine wakes from sleep: no
				// attempt is spent, and the next pass tries again.
				d.Log.Warn("posting waits: GitHub did not answer", "pr", pr, "run", run.RunID, "err", err)
				return true, nil
			}
			if d.attempts == nil {
				d.attempts = map[string]int{}
			}
			d.attempts[run.RunID]++
			if !Permanent(err) && d.attempts[run.RunID] < maxAttempts {
				d.Log.Warn("posting failed; trying again with the next pass", "pr", pr, "run", run.RunID,
					"attempt", d.attempts[run.RunID], "err", err)
				return false, nil
			}
			d.Log.Error("posting failed; the review is not posted", "pr", pr, "run", run.RunID,
				"attempts", d.attempts[run.RunID], "err", err)
		}
		// The notifier (package inbox) tells of every review, posted or not;
		// a review that could not be posted is told here, with the cursor.
		batch := journal.Batch{Cursors: []journal.Cursor{{Key: key, Value: strconv.FormatInt(run.Seq, 10)}}}
		if err != nil {
			if ev, nerr := postFailed(repo, run.RunID, report, err); nerr != nil {
				d.Log.Warn("the post failure could not be added to the inbox", "pr", pr, "run", run.RunID, "err", nerr)
			} else {
				batch.Events = append(batch.Events, ev)
			}
		} else {
			switch out.Status {
			case Busy:
				return true, nil
			case Posted:
				d.Log.Info("review posted", "pr", pr, "head", report.HeadSHA[:10], "run", run.RunID, "url", out.URL)
			default:
				d.Log.Info("review not posted", "pr", pr, "head", report.HeadSHA[:10], "run", run.RunID,
					"reason", out.Reason, "url", out.URL)
			}
		}
		delete(d.attempts, run.RunID)
		if _, err := d.Journal.Write(context.WithoutCancel(ctx), batch); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// postFailed is the notification of a review that the daemon could not post.
func postFailed(repo, runID string, r reviewer.Report, cause error) (event.Event, error) {
	if r.Repo == "" {
		r.Repo, r.RunID = repo, runID // its report could not be read
	}
	ev, _, err := inbox.NewEvent(inbox.Notification{
		Kind: inbox.KindPostFailed, Title: inbox.ReviewTitle(r, "not posted"), Body: cause.Error(), URL: inbox.PRURL(r),
		Repo: r.Repo, PR: r.Number, RunID: r.RunID, Key: "post:" + runID,
	}, inbox.Engine, time.Now())
	return ev, err
}
