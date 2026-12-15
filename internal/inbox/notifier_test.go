package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
)

const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type run struct {
	id, repo    string
	pr          int
	source      event.Source
	reviewer    string
	status      string
	errorKind   string
	findings    int
	title, link string
}

// record writes a finished run as the daemon (engine) or a command (cli)
// records it.
func record(t *testing.T, j *journal.Journal, r run) {
	t.Helper()
	if r.repo == "" {
		r.repo, r.pr = "acme/api", 7
	}
	if r.reviewer == "" {
		r.reviewer = reviews.Reviewer
	}
	rep := reviewer.Report{
		RunID: r.id, Reviewer: r.reviewer, Repo: r.repo, Number: r.pr, Status: r.status, ErrorKind: r.errorKind,
		Error: "it broke", HeadSHA: head, StartedAt: at, ReviewAt: at, Summary: "Two things.", Title: r.title, URL: r.link,
	}
	for i := range r.findings {
		rep.Findings = append(rep.Findings, reviewer.Finding{Rule: "general/G1", Severity: "P1", Path: "a.go",
			LineStart: 10 + i, LineEnd: 10 + i, Title: "a bug", Body: "body", Evidence: []event.Evidence{{Source: "a.go", Detail: "x"}}})
	}
	evs, err := reviews.Events(reviews.Record{Report: rep, Model: "opus", Versions: map[string]string{"vidan": "test"},
		FinishedAt: at.Add(time.Minute), Files: map[string]string{"review/result.json": "00ff"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range evs {
		if evs[i].Type == event.TypeRunStarted || evs[i].Type == event.TypeRunFinished {
			evs[i].Source = r.source
		}
	}
	if _, err := j.Write(context.Background(), journal.Batch{Events: evs}); err != nil {
		t.Fatal(err)
	}
}

// posted writes the comment.posted of run id on acme/api#7, or on repo#pr.
func posted(t *testing.T, j *journal.Journal, id string, source event.Source, where ...any) {
	t.Helper()
	repo, pr := "acme/api", 7
	if len(where) == 2 {
		repo, pr = where[0].(string), where[1].(int)
	}
	link := fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-5", repo, pr)
	data, _ := json.Marshal(event.CommentPosted{HeadSHA: head, CommentID: 5, URL: link, PostedAt: at})
	_, err := j.Append(context.Background(), event.Event{
		DedupKey: "test-comment:" + id, Type: event.TypeCommentPosted, SchemaVersion: 1,
		Subject: event.Subject{Repo: repo, PR: pr, RunID: id}, Source: source, Actor: "vidan", Agent: event.AgentVidan, Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func pass(t *testing.T, n *Notifier) int {
	t.Helper()
	added, err := n.Pass(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	return added
}

func TestNotifierStartsAtTheEnd(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	record(t, j, run{id: "old", source: event.SourceEngine, status: event.RunFailed})
	n := &Notifier{Journal: j}
	if got := pass(t, n); got != 0 {
		t.Fatalf("a pass before the cursor was set added %d", got)
	}
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got := pass(t, n); got != 0 {
		t.Errorf("the past notified: %d", got)
	}
	// A second start keeps the cursor where it is.
	record(t, j, run{id: "new", source: event.SourceEngine, status: event.RunFailed})
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got := pass(t, n); got != 1 {
		t.Errorf("after a restart: %d added, want 1", got)
	}
}

func TestNotifierRules(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	n := &Notifier{Journal: j}

	record(t, j, run{id: "cli", source: event.SourceCLI, status: event.RunFailed})                                          // the user ran it
	record(t, j, run{id: "noop", source: event.SourceEngine, reviewer: "noop", status: event.RunSucceeded})                 // reviews nothing
	record(t, j, run{id: "stopped", source: event.SourceEngine, status: event.RunAbandoned, errorKind: event.ErrorStopped}) // Ctrl-C
	record(t, j, run{id: "crashed", source: event.SourceEngine, status: event.RunAbandoned})                                // kill -9: retried
	record(t, j, run{id: "cancelled", source: event.SourceEngine, status: event.RunCancelled})
	posted(t, j, "cli", event.SourceCLI) // by hand
	if got := pass(t, n); got != 0 {
		t.Fatalf("added %d for runs that must not notify", got)
	}

	record(t, j, run{id: "failed", source: event.SourceEngine, status: event.RunFailed, errorKind: event.ErrorTimeout,
		title: "Fix the loop", link: "https://github.com/acme/api/pull/7"})
	if got := pass(t, n); got != 1 {
		t.Fatalf("failure: %d added, want 1", got)
	}
	items, _ := Load(ctx, j, false)
	if it := items[0]; it.Kind != KindReviewFailed || it.Title != "api#7 failed: timeout · Fix the loop" ||
		it.URL != "https://github.com/acme/api/pull/7" || it.Body != "it broke" || it.RunID != "failed" || it.Source != event.SourceEngine {
		t.Errorf("failed: %+v", it)
	}
	// A second failure of the pull request replaces the first.
	record(t, j, run{id: "failed2", source: event.SourceEngine, status: event.RunFailed, errorKind: event.ErrorBudget})
	pass(t, n)
	if items, _ = Load(ctx, j, false); len(items) != 1 || items[0].RunID != "failed2" {
		t.Fatalf("after a second failure: %+v", items)
	}

	// A review that went through replaces the pull request's failures.
	record(t, j, run{id: "done", source: event.SourceEngine, status: event.RunSucceeded, findings: 2})
	if got := pass(t, n); got != 1 {
		t.Fatalf("done: %d added", got)
	}
	items, _ = Load(ctx, j, false)
	if len(items) != 1 || items[0].Kind != KindReviewDone || items[0].Title != "api#7 2 findings" ||
		!strings.Contains(items[0].Body, "P1 a bug (a.go:10)") || items[0].URL != "https://github.com/acme/api/pull/7" {
		t.Fatalf("after success: %+v", items)
	}

	// Posted later: posted replaces done, with the comment's link.
	posted(t, j, "done", event.SourceEngine)
	if got := pass(t, n); got != 1 {
		t.Fatalf("posted: %d added", got)
	}
	items, _ = Load(ctx, j, false)
	if len(items) != 1 || items[0].Kind != KindReviewPosted || items[0].URL != "https://github.com/acme/api/pull/7#issuecomment-5" ||
		items[0].Title != "api#7 2 findings" || !strings.HasPrefix(items[0].Body, "Two things.\n") {
		t.Errorf("posted: %+v", items)
	}

	// Run and comment in one pass, as the daemon's tick writes them: one
	// notification, posted. Another pull request's notifications stay.
	record(t, j, run{id: "web", repo: "acme/web", pr: 3, source: event.SourceEngine, status: event.RunSucceeded, findings: 1})
	posted(t, j, "web", event.SourceEngine, "acme/web", 3)
	if got := pass(t, n); got != 1 {
		t.Fatalf("run and comment together: %d added", got)
	}
	items, _ = Load(ctx, j, false)
	if len(items) != 2 || items[0].Kind != KindReviewPosted || items[0].Title != "web#3 1 finding" || items[1].PR != 7 {
		t.Errorf("together: %+v", items)
	}
	if got := pass(t, n); got != 0 {
		t.Errorf("a pass with nothing new added %d", got)
	}
}

// TestNotifierSkipsWhatItCannotRead keeps going past a broken fact: the
// cursor moves and later facts still notify.
func TestNotifierSkipsWhatItCannotRead(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(event.RunFinished{Status: event.RunFailed})
	if _, err := j.Append(ctx, event.Event{DedupKey: "orphan", Type: event.TypeRunFinished, SchemaVersion: 2,
		Subject: event.Subject{Repo: "acme/api", PR: 9, RunID: "orphan"}, Source: event.SourceEngine, Actor: "me",
		Agent: event.AgentVidan, Data: data}); err != nil {
		t.Fatal(err)
	}
	record(t, j, run{id: "good", source: event.SourceEngine, status: event.RunFailed})
	n := &Notifier{Journal: j}
	if got := pass(t, n); got != 1 {
		t.Errorf("added %d, want 1 past the run with no run.started", got)
	}
	if got := pass(t, n); got != 0 {
		t.Errorf("the cursor did not move: %d", got)
	}
}

// TestNotifierTitleFromDiscovery: a run that could not be prepared records no
// title; the pull request's discovery has one.
func TestNotifierTitleFromDiscovery(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(event.PRDiscovered{Title: "Discovered title", URL: "https://github.com/acme/api/pull/7"})
	if _, err := j.Append(ctx, event.Event{DedupKey: "gh:pr7", Type: event.TypePRDiscovered, SchemaVersion: 1,
		Subject: event.Subject{Repo: "acme/api", PR: 7}, Source: event.SourceGitHub, Actor: "someone", Agent: event.AgentHuman, Data: data}); err != nil {
		t.Fatal(err)
	}
	record(t, j, run{id: "r", source: event.SourceEngine, status: event.RunFailed, errorKind: event.ErrorPrepare})
	pass(t, &Notifier{Journal: j})
	items, _ := Load(ctx, j, false)
	if len(items) != 1 || items[0].Title != "api#7 failed: prepare · Discovered title" {
		t.Errorf("items: %+v", items)
	}
}

func TestReviewTitle(t *testing.T) {
	r := reviewer.Report{Repo: "acme/api", Number: 532, Title: "Fix\nthe loop\x1b[2J"}
	if got := ReviewTitle(r, "2 findings"); got != "api#532 2 findings · Fix the loop[2J" {
		t.Errorf("title %q", got)
	}
	if got := ReviewTitle(reviewer.Report{Repo: "acme/api"}, "not posted"); got != "api not posted" {
		t.Errorf("no number: %q", got)
	}
	if got := PRURL(reviewer.Report{Repo: "acme/api", Number: 1, URL: "javascript:x"}); got != "https://github.com/acme/api/pull/1" {
		t.Errorf("url %q", got)
	}
}

// TestNotifierAsks: a review of the pull request replaces the note of an ask
// that waits for it; a close after the ask ends it with a note; a close from
// before the ask, recorded after it, ends nothing.
func TestNotifierAsks(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	n := &Notifier{Journal: j}
	ask := func(pr int) {
		t.Helper()
		if _, _, err := Add(ctx, j, Notification{Kind: KindReviewAsked, Title: fmt.Sprintf("asked: PR %d", pr),
			Repo: "acme/api", PR: pr, Key: fmt.Sprintf("ask%d", pr)}, Engine, at); err != nil {
			t.Fatal(err)
		}
	}
	closed := func(pr int, when time.Time) {
		t.Helper()
		if _, err := j.Append(ctx, event.Event{DedupKey: fmt.Sprintf("closed%d-%d", pr, when.Unix()), Type: event.TypeClosed, SchemaVersion: 1,
			OccurredAt: when, Subject: event.Subject{Repo: "acme/api", PR: pr}, Source: event.SourceGitHub, Actor: "alice",
			Agent: event.AgentHuman, Data: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	ask(7)
	ask(8)
	ask(9)
	record(t, j, run{id: "r7", source: event.SourceEngine, status: event.RunSucceeded}) // acme/api#7
	closed(8, at.Add(time.Hour))
	closed(9, at.Add(-time.Hour))
	pass(t, n)

	items, err := Load(ctx, j, false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]string{}
	for _, it := range items {
		got[it.PR] += it.Kind + ":" + it.Title + ";"
	}
	if !strings.HasPrefix(got[7], KindReviewDone+":") || strings.Count(got[7], ";") != 1 {
		t.Errorf("#7 = %q, want only its review", got[7])
	}
	for pr, w := range map[int]string{
		8: KindAskEnded + ":asked: PR 8 · closed before its review;",
		9: KindReviewAsked + ":asked: PR 9;",
	} {
		if got[pr] != w {
			t.Errorf("#%d = %q, want %q", pr, got[pr], w)
		}
	}
}

// TestNotifierPostClearsTheAsk: an ask answered by a review from before it
// says so; when the poster then posts that review, the posted line takes the
// ask's place.
func TestNotifierPostClearsTheAsk(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	record(t, j, run{id: "r7", source: event.SourceEngine, status: event.RunSucceeded}) // before the ask
	if err := StartCursor(ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Add(ctx, j, Notification{Kind: KindAskEnded, Title: "asked: PR 7 · already reviewed at aaaaaaaaaa",
		Repo: "acme/api", PR: 7, RunID: "r7", Key: "ask7"}, Engine, at); err != nil {
		t.Fatal(err)
	}
	posted(t, j, "r7", event.SourceEngine)
	pass(t, &Notifier{Journal: j})
	items, err := Load(ctx, j, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Kind != KindReviewPosted {
		t.Errorf("open = %+v, want only the posted review", items)
	}
}
