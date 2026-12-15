package asks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/source"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func TestLinks(t *testing.T) {
	got := Links(
		"please look <https://github.com/acme/api/pull/12|acme/api#12> and https://github.com/Acme/API/pull/12 again",
		`{"text":"https://github.com/acme/web.js/pull/3/files and https://github.com/acme/api/issues/4"}`,
		"https://github.com/acme/api/pull/0 https://gitlab.com/acme/api/pull/5",
	)
	want := []Link{{Repo: "acme/api", PR: 12}, {Repo: "acme/web.js", PR: 3}}
	if !slices.Equal(got, want) {
		t.Errorf("Links = %+v, want %+v", got, want)
	}
}

func openJournal(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

// poll returns the result of a poll that saw items for the first time.
func poll(t *testing.T, previous time.Time, typ event.Type, items ...source.Item) source.Result {
	t.Helper()
	r := source.Result{PolledAt: t0, Previous: previous, Answer: source.Answer{Items: items, Complete: true}}
	for _, it := range items {
		data, _ := json.Marshal(event.Item{Source: "asks", Key: it.Key, N: 1, Title: it.Title})
		r.Events = append(r.Events, event.Event{Type: typ, Data: data})
	}
	return r
}

// An item asks for the links of its url and data; a title or brief may end
// in a link cut short (here #28 of #281), so they ask for nothing.
func TestItemLinks(t *testing.T) {
	it := source.Item{Key: "c1:1", URL: "https://chat.example/m/1",
		Title: "please review https://github.com/acme/api/pull/28…", Brief: "https://github.com/acme/web/pull/9",
		Data: json.RawMessage(`{"text":"please review https://github.com/acme/api/pull/281\nthanks"}`)}
	if got, want := itemLinks(it), []Link{{Repo: "acme/api", PR: 281}}; !slices.Equal(got, want) {
		t.Errorf("itemLinks = %v, want %v", got, want)
	}
}

func TestDecide(t *testing.T) {
	msg := source.Item{Key: "c1:1", URL: "https://chat.example/m/1", Title: "review please",
		Data: json.RawMessage(`{"text":"https://github.com/acme/api/pull/7 and https://github.com/acme/web/pull/2"}`)}
	plain := source.Item{Key: "c1:2", Title: "no links here"}

	b, err := Decide(context.Background(), poll(t, t0.Add(-time.Hour), event.TypeItemSeen, msg, plain))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Events) != 2 {
		t.Fatalf("events = %d, want one per link", len(b.Events))
	}
	var a event.AskReceived
	if err := json.Unmarshal(b.Events[0].Data, &a); err != nil {
		t.Fatal(err)
	}
	if a != (event.AskReceived{Source: "asks", Key: "c1:1", ItemURL: "https://chat.example/m/1", Repo: "acme/api", PR: 7}) ||
		b.Events[0].Type != event.TypeAskReceived || b.Events[0].DedupKey == b.Events[1].DedupKey {
		t.Errorf("first event = %+v %+v", b.Events[0], a)
	}

	// The first poll ever: seeded, so that it asks for nothing.
	b, err = Decide(context.Background(), poll(t, time.Time{}, event.TypeItemSeen, msg))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b.Events[0].Data, &a); err != nil || !a.Seeded {
		t.Errorf("first poll's ask = %+v (%v), want seeded", a, err)
	}

	// A gone item asks for nothing.
	b, _ = Decide(context.Background(), poll(t, t0.Add(-time.Hour), event.TypeItemGone, msg))
	if len(b.Events) != 0 {
		t.Errorf("a gone item asked: %+v", b.Events)
	}
}

// fakePoller answers Ensure from prs, keyed "owner/name#n".
type fakePoller struct {
	prs  map[string]github.PullRequest
	errs map[string]error
	asks []string
}

func (f *fakePoller) Ensure(_ context.Context, repo string, n int, query string) (github.PullRequest, event.Subject, error) {
	k := fmt.Sprintf("%s#%d", repo, n)
	f.asks = append(f.asks, k+" "+query)
	if err := f.errs[k]; err != nil {
		return github.PullRequest{}, event.Subject{}, err
	}
	pr, ok := f.prs[k]
	if !ok {
		return github.PullRequest{}, event.Subject{}, &github.APIError{Status: http.StatusNotFound, Message: "Not Found"}
	}
	return pr, event.Subject{Repo: repo, PR: n}, nil
}

func openPR(head, title string) github.PullRequest {
	return github.PullRequest{State: "open", Title: title, HTMLURL: "https://github.com/acme/api/pull/1",
		Head: github.Branch{SHA: head}}
}

// received records ask.received events as Decide would.
func received(t *testing.T, j *journal.Journal, seeded bool, links ...string) {
	t.Helper()
	var evs []event.Event
	for i, l := range links {
		repo, n, _ := strings.Cut(l, "#")
		pr := 0
		fmt.Sscan(n, &pr)
		data, _ := json.Marshal(event.AskReceived{Source: "asks", Key: fmt.Sprintf("m%d", i), ItemURL: "https://chat.example/m",
			Repo: repo, PR: pr, Seeded: seeded})
		evs = append(evs, event.Event{DedupKey: "r-" + l, Type: event.TypeAskReceived, SchemaVersion: 1, OccurredAt: t0,
			Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan, Data: data})
	}
	if _, err := j.Append(context.Background(), evs...); err != nil {
		t.Fatal(err)
	}
}

// runOf records a run of the reviewer "claude" on acme/api#pr.
func runOf(t *testing.T, j *journal.Journal, id string, pr int, head, status string, turns int) {
	t.Helper()
	s := event.Subject{Repo: "acme/api", PR: pr, RunID: id}
	st, _ := json.Marshal(event.RunStarted{HeadSHA: head, Reviewer: "claude"})
	fin, _ := json.Marshal(event.RunFinished{HeadSHA: head, Status: status, ErrorKind: event.ErrorReviewer, Turns: turns})
	if _, err := j.Append(context.Background(),
		event.Event{DedupKey: "s-" + id, Type: event.TypeRunStarted, SchemaVersion: 2, OccurredAt: t0.Add(-2 * time.Hour), Subject: s,
			Source: event.SourceEngine, Actor: "me", Agent: event.AgentVidan, Data: st},
		event.Event{DedupKey: "f-" + id, Type: event.TypeRunFinished, SchemaVersion: 2, OccurredAt: t0.Add(-time.Hour), Subject: s,
			Source: event.SourceEngine, Actor: "me", Agent: event.AgentVidan, Data: fin},
	); err != nil {
		t.Fatal(err)
	}
}

func notes(t *testing.T, j *journal.Journal) map[string]inbox.Item {
	t.Helper()
	items, err := inbox.Load(context.Background(), j, false)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]inbox.Item{}
	for _, it := range items {
		out[fmt.Sprintf("%s#%d", it.Repo, it.PR)] = it
	}
	return out
}

func TestConsumer(t *testing.T) {
	ctx := context.Background()
	j := openJournal(t)
	gh := &fakePoller{prs: map[string]github.PullRequest{
		"acme/api#1": openPR("h1", "Add cache"),
		"acme/api#2": openPR("h2", "Fix leak"),
		"acme/api#3": openPR("h3", "Retry"),
		"acme/api#4": {State: "closed", Head: github.Branch{SHA: "h4"}},
	}}
	runOf(t, j, "r2", 2, "h2", event.RunSucceeded, 4)
	runOf(t, j, "r3a", 3, "h3", event.RunFailed, 2)
	runOf(t, j, "r3b", 3, "h3", event.RunFailed, 2)
	received(t, j, true, "acme/api#9")
	received(t, j, false, "acme/api#1", "Acme/API#2", "acme/api#3", "acme/api#4", "acme/api#5", "acme/web#6")
	c := &Consumer{Journal: j, Poller: gh, Repos: map[string]string{"acme/api": "acme/api"}, Reviewer: "claude",
		Now: func() time.Time { return t0 }}

	n, err := c.Pass(ctx)
	if err != nil || n != 3 {
		t.Fatalf("Pass = %d, %v; want 3 accepted (#1, #2, #3)", n, err)
	}
	if want := []string{"acme/api#1 asked", "acme/api#2 asked", "acme/api#3 asked", "acme/api#4 asked", "acme/api#5 asked"}; !slices.Equal(gh.asks, want) {
		t.Errorf("Ensure calls = %v, want %v (none for the seeded ask or acme/web)", gh.asks, want)
	}
	asked, err := j.Read(ctx, journal.Query{Types: []event.Type{event.TypeReviewAsked}})
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 3 {
		t.Fatalf("pr.review_asked = %d, want 3", len(asked))
	}
	var a event.ReviewAsked
	if err := json.Unmarshal(asked[0].Data, &a); err != nil || a.HeadSHA != "h1" || asked[0].Subject != (event.Subject{Repo: "acme/api", PR: 1}) {
		t.Errorf("first ask = %+v %+v (%v)", asked[0].Subject, a, err)
	}

	got := notes(t, j)
	for k, want := range map[string]struct{ kind, title, run string }{
		"acme/api#1": {inbox.KindReviewAsked, "asked: Add cache", ""},
		"acme/api#2": {inbox.KindAskEnded, "asked: Fix leak · already reviewed at h2", "r2"},
		"acme/api#3": {inbox.KindAskEnded, "asked: Retry · not reviewed: head h3 failed too often", ""},
		"acme/api#4": {inbox.KindAskEnded, "asked: acme/api#4 · not reviewed: it is closed", ""},
		"acme/api#5": {inbox.KindAskEnded, "asked: acme/api#5 · not reviewed: GitHub does not show it", ""},
		"acme/web#6": {inbox.KindAskEnded, "asked: acme/web#6 · not reviewed: acme/web has no review rules", ""},
	} {
		it := got[k]
		if it.Kind != want.kind || it.Title != want.title || it.RunID != want.run {
			t.Errorf("%s: note = %q %q run %q; want %q %q run %q", k, it.Kind, it.Title, it.RunID, want.kind, want.title, want.run)
		}
	}
	if _, ok := got["acme/api#9"]; ok {
		t.Error("the seeded ask got a note")
	}

	// Nothing more to do: the cursor moved past everything.
	if n, err := c.Pass(ctx); n != 0 || err != nil || len(gh.asks) != 5 {
		t.Errorf("second Pass = %d, %v after %d Ensure calls; want nothing", n, err, len(gh.asks))
	}
}

// TestConsumerStops: a network error stops the pass at its ask, and the next
// pass takes it again; another error is given up after maxAttempts passes.
func TestConsumerStops(t *testing.T) {
	ctx := context.Background()
	j := openJournal(t)
	gh := &fakePoller{
		prs:  map[string]github.PullRequest{"acme/api#1": openPR("h1", "Add cache"), "acme/api#2": openPR("h2", "Fix")},
		errs: map[string]error{"acme/api#1": &github.NoAnswerError{Err: errors.New("no route to host")}},
	}
	received(t, j, false, "acme/api#1", "acme/api#2")
	c := &Consumer{Journal: j, Poller: gh, Repos: map[string]string{"acme/api": "acme/api"}, Reviewer: "claude",
		Now: func() time.Time { return t0 }}

	for range 5 {
		if n, err := c.Pass(ctx); n != 0 || err == nil {
			t.Fatalf("Pass with GitHub unreachable = %d, %v; want a stop", n, err)
		}
	}
	if len(notes(t, j)) != 0 {
		t.Fatal("an unreachable GitHub gave up the ask")
	}

	gh.errs["acme/api#1"] = errors.New("strange answer")
	for i := range maxAttempts - 1 {
		if _, err := c.Pass(ctx); err == nil {
			t.Fatalf("pass %d: no error", i+1)
		}
	}
	if n, err := c.Pass(ctx); n != 1 || err != nil {
		t.Fatalf("last Pass = %d, %v; want #1 given up and #2 accepted", n, err)
	}
	if it := notes(t, j)["acme/api#1"]; it.Kind != inbox.KindAskEnded || !strings.Contains(it.Title, "strange answer") {
		t.Errorf("#1 note = %+v", it)
	}
}
