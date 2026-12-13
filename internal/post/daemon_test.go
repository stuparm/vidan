package post

import (
	"context"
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
	}
	if _, err := j.Write(context.Background(), journal.Batch{Events: evs}); err != nil {
		t.Fatal(err)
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
