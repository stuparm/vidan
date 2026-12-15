package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

var githubNow = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)

// fakeGitHub answers searches from fixed tables, counts pull request
// fetches, and serves timelines by node id.
type fakeGitHub struct {
	// results and failures are keyed by the query without its repo:
	// qualifier; like GitHub, the fake returns only the items of that
	// repository. raw is keyed by the query as sent and returned as it is.
	results  map[string][]github.SearchItem
	failures map[string]error
	raw      map[string][]github.SearchItem
	searches []string       // every query sent, in order
	pulls    map[string]int // fetches per "owner/name#number"

	timelines     map[string]github.Timeline // by node id; missing means an empty open timeline
	timelineErr   error
	timelineCalls [][]github.TimelineRequest

	pushes      map[string][]github.Push // by "owner/name:branch", newest first
	pushesErr   error
	pushesCalls int

	// The teams of reviews, by review node id; an id missing here is answered
	// with no teams, and one in unresolved is left out of the answer.
	reviewTeams      map[string][]string
	unresolved       map[string]bool
	reviewTeamsErr   error
	reviewTeamsCalls [][]string

	viewerErr error

	now time.Time // GitHub's clock; githubNow when zero
}

func (f *fakeGitHub) BranchPushes(_ context.Context, repo, branch string) ([]github.Push, error) {
	f.pushesCalls++
	if f.pushesErr != nil {
		return nil, f.pushesErr
	}
	return f.pushes[repo+":"+branch], nil
}

func (f *fakeGitHub) Timelines(_ context.Context, reqs []github.TimelineRequest) ([]github.Timeline, github.RateLimit, error) {
	f.timelineCalls = append(f.timelineCalls, reqs)
	if f.timelineErr != nil {
		return nil, github.RateLimit{}, f.timelineErr
	}
	out := make([]github.Timeline, len(reqs))
	for i, r := range reqs {
		tl, ok := f.timelines[r.NodeID]
		if !ok {
			tl = github.Timeline{Found: true, State: "OPEN"}
		}
		tl.NodeID = r.NodeID
		out[i] = tl
	}
	return out, github.RateLimit{Cost: 1, Remaining: 4999}, nil
}

func (f *fakeGitHub) Viewer(context.Context) (github.Viewer, error) {
	if f.viewerErr != nil {
		return github.Viewer{}, f.viewerErr
	}
	return github.Viewer{Login: "alice", NodeID: "U_alice"}, nil
}

func (f *fakeGitHub) ReviewTeams(_ context.Context, ids []string) (map[string][]string, github.RateLimit, error) {
	f.reviewTeamsCalls = append(f.reviewTeamsCalls, ids)
	if f.reviewTeamsErr != nil {
		return nil, github.RateLimit{}, f.reviewTeamsErr
	}
	out := make(map[string][]string, len(ids))
	for _, id := range ids {
		if f.unresolved[id] {
			continue
		}
		teams := f.reviewTeams[id]
		if teams == nil {
			teams = []string{}
		}
		out[id] = teams
	}
	return out, github.RateLimit{Cost: 1, Remaining: 4998}, nil
}

func (f *fakeGitHub) SearchPullRequests(_ context.Context, query string) (github.SearchResult, error) {
	f.searches = append(f.searches, query)
	if items, ok := f.raw[query]; ok {
		return github.SearchResult{Total: len(items), Items: items}, nil
	}
	base, repo, ok := strings.Cut(query, " repo:")
	if !ok || repo == "" || strings.Contains(repo, " ") {
		return github.SearchResult{}, fmt.Errorf("fake: query %q does not end with a repo: qualifier", query)
	}
	if err := f.failures[base]; err != nil {
		return github.SearchResult{}, err
	}
	var items []github.SearchItem
	for _, it := range f.results[base] {
		if strings.EqualFold(it.Repo, repo) {
			items = append(items, it)
		}
	}
	return github.SearchResult{Total: len(items), Items: items}, nil
}

func (f *fakeGitHub) PullRequest(_ context.Context, repo string, number int) (github.PullRequest, error) {
	f.pulls[fmt.Sprintf("%s#%d", repo, number)]++
	return github.PullRequest{
		NodeID:    nodeID(repo, number),
		Number:    number,
		Title:     "Add cache",
		State:     "open",
		HTMLURL:   fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		CreatedAt: githubNow.Add(-time.Hour),
		User:      github.User{Login: "alice"},
		Base:      github.Branch{Ref: "main", SHA: "base1", Repo: &github.Repository{FullName: repo}},
		Head:      github.Branch{Ref: "cache", SHA: "head1", Repo: &github.Repository{FullName: "alice/api"}},
	}, nil
}

func (f *fakeGitHub) Now() time.Time {
	if f.now.IsZero() {
		return githubNow
	}
	return f.now
}

func nodeID(repo string, number int) string { return fmt.Sprintf("PR_%s_%d", repo, number) }

func item(repo string, number int) github.SearchItem {
	return github.SearchItem{NodeID: nodeID(repo, number), Repo: repo, Number: number, State: "open"}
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

// watch returns a poller on j that watches repos.
func watch(gh *fakeGitHub, j *journal.Journal, repos ...Repo) *Poller {
	if gh.pulls == nil {
		gh.pulls = make(map[string]int)
	}
	return New(gh, j, repos, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func repo(name string, queries ...string) Repo { return Repo{Name: name, Queries: queries} }

// newPoller returns a poller on a new journal that watches acme/api and
// acme/web, each with the given queries.
func newPoller(t *testing.T, gh *fakeGitHub, queries ...string) (*Poller, *journal.Journal) {
	t.Helper()
	j := openJournal(t)
	return watch(gh, j, repo("acme/api", queries...), repo("acme/web", queries...)), j
}

func events(t *testing.T, j *journal.Journal) []event.Event {
	t.Helper()
	evs, err := j.Read(context.Background(), journal.Query{})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestDiscoverRecordsEachPullRequestOnce(t *testing.T) {
	gh := &fakeGitHub{results: map[string][]github.SearchItem{
		"mine": {item("acme/api", 7), item("acme/web", 3)},
		"team": {item("acme/api", 7)}, // also found by the first query
	}}
	p, j := newPoller(t, gh, "mine", "team")
	ctx := context.Background()

	res, err := p.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res != (DiscoverResult{Found: 2, New: 2}) {
		t.Errorf("first pass = %+v, want 2 found, 2 new", res)
	}

	// The next pass finds the same pull requests: nothing new, and no fetch.
	res, err = p.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res != (DiscoverResult{Found: 2, New: 0}) {
		t.Errorf("second pass = %+v, want 2 found, 0 new", res)
	}
	for pr, n := range gh.pulls {
		if n != 1 {
			t.Errorf("%s fetched %d times, want once", pr, n)
		}
	}
	if n := len(events(t, j)); n != 2 {
		t.Errorf("journal has %d events, want 2", n)
	}
}

func TestDiscoveredEvent(t *testing.T) {
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
	p, j := newPoller(t, gh, "mine")
	if _, err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}

	evs := events(t, j)
	if len(evs) != 1 {
		t.Fatalf("journal has %d events, want 1", len(evs))
	}
	e := evs[0]
	if e.Type != event.TypePRDiscovered || e.SchemaVersion != event.SchemaVersion(event.TypePRDiscovered) {
		t.Errorf("type = %s v%d", e.Type, e.SchemaVersion)
	}
	if e.Subject != (event.Subject{Repo: "acme/api", PR: 7}) {
		t.Errorf("subject = %+v", e.Subject)
	}
	if e.Source != event.SourceGitHub || e.Actor != "alice" || e.Agent != event.AgentHuman {
		t.Errorf("source/actor/agent = %s/%s/%s", e.Source, e.Actor, e.Agent)
	}
	if !e.OccurredAt.Equal(githubNow) {
		t.Errorf("occurred_at = %v, want GitHub's clock %v", e.OccurredAt, githubNow)
	}

	var got event.PRDiscovered
	if err := json.Unmarshal(e.Data, &got); err != nil {
		t.Fatal(err)
	}
	want := event.PRDiscovered{
		NodeID: "PR_acme/api_7", Title: "Add cache", Author: "alice", URL: "https://github.com/acme/api/pull/7",
		State: "open", BaseRef: "main", BaseSHA: "base1", HeadRef: "cache", HeadSHA: "head1",
		HeadRepo: "alice/api", CreatedAt: githubNow.Add(-time.Hour), Query: "mine repo:acme/api",
	}
	if !got.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("created_at = %v, want %v", got.CreatedAt, want.CreatedAt)
	}
	got.CreatedAt = want.CreatedAt
	if got != want {
		t.Errorf("payload =\n %+v\nwant\n %+v", got, want)
	}
}

func TestFailingQueryDoesNotStopTheOthers(t *testing.T) {
	gh := &fakeGitHub{
		results:  map[string][]github.SearchItem{"good": {item("acme/api", 7)}},
		failures: map[string]error{"bad": &github.APIError{Status: 422, Message: "invalid team"}},
	}
	p, _ := newPoller(t, gh, "bad", "good")

	res, err := p.Discover(context.Background())
	var apiErr *github.APIError
	if !errors.As(err, &apiErr) {
		t.Errorf("err = %v, want the failing query's APIError", err)
	}
	if res.New != 1 {
		t.Errorf("new = %d, want 1 from the good query", res.New)
	}
}

func TestRateLimitStopsThePass(t *testing.T) {
	gh := &fakeGitHub{
		results:  map[string][]github.SearchItem{"later": {item("acme/api", 7)}},
		failures: map[string]error{"first": &github.RateLimitError{Resource: "search", Wait: 40 * time.Second}},
	}
	p, _ := newPoller(t, gh, "first", "later")

	res, err := p.Discover(context.Background())
	if wait, limited := github.RateLimitWait(err); !limited || wait != 40*time.Second {
		t.Errorf("RateLimitWait = %s, %v; want 40s", wait, limited)
	}
	if res.Found != 0 {
		t.Errorf("found = %d, want 0: the pass should stop at the rate limit", res.Found)
	}
}

func TestDiscoverLimitsQueriesToTheirRepository(t *testing.T) {
	gh := &fakeGitHub{}
	p := watch(gh, openJournal(t),
		repo("acme/api", "mine", "team-core"),
		repo("acme/web", "mine"))
	if _, err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"mine repo:acme/api", "team-core repo:acme/api", "mine repo:acme/web"}
	if !slices.Equal(gh.searches, want) {
		t.Errorf("queries sent = %q, want %q", gh.searches, want)
	}
}

func TestDiscoverSkipsOtherRepositories(t *testing.T) {
	ctx := context.Background()

	t.Run("not recorded", func(t *testing.T) {
		// A search for acme/api that also returns pull requests of acme/web,
		// which is watched, and of acme/other, which is not.
		gh := &fakeGitHub{raw: map[string][]github.SearchItem{
			"mine repo:acme/api": {item("acme/api", 7), item("acme/web", 3), item("acme/other", 1)},
		}}
		j := openJournal(t)
		p := watch(gh, j, repo("acme/api", "mine"), repo("acme/web"))
		res, err := p.Discover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res != (DiscoverResult{Found: 1, New: 1}) {
			t.Errorf("result = %+v, want only acme/api#7", res)
		}
		if len(gh.pulls) != 1 || gh.pulls["acme/api#7"] != 1 {
			t.Errorf("fetched %v, want only acme/api#7", gh.pulls)
		}
		if evs := events(t, j); len(evs) != 1 || evs[0].Subject != (event.Subject{Repo: "acme/api", PR: 7}) {
			t.Errorf("journal = %v, want only acme/api#7", evs)
		}
	})

	t.Run("a known closed pull request is not tracked again", func(t *testing.T) {
		id := nodeID("acme/web", 3)
		gh := &fakeGitHub{
			results:   map[string][]github.SearchItem{"mine": {item("acme/web", 3)}},
			timelines: map[string]github.Timeline{id: {Found: true, State: "CLOSED", Items: []github.TimelineItem{{Typename: github.ItemClosed, ID: "CE_1", CreatedAt: at(10)}}}},
		}
		j := openJournal(t)
		both := watch(gh, j, repo("acme/api", "mine"), repo("acme/web", "mine"))
		if _, err := both.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := both.Track(ctx); err != nil {
			t.Fatal(err)
		}

		// acme/web is no longer watched, and a search for acme/api returns
		// the pull request open again.
		gh.raw = map[string][]github.SearchItem{"mine repo:acme/api": {item("acme/web", 3)}}
		apiOnly := watch(gh, j, repo("acme/api", "mine"))
		if _, err := apiOnly.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		if trackingOf(t, apiOnly, "acme/web", 3).Open {
			t.Error("a pull request of an unwatched repository is tracked again")
		}
	})
}

func TestRepositoryNamesIgnoreCase(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
	p := watch(gh, openJournal(t), repo("Acme/Api", "mine"))

	discovered, err := p.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if discovered.New != 1 {
		t.Errorf("discovered %+v, want acme/api#7 found by the query for Acme/Api", discovered)
	}
	tracked, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tracked.Tracked != 1 || tracked.Unwatched != 0 {
		t.Errorf("tracked %+v, want acme/api#7 tracked as part of Acme/Api", tracked)
	}
}

// TestEnsure: an asked pull request no query finds is discovered (query
// "asked") and tracked, once; its repository is spelled as GitHub spells it;
// an unwatched repository is refused.
func TestEnsure(t *testing.T) {
	gh := &fakeGitHub{}
	p, j := newPoller(t, gh)
	ctx := context.Background()

	pr, subject, err := p.Ensure(ctx, "ACME/api", 7, "asked")
	if err != nil {
		t.Fatal(err)
	}
	if subject != (event.Subject{Repo: "ACME/api", PR: 7}) || pr.Head.SHA != "head1" {
		t.Fatalf("Ensure = %+v %+v", subject, pr)
	}
	evs := events(t, j)
	if len(evs) != 1 || evs[0].Type != event.TypePRDiscovered {
		t.Fatalf("events = %+v, want one pr.discovered", evs)
	}
	var d event.PRDiscovered
	if err := json.Unmarshal(evs[0].Data, &d); err != nil || d.Query != "asked" || d.HeadSHA != "head1" {
		t.Errorf("pr.discovered = %+v (%v)", d, err)
	}
	if _, tracked, err := p.tracking(ctx, subject); err != nil || !tracked {
		t.Errorf("tracked = %v (%v), want a tracking cursor", tracked, err)
	}

	// Again: GitHub is read (the head may have moved), nothing is recorded.
	if _, _, err := p.Ensure(ctx, "ACME/api", 7, "asked"); err != nil {
		t.Fatal(err)
	}
	if n := len(events(t, j)); n != 1 || gh.pulls["ACME/api#7"] != 2 {
		t.Errorf("after a second Ensure: %d events, %d reads; want 1 and 2", n, gh.pulls["ACME/api#7"])
	}

	if _, _, err := p.Ensure(ctx, "acme/other", 1, "asked"); err == nil {
		t.Error("Ensure of an unwatched repository succeeded")
	}
}
