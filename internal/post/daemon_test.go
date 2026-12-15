package post

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/comment"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
)

// countingGitHub counts the pull request reads, to see that a settled run is
// not looked at again.
type countingGitHub struct {
	*fakeGitHub
	reads int
}

func (c *countingGitHub) PullRequest(ctx context.Context, repo string, n int) (github.PullRequest, error) {
	c.reads++
	return c.fakeGitHub.PullRequest(ctx, repo, n)
}

// recordRun writes a finished run of acme/api#7 at head, as the daemon
// (engine) or a command (cli) records it.
func recordRun(t *testing.T, j *journal.Journal, id, head string, source event.Source, status string) {
	t.Helper()
	recordRunAsked(t, j, id, head, source, status, false)
}

// recordRunAsked is recordRun of a run the scheduler started, when asked,
// for an open ask (its decision says when the ask was accepted).
func recordRunAsked(t *testing.T, j *journal.Journal, id, head string, source event.Source, status string, asked bool) {
	t.Helper()
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r := reviewer.Report{
		RunID: id, Reviewer: reviews.Reviewer, Repo: "acme/api", Number: 7, Status: status, HeadSHA: head,
		StartedAt: at, ReviewAt: at, Summary: "Fine.",
	}
	evs, err := reviews.Events(reviews.Record{Report: r, Model: "opus", Versions: map[string]string{"vidan": "test"},
		FinishedAt: at.Add(time.Minute), Files: map[string]string{"review/result.json": "00ff"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range evs {
		if evs[i].Type == event.TypeRunStarted || evs[i].Type == event.TypeRunFinished {
			evs[i].Source = source
		}
		if evs[i].Type == event.TypeRunStarted {
			var st event.RunStarted
			if err := json.Unmarshal(evs[i].Data, &st); err != nil {
				t.Fatal(err)
			}
			st.Decision = &event.RunDecision{Attempt: 1}
			if asked {
				st.Decision.Asked = at.Add(-time.Hour)
			}
			if evs[i].Data, err = json.Marshal(st); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := j.Write(context.Background(), journal.Batch{Events: evs}); err != nil {
		t.Fatal(err)
	}
}

// recordAsk writes an accepted ask (key tells asks apart) for acme/api#7 at
// head, as package asks does.
func recordAsk(t *testing.T, j *journal.Journal, key, head string) {
	t.Helper()
	data, err := json.Marshal(event.ReviewAsked{Source: "asks", Key: key, HeadSHA: head})
	if err != nil {
		t.Fatal(err)
	}
	subject := event.Subject{Repo: "Acme/API", PR: 7} // as GitHub spells it
	ev := event.Event{
		DedupKey: event.DerivedKey(event.TypeReviewAsked, subject, "asks", key),
		Type:     event.TypeReviewAsked, SchemaVersion: event.SchemaVersion(event.TypeReviewAsked),
		OccurredAt: time.Date(2026, 11, 24, 12, 30, 0, 0, time.UTC), Subject: subject,
		Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan, Data: data,
	}
	if _, err := j.Write(context.Background(), journal.Batch{Events: []event.Event{ev}}); err != nil {
		t.Fatal(err)
	}
}

// colleagues makes the daemon's pull request a colleague's: the daemon
// posts on it only when asked.
func colleagues(gh *countingGitHub) { gh.pr.User.Login = "colleague" }

func askCursor(t *testing.T, j *journal.Journal, repo string) string {
	t.Helper()
	v, _, err := j.Cursor(context.Background(), askCursorPrefix+repo)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func openNotifications(t *testing.T, j *journal.Journal) []inbox.Item {
	t.Helper()
	items, err := inbox.Load(context.Background(), j, false)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestPassAskedOnAColleaguesPR(t *testing.T) {
	other := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name   string
		record func(t *testing.T, j *journal.Journal)
		posts  bool
	}{
		{"an automatic review is not posted", func(t *testing.T, j *journal.Journal) {
			recordRun(t, j, "r", head, event.SourceEngine, event.RunSucceeded)
		}, false},
		{"a review the scheduler ran for an ask is posted", func(t *testing.T, j *journal.Journal) {
			recordRunAsked(t, j, "r", head, event.SourceEngine, event.RunSucceeded, true)
		}, true},
		{"a review that ran when the ask came is posted", func(t *testing.T, j *journal.Journal) {
			recordAsk(t, j, "m1", head)
			recordRun(t, j, "r", head, event.SourceEngine, event.RunSucceeded)
		}, true},
		{"an ask for another head does not count", func(t *testing.T, j *journal.Journal) {
			recordAsk(t, j, "m1", other)
			recordRun(t, j, "r", head, event.SourceEngine, event.RunSucceeded)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d, gh, _ := testDaemon(t)
			if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
				t.Fatal(err)
			}
			colleagues(gh)
			tc.record(t, d.Journal)
			if err := d.Pass(ctx, "me"); err != nil {
				t.Fatal(err)
			}
			if posted := gh.created == 1; posted != tc.posts || gh.created > 1 {
				t.Fatalf("created %d, want posted %v", gh.created, tc.posts)
			}
			if items := notifications(t, d.Journal); len(items) != 0 {
				t.Errorf("notifications: %+v", items)
			}
			reads := gh.reads
			if err := d.Pass(ctx, "me"); err != nil || gh.reads != reads || gh.created > 1 {
				t.Errorf("second pass: %v, reads %d -> %d, created %d", err, reads, gh.reads, gh.created)
			}
		})
	}
}

// TestPassAskOnAReviewedHead: an ask on a head the daemon reviewed (and did
// not post: a colleague's) before it gets that review posted, once.
func TestPassAskOnAReviewedHead(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	colleagues(gh)
	recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
	recordRun(t, d.Journal, "cli", head, event.SourceCLI, event.RunSucceeded) // a one-shot review answers no ask
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 {
		t.Fatalf("before the ask: %v, created %d", err, gh.created)
	}
	recordAsk(t, d.Journal, "m1", head)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Fatalf("asked: %v, created %d", err, gh.created)
	}
	if cs := recorded(t, d.Journal); len(cs) != 0 {
		t.Errorf("the one-shot review was posted: %+v", cs)
	}
	reads := gh.reads
	if err := d.Pass(ctx, "me"); err != nil || gh.reads != reads {
		t.Errorf("a settled ask was looked at again: %v, reads %d -> %d", err, reads, gh.reads)
	}
	// Asked again: the head has its comment.
	recordAsk(t, d.Journal, "m2", head)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Errorf("asked again: %v, created %d", err, gh.created)
	}
	if items := notifications(t, d.Journal); len(items) != 0 {
		t.Errorf("notifications: %+v", items)
	}
}

// TestPassAskBeforeItsReview: an ask with no review of its head yet is
// settled; the run that answers it is posted by the run walk.
func TestPassAskBeforeItsReview(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	colleagues(gh)
	start := askCursor(t, d.Journal, "acme/api")
	recordAsk(t, d.Journal, "m1", head)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 || gh.reads != 0 {
		t.Fatalf("no review yet: %v, created %d, reads %d", err, gh.created, gh.reads)
	}
	if askCursor(t, d.Journal, "acme/api") == start {
		t.Error("the ask was not settled")
	}
	recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Errorf("its review: %v, created %d", err, gh.created)
	}
}

// TestStartCursorsAfterAnUpgrade: a repository that posted before asks were
// posted gets its ask cursor at the journal's end, so that an older ask on a
// reviewed head is never posted.
func TestStartCursorsAfterAnUpgrade(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	j := d.Journal
	colleagues(gh)
	recordRun(t, j, "r", head, event.SourceEngine, event.RunSucceeded)
	recordAsk(t, j, "m1", head)
	last, err := lastSeq(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	// As the older vidan left it: the run cursor only, at the journal's end.
	if _, err := j.Write(ctx, journal.Batch{Cursors: []journal.Cursor{{Key: cursorPrefix + "acme/api", Value: fmt.Sprint(last)}}}); err != nil {
		t.Fatal(err)
	}
	if err := StartCursors(ctx, j, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	if got := askCursor(t, j, "acme/api"); got != fmt.Sprint(last) {
		t.Errorf("ask cursor = %q, want %d", got, last)
	}
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 || gh.reads != 0 {
		t.Errorf("after the upgrade: %v, created %d, reads %d", err, gh.created, gh.reads)
	}
	// Off: both cursors.
	if err := StartCursors(ctx, j, d.Repos, nil); err != nil {
		t.Fatal(err)
	}
	if cursor(t, j, "acme/api") != "off" || askCursor(t, j, "acme/api") != "off" {
		t.Errorf("off: %q %q", cursor(t, j, "acme/api"), askCursor(t, j, "acme/api"))
	}
}

// TestPassAskedRefusedTellsWhy: an asked review the daemon refuses leaves
// one line for the pull request, which says why, whether the notifier saw
// the run before the poster or after.
func TestPassAskedRefusedTellsWhy(t *testing.T) {
	for name, notifierFirst := range map[string]bool{"poster first": false, "notifier first": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			d, gh, now := testDaemon(t)
			if err := inbox.StartCursor(ctx, d.Journal); err != nil {
				t.Fatal(err)
			}
			if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
				t.Fatal(err)
			}
			colleagues(gh)
			gh.pr.Head.SHA = strings.Repeat("b", 40) // pushed while it was reviewed
			// The ask's line, as package asks adds it.
			if _, _, err := inbox.Add(ctx, d.Journal, inbox.Notification{Kind: inbox.KindReviewAsked, Title: "asked: fix things",
				Repo: "acme/api", PR: 7, Key: "ask"}, inbox.Engine, *now); err != nil {
				t.Fatal(err)
			}
			recordRunAsked(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded, true)
			n := &inbox.Notifier{Journal: d.Journal}
			passes := []func() error{
				func() error { return d.Pass(ctx, "me") },
				func() error { _, err := n.Pass(ctx, *now); return err },
			}
			if notifierFirst {
				passes[0], passes[1] = passes[1], passes[0]
			}
			for _, pass := range passes {
				if err := pass(); err != nil {
					t.Fatal(err)
				}
			}
			items := openNotifications(t, d.Journal)
			if len(items) != 1 || items[0].Kind != inbox.KindPostFailed || items[0].PR != 7 ||
				!strings.Contains(items[0].Body, "Not posted: the review is of head") || !strings.Contains(items[0].Body, "Fine.") {
				t.Errorf("open notifications: %+v", items)
			}
			if gh.created != 0 {
				t.Errorf("created %d", gh.created)
			}
		})
	}
}

func cursor(t *testing.T, j *journal.Journal, repo string) string {
	t.Helper()
	v, _, err := j.Cursor(context.Background(), cursorPrefix+repo)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testDaemon(t *testing.T) (*Daemon, *countingGitHub, *time.Time) {
	t.Helper()
	j, req := setup(t)
	now := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC)
	gh := &countingGitHub{fakeGitHub: unattendedPR()}
	d := &Daemon{GitHub: gh, Journal: j, Repos: []string{"acme/api"}, Reviewer: reviews.Reviewer,
		Header: comment.DefaultHeader, StateDir: req.StateDir, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now }}
	return d, gh, &now
}

func TestStartCursors(t *testing.T) {
	ctx := context.Background()
	d, _, _ := testDaemon(t)
	j := d.Journal
	repos := []string{"acme/api", "acme/web"}
	recordRun(t, j, "r1", head, event.SourceEngine, event.RunSucceeded)
	if err := StartCursors(ctx, j, repos, nil); err != nil {
		t.Fatal(err)
	}
	if cursor(t, j, "acme/api") != "off" || cursor(t, j, "acme/web") != "off" {
		t.Fatalf("not posting: %q %q", cursor(t, j, "acme/api"), cursor(t, j, "acme/web"))
	}
	if err := StartCursors(ctx, j, repos, []string{"acme/api"}); err != nil {
		t.Fatal(err)
	}
	on := cursor(t, j, "acme/api")
	if on == "off" || on == "" || cursor(t, j, "acme/web") != "off" {
		t.Fatalf("api posting: %q, web %q", on, cursor(t, j, "acme/web"))
	}
	// A restart keeps a posting repository's cursor, so a cut-off post is caught up.
	recordRun(t, j, "r2", strings.Repeat("c", 40), event.SourceEngine, event.RunSucceeded)
	if err := StartCursors(ctx, j, repos, []string{"acme/api"}); err != nil {
		t.Fatal(err)
	}
	if cursor(t, j, "acme/api") != on {
		t.Errorf("restart moved the cursor: %q -> %q", on, cursor(t, j, "acme/api"))
	}
	// Off, then on again: the reviews of the time it was off stay unposted.
	if err := StartCursors(ctx, j, repos, nil); err != nil {
		t.Fatal(err)
	}
	if err := StartCursors(ctx, j, repos, []string{"acme/api", "acme/web"}); err != nil {
		t.Fatal(err)
	}
	if again := cursor(t, j, "acme/api"); again == on || again == "off" {
		t.Errorf("on again: cursor %q (was %q)", again, on)
	}
	if cursor(t, j, "acme/web") == "off" {
		t.Error("a repository turned on later has no cursor")
	}
}

func TestPassPostsOnceAndOnlyNewEngineRuns(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	recordRun(t, d.Journal, "old", head, event.SourceEngine, event.RunSucceeded) // before posting was on
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	recordRun(t, d.Journal, "cli", head, event.SourceCLI, event.RunSucceeded)
	recordRun(t, d.Journal, "failed", head, event.SourceEngine, event.RunFailed)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 || gh.reads != 0 {
		t.Fatalf("nothing due: %v, created %d, reads %d", err, gh.created, gh.reads)
	}
	recordRun(t, d.Journal, "new", head, event.SourceEngine, event.RunSucceeded)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Fatalf("due run: %v, created %d", err, gh.created)
	}
	reads := gh.reads
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 || gh.reads != reads {
		t.Errorf("second pass: %v, created %d, reads %d -> %d", err, gh.created, reads, gh.reads)
	}
	if err := d.Pass(ctx, ""); err != nil {
		t.Errorf("no login: %v", err)
	}
}

func TestPassSettlesRefused(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
	gh.pr.Head.SHA = strings.Repeat("b", 40) // pushed while it was reviewed
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 || gh.reads != 1 {
		t.Fatalf("head moved: %v, created %d, reads %d", err, gh.created, gh.reads)
	}
	if err := d.Pass(ctx, "me"); err != nil || gh.reads != 1 {
		t.Errorf("a refused run was looked at again: reads %d", gh.reads)
	}
	// A refusal is the normal path (others' pull requests, a newer head):
	// the notifier tells of the review, the posting pass adds nothing.
	if items := notifications(t, d.Journal); len(items) != 0 {
		t.Errorf("notifications after a refusal: %+v", items)
	}
}

func notifications(t *testing.T, j *journal.Journal) []inbox.Item {
	t.Helper()
	items, err := inbox.Load(context.Background(), j, true)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestPassPostedLeavesTheNotificationToTheNotifier(t *testing.T) {
	ctx := context.Background()
	d, gh, _ := testDaemon(t)
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Fatalf("pass: %v, created %d", err, gh.created)
	}
	if items := notifications(t, d.Journal); len(items) != 0 {
		t.Errorf("a posted review notified from the posting pass: %+v", items)
	}
}

func TestPassRateLimit(t *testing.T) {
	ctx := context.Background()
	d, gh, now := testDaemon(t)
	if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
		t.Fatal(err)
	}
	recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
	gh.failPost = &github.RateLimitError{Wait: 10 * time.Minute}
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 0 {
		t.Fatalf("rate limited: %v", err)
	}
	gh.failPost = nil
	reads := gh.reads
	if err := d.Pass(ctx, "me"); err != nil || gh.reads != reads {
		t.Errorf("posted during the rate limit: reads %d -> %d", reads, gh.reads)
	}
	*now = now.Add(11 * time.Minute)
	if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
		t.Errorf("after the rate limit: %v, created %d", err, gh.created)
	}
}

func TestPassNoAnswerSpendsNoAttempt(t *testing.T) {
	ctx := context.Background()
	noAnswer := fmt.Errorf("github: GET /x: %w", &github.NoAnswerError{Err: errors.New("dial tcp: lookup api.github.com: no such host")})
	for name, fail := range map[string]func(*countingGitHub, error){
		"read": func(gh *countingGitHub, err error) { gh.failRead = err },
		"post": func(gh *countingGitHub, err error) { gh.failPost = err },
	} {
		t.Run(name, func(t *testing.T) {
			d, gh, _ := testDaemon(t)
			if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
				t.Fatal(err)
			}
			start := cursor(t, d.Journal, "acme/api")
			recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
			// A night without a network: more passes than attempts.
			fail(gh, noAnswer)
			for i := 1; i <= 2*maxAttempts; i++ {
				if err := d.Pass(ctx, "me"); err != nil {
					t.Fatal(err)
				}
				if cursor(t, d.Journal, "acme/api") != start {
					t.Fatalf("pass %d settled the run", i)
				}
			}
			fail(gh, nil)
			if err := d.Pass(ctx, "me"); err != nil || gh.created != 1 {
				t.Errorf("once GitHub answers: %v, created %d", err, gh.created)
			}
			if items := notifications(t, d.Journal); len(items) != 0 {
				t.Errorf("notifications: %+v", items)
			}
		})
	}
}

func TestPassFailures(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		err    error
		passes int // passes until the run is settled
	}{
		"permanent": {fmt.Errorf("github: %w", &github.APIError{Status: http.StatusForbidden}), 1},
		"transient": {errors.New("connection reset"), maxAttempts},
	} {
		t.Run(name, func(t *testing.T) {
			d, gh, _ := testDaemon(t)
			if err := StartCursors(ctx, d.Journal, d.Repos, d.Repos); err != nil {
				t.Fatal(err)
			}
			start := cursor(t, d.Journal, "acme/api")
			recordRun(t, d.Journal, "r", head, event.SourceEngine, event.RunSucceeded)
			gh.failPost = tc.err
			for i := 1; i <= tc.passes; i++ {
				if err := d.Pass(ctx, "me"); err != nil {
					t.Fatal(err)
				}
				settled := cursor(t, d.Journal, "acme/api") != start
				if settled != (i == tc.passes) {
					t.Fatalf("pass %d: settled %v", i, settled)
				}
			}
			reads := gh.reads
			if err := d.Pass(ctx, "me"); err != nil || gh.reads != reads || gh.created != 0 {
				t.Errorf("after settling: reads %d -> %d, created %d", reads, gh.reads, gh.created)
			}
			items := notifications(t, d.Journal)
			if len(items) != 1 || items[0].Kind != inbox.KindPostFailed || items[0].PR != 7 ||
				!strings.Contains(items[0].Title, "not posted") {
				t.Errorf("notifications after the failure: %+v", items)
			}
		})
	}
}
