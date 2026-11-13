package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

func at(minute int) time.Time { return time.Date(2026, 11, 7, 10, minute, 0, 0, time.UTC) }

func trackingOf(t *testing.T, p *Poller, repo string, number int) tracking {
	t.Helper()
	tr, ok, err := p.tracking(context.Background(), event.Subject{Repo: repo, PR: number})
	if err != nil || !ok {
		t.Fatalf("tracking %s#%d: ok=%v err=%v", repo, number, ok, err)
	}
	return tr
}

func TestDiscoveryStartsTracking(t *testing.T) {
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
	p, _ := newPoller(t, gh, "mine")
	if _, err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := trackingOf(t, p, "acme/api", 7)
	want := tracking{Repo: "acme/api", PR: 7, NodeID: nodeID("acme/api", 7), Open: true}
	if got != want {
		t.Errorf("tracking = %+v, want %+v", got, want)
	}
}

func TestTrackRecordsEveryItemType(t *testing.T) {
	id := nodeID("acme/api", 7)
	team := &github.RequestedReviewer{Typename: "Team", Slug: "core", Organization: &github.Account{Login: "acme"}}
	gh := &fakeGitHub{
		results:     map[string][]github.SearchItem{"mine": {item("acme/api", 7)}},
		reviewTeams: map[string][]string{"PRR_1": {"acme/core"}},
		timelines: map[string]github.Timeline{id: {Found: true, State: "OPEN", Items: []github.TimelineItem{
			{Typename: github.ItemReviewRequested, ID: "RRE_1", CreatedAt: at(1), Actor: &github.Account{Login: "alice"}, RequestedReviewer: team},
			{Typename: github.ItemReviewRequestRemoved, ID: "RRRE_1", CreatedAt: at(2), Actor: &github.Account{Login: "alice"}},
			{Typename: github.ItemConvertToDraft, ID: "CTDE_1", CreatedAt: at(3), Actor: &github.Account{Login: "alice"}},
			{Typename: github.ItemReadyForReview, ID: "RFRE_1", CreatedAt: at(4), Actor: &github.Account{Login: "alice"}},
			{Typename: github.ItemReviewDismissed, ID: "RDE_1", CreatedAt: at(5), Actor: nil, PreviousReviewState: "APPROVED",
				Review: &github.DismissedReview{DatabaseID: 42, Author: &github.Account{Login: "bob"}}},
			{Typename: github.ItemBaseRefChanged, ID: "BRCE_1", CreatedAt: at(6), Actor: &github.Account{Login: "alice"}, PreviousRefName: "main", CurrentRefName: "stack-1"},
			{Typename: github.ItemAutomaticBaseChangeSucceeded, ID: "ABCSE_1", CreatedAt: at(7), OldBase: "stack-1", NewBase: "main"},
			{Typename: github.ItemBaseRefForcePushed, ID: "BRFPE_1", CreatedAt: at(8), Actor: &github.Account{Login: "carol"},
				BeforeCommit: &github.Commit{OID: "b1"}, AfterCommit: &github.Commit{OID: "b2"}, Ref: &github.GitRef{Name: "main"}},
			{Typename: github.ItemClosed, ID: "CE_1", CreatedAt: at(9), Actor: &github.Account{Login: "alice"}, StateReason: "COMPLETED"},
			{Typename: github.ItemReopened, ID: "REE_1", CreatedAt: at(10), Actor: &github.Account{Login: "alice"}},
			{Typename: github.ItemMerged, ID: "ME_1", CreatedAt: at(11), Actor: &github.Account{Login: "alice"}, Commit: &github.Commit{OID: "m1"}},
			{Typename: "LabeledEvent", ID: "LE_1", CreatedAt: at(12)}, // not recorded
		}, Reviews: []github.Review{
			{ID: "PRR_1", DatabaseID: 42, State: "APPROVED", SubmittedAt: at(4).Add(30 * time.Second), Author: &github.Account{Login: "bob"}, Commit: &github.Commit{OID: "h1"}},
		}}},
	}
	p, j := newPoller(t, gh, "mine")
	ctx := context.Background()
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tracked != 1 || res.Events != 12 || res.Cost != 2 {
		t.Errorf("result = %+v, want 1 tracked, 12 events, cost 2 (timeline and the new review's teams)", res)
	}

	byKey := make(map[string]event.Event)
	for _, e := range events(t, j) {
		byKey[e.DedupKey] = e
		if e.Type == event.TypePRDiscovered {
			continue
		}
		if e.Source != event.SourceGitHub || e.Agent != event.AgentHuman || e.SchemaVersion != event.SchemaVersion(e.Type) {
			t.Errorf("%s: source/agent/version = %s/%s/%d", e.Type, e.Source, e.Agent, e.SchemaVersion)
		}
		if e.Subject != (event.Subject{Repo: "acme/api", PR: 7}) {
			t.Errorf("%s: subject = %+v", e.Type, e.Subject)
		}
	}
	checks := []struct {
		key, typ, actor, data string
		occurred              time.Time
	}{
		{"gh:RRE_1", "pr.review_requested", "alice", `{"reviewer":{"kind":"team","login":"acme/core"}}`, at(1)},
		{"gh:RRRE_1", "pr.review_request_removed", "alice", `{"reviewer":{"kind":"unknown"}}`, at(2)},
		{"gh:CTDE_1", "pr.converted_to_draft", "alice", `{}`, at(3)},
		{"gh:RFRE_1", "pr.ready_for_review", "alice", `{}`, at(4)},
		{"gh:RDE_1", "review.dismissed", "ghost", `{"review_id":42,"review_author":"bob","previous_state":"APPROVED"}`, at(5)},
		{"gh:BRCE_1", "pr.base_changed", "alice", `{"from":"main","to":"stack-1","automatic":false}`, at(6)},
		{"gh:ABCSE_1", "pr.base_changed", "ghost", `{"from":"stack-1","to":"main","automatic":true}`, at(7)},
		{"gh:BRFPE_1", "pr.base_force_pushed", "carol", `{"ref":"main","before":"b1","after":"b2"}`, at(8)},
		{"gh:CE_1", "pr.closed", "alice", `{"state_reason":"COMPLETED"}`, at(9)},
		{"gh:REE_1", "pr.reopened", "alice", `{}`, at(10)},
		{"gh:ME_1", "pr.merged", "alice", `{"merge_commit_sha":"m1"}`, at(11)},
		{"gh:PRR_1", "review.submitted", "bob", `{"review_id":42,"state":"APPROVED","commit_sha":"h1","on_behalf_of":["acme/core"]}`, at(4).Add(30 * time.Second)},
	}
	for _, c := range checks {
		e, ok := byKey[c.key]
		if !ok {
			t.Errorf("no event %s", c.key)
			continue
		}
		if string(e.Type) != c.typ || e.Actor != c.actor || string(e.Data) != c.data || !e.OccurredAt.Equal(c.occurred) {
			t.Errorf("%s = %s by %s at %v %s\nwant %s by %s at %v %s", c.key, e.Type, e.Actor, e.OccurredAt, e.Data, c.typ, c.actor, c.occurred, c.data)
		}
	}
	if _, ok := byKey["gh:LE_1"]; ok {
		t.Error("an item type vidan does not track was recorded")
	}
}

func TestTrackAdvancesSince(t *testing.T) {
	id := nodeID("acme/api", 7)
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
	p, j := newPoller(t, gh, "mine")
	ctx := context.Background()
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	review := github.Review{ID: "PRR_1", DatabaseID: 1, State: "COMMENTED", SubmittedAt: at(30), Author: &github.Account{Login: "bob"}}

	// A full page: the next read continues at the last item, without overlap.
	gh.timelines = map[string]github.Timeline{id: {Found: true, State: "OPEN", HasMore: true, Reviews: []github.Review{review},
		Items: []github.TimelineItem{{Typename: github.ItemReadyForReview, ID: "RFRE_1", CreatedAt: at(20)}}}}
	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	if got := trackingOf(t, p, "acme/api", 7).Since; !got.Equal(at(20)) {
		t.Errorf("after a full page, since = %v, want %v", got, at(20))
	}

	// The last page: the next read starts the overlap before the newest item.
	gh.timelines = map[string]github.Timeline{id: {Found: true, State: "OPEN", Reviews: []github.Review{review},
		Items: []github.TimelineItem{{Typename: github.ItemConvertToDraft, ID: "CTDE_1", CreatedAt: at(40)}}}}
	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	if got := trackingOf(t, p, "acme/api", 7).Since; !got.Equal(at(40).Add(-trackOverlap)) {
		t.Errorf("after the last page, since = %v, want %v", got, at(40).Add(-trackOverlap))
	}
	if sent := gh.timelineCalls[1][0].Since; !sent.Equal(at(20)) {
		t.Errorf("second read asked since %v, want %v", sent, at(20))
	}

	// Nothing new: since stays, and the review seen on every read is recorded once.
	gh.timelines = map[string]github.Timeline{id: {Found: true, State: "OPEN", Reviews: []github.Review{review}}}
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != 0 {
		t.Errorf("a read with nothing new recorded %d events", res.Events)
	}
	if got := trackingOf(t, p, "acme/api", 7).Since; !got.Equal(at(40).Add(-trackOverlap)) {
		t.Errorf("since moved to %v on an empty read", got)
	}
	reviews := 0
	for _, e := range events(t, j) {
		if e.Type == event.TypeReviewSubmitted {
			reviews++
		}
	}
	if reviews != 1 {
		t.Errorf("recorded %d review events, want 1", reviews)
	}
}

func TestTrackStopsAfterMergeOrDeletion(t *testing.T) {
	gh := &fakeGitHub{
		results: map[string][]github.SearchItem{"mine": {item("acme/api", 1), item("acme/api", 2), item("acme/api", 3)}},
		timelines: map[string]github.Timeline{
			nodeID("acme/api", 1): {Found: true, State: "MERGED", Items: []github.TimelineItem{
				{Typename: github.ItemMerged, ID: "ME_1", CreatedAt: at(1), Commit: &github.Commit{OID: "m1"}}}},
			nodeID("acme/api", 2): {Found: false},
		},
	}
	p, _ := newPoller(t, gh, "mine")
	ctx := context.Background()
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tracked != 3 || res.Closed != 2 || res.Events != 1 {
		t.Errorf("result = %+v, want 3 tracked, 2 closed, the merge recorded", res)
	}

	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	last := gh.timelineCalls[len(gh.timelineCalls)-1]
	if len(last) != 1 || last[0].NodeID != nodeID("acme/api", 3) {
		t.Errorf("second pass read %v, want only the open pull request", last)
	}
}

func TestDiscoveryRetracks(t *testing.T) {
	ctx := context.Background()

	t.Run("pull request discovered before tracking existed", func(t *testing.T) {
		gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
		p, j := newPoller(t, gh, "mine")
		subject := event.Subject{Repo: "acme/api", PR: 7}
		legacy := githubEvent(event.TypePRDiscovered, event.DerivedKey(event.TypePRDiscovered, subject), at(0), subject, "alice", []byte(`{}`))
		if _, err := j.Append(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		if got := trackingOf(t, p, "acme/api", 7); !got.Open || got.NodeID != nodeID("acme/api", 7) {
			t.Errorf("tracking = %+v, want open", got)
		}
		if len(gh.pulls) != 0 {
			t.Errorf("fetched %v; a known pull request should cost no request", gh.pulls)
		}
	})

	t.Run("closed pull request found open again", func(t *testing.T) {
		id := nodeID("acme/api", 7)
		gh := &fakeGitHub{
			results:   map[string][]github.SearchItem{"mine": {item("acme/api", 7)}},
			timelines: map[string]github.Timeline{id: {Found: true, State: "CLOSED", Items: []github.TimelineItem{{Typename: github.ItemClosed, ID: "CE_1", CreatedAt: at(10)}}}},
		}
		p, _ := newPoller(t, gh, "mine")
		if _, err := p.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Track(ctx); err != nil {
			t.Fatal(err)
		}
		if trackingOf(t, p, "acme/api", 7).Open {
			t.Fatal("still tracked after closing")
		}

		if _, err := p.Discover(ctx); err != nil { // search finds it open again
			t.Fatal(err)
		}
		got := trackingOf(t, p, "acme/api", 7)
		if !got.Open || !got.Since.Equal(at(10).Add(-trackOverlap)) {
			t.Errorf("tracking = %+v, want open again, continuing where it stopped", got)
		}
	})
}

func TestTrackReadsInBatches(t *testing.T) {
	var items []github.SearchItem
	for n := 1; n <= github.MaxTimelinesPerQuery+5; n++ {
		items = append(items, item("acme/api", n))
	}
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": items}}
	p, _ := newPoller(t, gh, "mine")
	ctx := context.Background()
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.timelineCalls) != 2 || len(gh.timelineCalls[0]) != github.MaxTimelinesPerQuery || len(gh.timelineCalls[1]) != 5 {
		t.Errorf("batches = %d calls of %v", len(gh.timelineCalls), batchSizes(gh.timelineCalls))
	}
	if res.Tracked != github.MaxTimelinesPerQuery+5 || res.Cost != 2 {
		t.Errorf("result = %+v", res)
	}

	gh.timelineCalls = nil
	gh.timelineErr = &github.RateLimitError{Resource: "graphql", Wait: time.Minute}
	if _, err := p.Track(ctx); err == nil {
		t.Fatal("no error under a rate limit")
	}
	if len(gh.timelineCalls) != 1 {
		t.Errorf("made %d calls under a rate limit, want the pass to stop after 1", len(gh.timelineCalls))
	}
}

func batchSizes(calls [][]github.TimelineRequest) string {
	var sizes []int
	for _, c := range calls {
		sizes = append(sizes, len(c))
	}
	return fmt.Sprint(sizes)
}

func TestTrackingCursorRoundTrip(t *testing.T) {
	in := tracking{Repo: "acme/api", PR: 7, NodeID: "PR_x", Open: true, Since: at(5)}
	c, err := in.cursor()
	if err != nil {
		t.Fatal(err)
	}
	if c.Key != "track/acme/api#7" {
		t.Errorf("key = %s", c.Key)
	}
	var out tracking
	if err := json.Unmarshal([]byte(c.Value), &out); err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("round trip = %+v, want %+v", out, in)
	}
	zero, _ := tracking{Repo: "acme/api", PR: 7}.cursor()
	if want := `{"repo":"acme/api","pr":7,"node_id":"","open":false}`; zero.Value != want {
		t.Errorf("zero since encodes as %s, want it omitted: %s", zero.Value, want)
	}
}

func TestTrackSkipsUnwatchedRepositories(t *testing.T) {
	ctx := context.Background()
	api, web := nodeID("acme/api", 7), nodeID("acme/web", 3)
	gh := &fakeGitHub{
		results: map[string][]github.SearchItem{"mine": {item("acme/api", 7), item("acme/web", 3)}},
		timelines: map[string]github.Timeline{web: {Found: true, State: "OPEN", Items: []github.TimelineItem{
			{Typename: github.ItemReadyForReview, ID: "RFR_1", CreatedAt: at(10), Actor: &github.Account{Login: "bob"}},
		}}},
	}
	j := openJournal(t)
	both := watch(gh, j, repo("acme/api", "mine"), repo("acme/web", "mine"))
	if _, err := both.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := both.Track(ctx); err != nil {
		t.Fatal(err)
	}
	cursor := func() string {
		t.Helper()
		v, ok, err := j.Cursor(ctx, trackKey(event.Subject{Repo: "acme/web", PR: 3}))
		if err != nil || !ok {
			t.Fatalf("cursor of acme/web#3: ok=%v err=%v", ok, err)
		}
		return v
	}
	before := cursor()

	// acme/web is removed from the configuration: its pull request is not read.
	gh.timelineCalls = nil
	res, err := watch(gh, j, repo("acme/api", "mine")).Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tracked != 1 || res.Unwatched != 1 {
		t.Errorf("result = %+v, want 1 tracked, 1 unwatched", res)
	}
	if len(gh.timelineCalls) != 1 || len(gh.timelineCalls[0]) != 1 || gh.timelineCalls[0][0].NodeID != api {
		t.Errorf("read %v, want only acme/api#7", gh.timelineCalls)
	}
	if after := cursor(); after != before {
		t.Errorf("cursor of the unwatched pull request changed:\n %s\nto\n %s", before, after)
	}

	// Watched again, it is read from where tracking stopped.
	gh.timelineCalls = nil
	if _, err := both.Track(ctx); err != nil {
		t.Fatal(err)
	}
	var since time.Time
	for _, r := range gh.timelineCalls[0] {
		if r.NodeID == web {
			since = r.Since
		}
	}
	if want := at(10).Add(-trackOverlap); !since.Equal(want) {
		t.Errorf("acme/web#3 read since %v, want %v", since, want)
	}
}

func TestTrackBatchesOnlyWatchedPullRequests(t *testing.T) {
	ctx := context.Background()
	n := github.MaxTimelinesPerQuery + 5
	gh := &fakeGitHub{timelines: make(map[string]github.Timeline)}
	var items []github.SearchItem
	for i := 1; i <= n; i++ {
		// Interleave the repositories, each pull request with an item of its own time.
		for _, repo := range []string{"acme/api", "acme/web"} {
			items = append(items, item(repo, i))
			gh.timelines[nodeID(repo, i)] = github.Timeline{Found: true, State: "OPEN", Items: []github.TimelineItem{
				{Typename: github.ItemReadyForReview, ID: fmt.Sprintf("RFR_%s_%d", repo, i), CreatedAt: at(i), Actor: &github.Account{Login: "bob"}},
			}}
		}
	}
	gh.results = map[string][]github.SearchItem{"mine": items}
	j := openJournal(t)
	if _, err := watch(gh, j, repo("acme/api", "mine"), repo("acme/web", "mine")).Discover(ctx); err != nil {
		t.Fatal(err)
	}

	p := watch(gh, j, repo("acme/api", "mine"))
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tracked != n || res.Unwatched != n {
		t.Errorf("result = %+v, want %d tracked and %d unwatched", res, n, n)
	}
	if len(gh.timelineCalls) != 2 || len(gh.timelineCalls[0]) != github.MaxTimelinesPerQuery || len(gh.timelineCalls[1]) != 5 {
		t.Errorf("batches = %v, want only acme/api in full batches", batchSizes(gh.timelineCalls))
	}
	// Each timeline was recorded for its own pull request.
	for i := 1; i <= n; i++ {
		if got, want := trackingOf(t, p, "acme/api", i).Since, at(i).Add(-trackOverlap); !got.Equal(want) {
			t.Errorf("acme/api#%d since %v, want %v", i, got, want)
		}
	}
}

// review is a submitted review by author at minute.
func review(id, author string, minute int) github.Review {
	return github.Review{ID: id, State: "APPROVED", SubmittedAt: at(minute), Author: &github.Account{Login: author}, Commit: &github.Commit{OID: "h1"}}
}

// reviewPayloads returns the payloads of the journal's review.submitted
// events by review node id.
func reviewPayloads(t *testing.T, j *journal.Journal) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, e := range events(t, j) {
		if e.Type == event.TypeReviewSubmitted {
			out[strings.TrimPrefix(e.DedupKey, "gh:")] = string(e.Data)
		}
	}
	return out
}

func TestReviewTeamsAreReadOnceForNewReviews(t *testing.T) {
	ctx := context.Background()
	id := nodeID("acme/api", 7)
	gh := &fakeGitHub{
		results:     map[string][]github.SearchItem{"mine": {item("acme/api", 7)}},
		reviewTeams: map[string][]string{"PRR_1": {"acme/core"}},
		timelines: map[string]github.Timeline{id: {Found: true, State: "OPEN", Reviews: []github.Review{
			review("PRR_1", "bob", 1), review("PRR_2", "carol", 2),
		}}},
	}
	p, j := newPoller(t, gh, "mine")
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(gh.reviewTeamsCalls) != "[[PRR_1 PRR_2]]" {
		t.Errorf("teams read for %v, want one read of both new reviews", gh.reviewTeamsCalls)
	}
	got := reviewPayloads(t, j)
	if !strings.Contains(got["PRR_1"], `"on_behalf_of":["acme/core"]`) || !strings.Contains(got["PRR_2"], `"on_behalf_of":[]`) {
		t.Errorf("payloads = %v, want acme/core for PRR_1 and an empty list (not null) for PRR_2", got)
	}

	// Known reviews cost nothing; a new one is read alone.
	gh.reviewTeamsCalls = nil
	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	if len(gh.reviewTeamsCalls) != 0 {
		t.Errorf("teams read again for known reviews: %v", gh.reviewTeamsCalls)
	}
	tl := gh.timelines[id]
	tl.Reviews = append(tl.Reviews, review("PRR_3", "dave", 3))
	gh.timelines[id] = tl
	if _, err := p.Track(ctx); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(gh.reviewTeamsCalls) != "[[PRR_3]]" {
		t.Errorf("teams read for %v, want only the new review", gh.reviewTeamsCalls)
	}
}

func TestUnreadReviewTeamsHoldBackOnlyNewReviews(t *testing.T) {
	ctx := context.Background()
	id := nodeID("acme/api", 7)
	newFixture := func(t *testing.T) (*fakeGitHub, *Poller, *journal.Journal) {
		gh := &fakeGitHub{
			results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}},
			timelines: map[string]github.Timeline{id: {Found: true, State: "OPEN",
				Items:   []github.TimelineItem{{Typename: github.ItemReadyForReview, ID: "RFR_1", CreatedAt: at(1), Actor: &github.Account{Login: "alice"}}},
				Reviews: []github.Review{review("PRR_1", "bob", 2), review("PRR_2", "carol", 3)},
			}},
		}
		p, j := newPoller(t, gh, "mine")
		if _, err := p.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		return gh, p, j
	}
	typesOf := func(j *journal.Journal) map[event.Type]int {
		n := make(map[event.Type]int)
		for _, e := range events(t, j) {
			n[e.Type]++
		}
		return n
	}

	t.Run("failed read", func(t *testing.T) {
		gh, p, j := newFixture(t)
		gh.reviewTeamsErr = &github.APIError{Status: 502, Message: "Server Error"}
		if _, err := p.Track(ctx); err == nil {
			t.Error("a failed read of review teams is not reported")
		}
		if n := typesOf(j); n[event.TypeReadyForReview] != 1 || n[event.TypeReviewSubmitted] != 0 {
			t.Errorf("recorded %v, want the timeline item and no review", n)
		}
		gh.reviewTeamsErr = nil
		if _, err := p.Track(ctx); err != nil {
			t.Fatal(err)
		}
		if n := typesOf(j); n[event.TypeReviewSubmitted] != 2 {
			t.Errorf("recorded %v, want both reviews on the next pass", n)
		}
	})

	t.Run("review GitHub does not resolve", func(t *testing.T) {
		gh, p, j := newFixture(t)
		gh.unresolved = map[string]bool{"PRR_2": true}
		if _, err := p.Track(ctx); err != nil {
			t.Fatal(err)
		}
		if got := reviewPayloads(t, j); len(got) != 1 || got["PRR_1"] == "" {
			t.Errorf("recorded %v, want only PRR_1", got)
		}
		gh.unresolved = nil
		if _, err := p.Track(ctx); err != nil {
			t.Fatal(err)
		}
		if got := reviewPayloads(t, j); len(got) != 2 {
			t.Errorf("recorded %v, want PRR_2 once GitHub resolves it", got)
		}
	})

	t.Run("rate limit stops the pass after the batch", func(t *testing.T) {
		var items []github.SearchItem
		for n := 1; n <= github.MaxTimelinesPerQuery+1; n++ {
			items = append(items, item("acme/api", n))
		}
		gh := &fakeGitHub{
			results:        map[string][]github.SearchItem{"mine": items},
			timelines:      map[string]github.Timeline{nodeID("acme/api", 1): {Found: true, State: "OPEN", Reviews: []github.Review{review("PRR_1", "bob", 2)}}},
			reviewTeamsErr: &github.RateLimitError{Resource: "graphql", Wait: time.Minute},
		}
		p, j := newPoller(t, gh, "mine")
		if _, err := p.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		res, err := p.Track(ctx)
		if _, limited := github.RateLimitWait(err); !limited {
			t.Errorf("err = %v, want the rate limit", err)
		}
		if len(gh.timelineCalls) != 1 || res.Tracked != github.MaxTimelinesPerQuery {
			t.Errorf("%d timeline reads, %d tracked; want the first batch recorded, then a stop", len(gh.timelineCalls), res.Tracked)
		}
		if got := reviewPayloads(t, j); len(got) != 0 {
			t.Errorf("recorded %v without its teams", got)
		}
	})
}

func TestReviewTeamsAreReadInChunks(t *testing.T) {
	ctx := context.Background()
	var reviews []github.Review
	for n := range github.MaxReviewTeamsPerQuery + 1 {
		reviews = append(reviews, review(fmt.Sprintf("PRR_%d", n), "bob", 1))
	}
	gh := &fakeGitHub{
		results:   map[string][]github.SearchItem{"mine": {item("acme/api", 7)}},
		timelines: map[string]github.Timeline{nodeID("acme/api", 7): {Found: true, State: "OPEN", Reviews: reviews}},
	}
	p, j := newPoller(t, gh, "mine")
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := p.Track(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.reviewTeamsCalls) != 2 || len(gh.reviewTeamsCalls[0]) != github.MaxReviewTeamsPerQuery || len(gh.reviewTeamsCalls[1]) != 1 {
		t.Errorf("teams read in %d calls", len(gh.reviewTeamsCalls))
	}
	if res.Cost != 3 || len(reviewPayloads(t, j)) != github.MaxReviewTeamsPerQuery+1 {
		t.Errorf("cost %d, %d reviews; want 3 (1 timeline + 2 team reads) and all reviews", res.Cost, len(reviewPayloads(t, j)))
	}
}
