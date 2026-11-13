package poller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

// headFixture is one tracked pull request whose branch alice/api:cache the
// tests push to.
type headFixture struct {
	t  *testing.T
	gh *fakeGitHub
	p  *Poller
	j  *journal.Journal
	id string
}

var created = time.Date(2026, 11, 7, 8, 0, 0, 0, time.UTC)

func newHeadFixture(t *testing.T) *headFixture {
	t.Helper()
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}, pushes: map[string][]github.Push{}}
	p, j := newPoller(t, gh, "mine")
	if _, err := p.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &headFixture{t: t, gh: gh, p: p, j: j, id: nodeID("acme/api", 7)}
}

// state sets what GitHub shows for the pull request.
func (f *headFixture) state(head, mergeable, mergeCommit, ci string) {
	f.gh.timelines = map[string]github.Timeline{f.id: {
		Found: true, State: "OPEN", CreatedAt: created,
		HeadSHA: head, HeadRef: "cache", HeadRepo: "alice/api",
		Mergeable: mergeable, MergeCommitSHA: mergeCommit,
		CI: &github.CIStatus{CommitSHA: head, State: ci},
	}}
}

func (f *headFixture) pushed(pushes ...github.Push) { f.gh.pushes["alice/api:cache"] = pushes }

func (f *headFixture) track() TrackResult {
	f.t.Helper()
	res, err := f.p.Track(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

// events returns the journal's events of type typ, decoding their payloads
// into a new value of T each.
func eventsOf[T any](t *testing.T, j *journal.Journal, typ event.Type) ([]event.Event, []T) {
	t.Helper()
	var evs []event.Event
	var payloads []T
	for _, e := range events(t, j) {
		if e.Type != typ {
			continue
		}
		var v T
		if err := json.Unmarshal(e.Data, &v); err != nil {
			t.Fatal(err)
		}
		evs, payloads = append(evs, e), append(payloads, v)
	}
	return evs, payloads
}

func push(id, before, after string, at time.Time, kind string) github.Push {
	return github.Push{NodeID: id, Before: before, After: after, Timestamp: at, Type: kind, Actor: &github.Account{Login: "alice"}}
}

func TestFirstTrackRecordsThePullRequestsPushes(t *testing.T) {
	f := newHeadFixture(t)
	f.state("h3", "MERGEABLE", "m3", "SUCCESS")
	f.pushed( // newest first
		push("PSH_3", "h2", "h3", created.Add(2*time.Hour), "force_push"),
		push("PSH_2", "h1", "h2", created.Add(time.Hour), "push"),
		push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"),   // the head the pull request was opened with
		push("PSH_0", "hx", "h0", created.Add(-5*time.Hour), "push"), // older history of the branch
		push("PSH_9", "zz", "yy", created.Add(3*time.Hour), "push"),  // unrelated: not on the chain
	)
	f.track()

	evs, heads := eventsOf[event.HeadChanged](t, f.j, event.TypeHeadChanged)
	if len(heads) != 3 {
		t.Fatalf("recorded %d head changes, want 3: %+v", len(heads), heads)
	}
	want := []event.HeadChanged{
		{Before: "h0", After: "h1", Activity: "push", TimeSource: "activity"},
		{Before: "h1", After: "h2", Activity: "push", TimeSource: "activity"},
		{Before: "h2", After: "h3", Forced: true, Activity: "force_push", TimeSource: "activity"},
	}
	for i := range want {
		if heads[i] != want[i] {
			t.Errorf("head change %d = %+v, want %+v", i, heads[i], want[i])
		}
	}
	if evs[2].DedupKey != "gh:PSH_3" || evs[2].Actor != "alice" || !evs[2].OccurredAt.Equal(created.Add(2*time.Hour)) {
		t.Errorf("last push event = %+v", evs[2])
	}

	_, merges := eventsOf[event.MergeabilityChanged](t, f.j, event.TypeMergeabilityChanged)
	_, cis := eventsOf[event.CIChanged](t, f.j, event.TypeCIChanged)
	if len(merges) != 1 || merges[0] != (event.MergeabilityChanged{HeadSHA: "h3", Mergeable: "MERGEABLE", MergeCommitSHA: "m3"}) {
		t.Errorf("mergeability = %+v", merges)
	}
	if len(cis) != 1 || cis[0].HeadSHA != "h3" || cis[0].State != "SUCCESS" {
		t.Errorf("CI = %+v", cis)
	}

	// Nothing changed: nothing recorded, and the activity API is not asked.
	calls := f.gh.pushesCalls
	if res := f.track(); res.Events != 0 {
		t.Errorf("an unchanged pass recorded %d events", res.Events)
	}
	if f.gh.pushesCalls != calls {
		t.Error("an unchanged head read the activity API")
	}
}

func TestNewHeadWaitsForItsPush(t *testing.T) {
	f := newHeadFixture(t)
	f.state("h1", "MERGEABLE", "m1", "SUCCESS")
	f.pushed(push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.track()

	// GitHub shows the new head before the activity API shows its push.
	f.state("h2", "UNKNOWN", "", "PENDING")
	f.gh.now = githubNow.Add(time.Minute)
	if res := f.track(); res.Events != 0 {
		t.Fatalf("recorded %d events before the push was shown; want to wait", res.Events)
	}
	if tr := trackingOf(t, f.p, "acme/api", 7); tr.Head != "h1" || !tr.HeadPending.Equal(f.gh.now) {
		t.Errorf("tracking = %+v, want head h1, pending since now", tr)
	}

	f.pushed(push("PSH_2", "h1", "h2", githubNow.Add(30*time.Second), "push"), push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.gh.now = githubNow.Add(2 * time.Minute)
	f.track()

	evs, heads := eventsOf[event.HeadChanged](t, f.j, event.TypeHeadChanged)
	if len(heads) != 2 || heads[1].After != "h2" || heads[1].TimeSource != "activity" || !evs[1].OccurredAt.Equal(githubNow.Add(30*time.Second)) {
		t.Errorf("head changes = %+v, want h1→h2 at the push's time", heads)
	}
	_, cis := eventsOf[event.CIChanged](t, f.j, event.TypeCIChanged)
	if len(cis) != 2 || cis[1].HeadSHA != "h2" {
		t.Errorf("CI = %+v, want the new head's state once the head is recorded", cis)
	}
	if tr := trackingOf(t, f.p, "acme/api", 7); tr.Head != "h2" || !tr.HeadPending.IsZero() {
		t.Errorf("tracking = %+v", tr)
	}
}

func TestReplacedPendingHeadWaitsAgain(t *testing.T) {
	f := newHeadFixture(t)
	f.state("h1", "MERGEABLE", "m1", "SUCCESS")
	f.pushed(push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.track()

	// h2 waits for its push.
	f.state("h2", "UNKNOWN", "", "PENDING")
	f.gh.now = githubNow.Add(time.Minute)
	f.track()

	// h3 replaces it while vidan is stopped; after the restart, past h2's
	// wait, the activity API fails for a moment.
	f.state("h3", "UNKNOWN", "", "PENDING")
	f.gh.now = githubNow.Add(time.Minute + headWait + time.Hour)
	f.gh.pushesErr = &github.APIError{Status: 502, Message: "Server Error"}
	if res := f.track(); res.Events != 0 {
		t.Fatalf("recorded %d events; want h3 to wait for its own push", res.Events)
	}
	if tr := trackingOf(t, f.p, "acme/api", 7); tr.Head != "h1" || tr.HeadPendingSHA != "h3" || !tr.HeadPending.Equal(f.gh.now) {
		t.Errorf("tracking = %+v, want h3 pending since now", tr)
	}

	// The pushes appear: both are recorded with their own times.
	f.gh.pushesErr = nil
	f.pushed(
		push("PSH_3", "h2", "h3", githubNow.Add(30*time.Minute), "push"),
		push("PSH_2", "h1", "h2", githubNow.Add(30*time.Second), "push"),
		push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.gh.now = f.gh.now.Add(time.Minute)
	f.track()
	evs, heads := eventsOf[event.HeadChanged](t, f.j, event.TypeHeadChanged)
	if len(heads) != 3 || heads[1].After != "h2" || heads[2].After != "h3" ||
		heads[1].TimeSource != "activity" || heads[2].TimeSource != "activity" ||
		!evs[2].OccurredAt.Equal(githubNow.Add(30*time.Minute)) {
		t.Errorf("head changes = %+v, want h1→h2→h3 at the pushes' times", heads)
	}
	if tr := trackingOf(t, f.p, "acme/api", 7); tr.Head != "h3" || !tr.HeadPending.IsZero() || tr.HeadPendingSHA != "" {
		t.Errorf("tracking = %+v, want h3 recorded, nothing pending", tr)
	}
}

func TestHeadFallsBackToObservedTime(t *testing.T) {
	t.Run("after waiting", func(t *testing.T) {
		f := newHeadFixture(t)
		f.state("h1", "MERGEABLE", "m1", "SUCCESS")
		f.pushed(push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
		f.track()

		f.state("h2", "MERGEABLE", "m2", "SUCCESS")
		seen := githubNow.Add(time.Minute)
		f.gh.now = seen
		f.track()
		f.gh.now = seen.Add(headWait)
		f.track()

		evs, heads := eventsOf[event.HeadChanged](t, f.j, event.TypeHeadChanged)
		if len(heads) != 2 || heads[1] != (event.HeadChanged{Before: "h1", After: "h2", TimeSource: "observed"}) {
			t.Fatalf("head changes = %+v", heads)
		}
		if !evs[1].OccurredAt.Equal(seen) || evs[1].Actor != "github" {
			t.Errorf("observed change at %v by %s, want when first seen (%v) by github", evs[1].OccurredAt, evs[1].Actor, seen)
		}
	})

	t.Run("passing error waits", func(t *testing.T) {
		f := newHeadFixture(t)
		f.gh.pushesErr = &github.APIError{Status: 502, Message: "Server Error"}
		f.state("h1", "MERGEABLE", "m1", "SUCCESS")
		if res := f.track(); res.Events != 0 {
			t.Errorf("a 502 from the activity API recorded %d events; want to wait", res.Events)
		}
		if tr := trackingOf(t, f.p, "acme/api", 7); tr.Head != "" || tr.HeadPending.IsZero() {
			t.Errorf("tracking = %+v, want the head pending", tr)
		}
	})

	t.Run("fork that cannot be read", func(t *testing.T) {
		f := newHeadFixture(t)
		f.gh.pushesErr = &github.APIError{Status: 404, Message: "Not Found"}
		f.state("h1", "MERGEABLE", "m1", "SUCCESS")
		f.track()
		_, heads := eventsOf[event.HeadChanged](t, f.j, event.TypeHeadChanged)
		if len(heads) != 1 || heads[0] != (event.HeadChanged{After: "h1", TimeSource: "observed"}) {
			t.Errorf("head changes = %+v, want h1 observed at once", heads)
		}
	})
}

func TestSnapshotStatesThatReturnAreRecordedAgain(t *testing.T) {
	f := newHeadFixture(t)
	f.pushed(push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	for i, ci := range []string{"PENDING", "SUCCESS", "PENDING", ""} {
		f.state("h1", "MERGEABLE", "m1", ci)
		f.gh.now = githubNow.Add(time.Duration(i) * time.Minute)
		f.track()
	}
	_, cis := eventsOf[event.CIChanged](t, f.j, event.TypeCIChanged)
	var states []string
	for _, c := range cis {
		states = append(states, c.State)
	}
	if len(states) != 4 || states[0] != "PENDING" || states[1] != "SUCCESS" || states[2] != "PENDING" || states[3] != "none" {
		t.Errorf("CI states = %v, want PENDING SUCCESS PENDING none", states)
	}

	// The head goes h1 → h2 → h1, and the mergeability of h1 is recorded
	// for each time it is the head, even when it is the same.
	f.state("h2", "MERGEABLE", "m1", "none")
	f.pushed(push("PSH_2", "h1", "h2", githubNow.Add(10*time.Minute), "push"), push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.track()
	f.state("h1", "MERGEABLE", "m1", "none")
	f.pushed(push("PSH_3", "h2", "h1", githubNow.Add(20*time.Minute), "force_push"), push("PSH_2", "h1", "h2", githubNow.Add(10*time.Minute), "push"), push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.track()
	_, merges := eventsOf[event.MergeabilityChanged](t, f.j, event.TypeMergeabilityChanged)
	var mergeHeads []string
	for _, m := range merges {
		mergeHeads = append(mergeHeads, m.HeadSHA)
	}
	if len(mergeHeads) != 3 || mergeHeads[0] != "h1" || mergeHeads[1] != "h2" || mergeHeads[2] != "h1" {
		t.Errorf("mergeability heads = %v, want h1 h2 h1", mergeHeads)
	}
}

func TestSnapshotSkipsInconsistentAndClosedPullRequests(t *testing.T) {
	f := newHeadFixture(t)
	f.pushed(push("PSH_1", "h0", "h1", created.Add(-time.Hour), "push"))
	f.state("h1", "MERGEABLE", "m1", "SUCCESS")
	tl := f.gh.timelines[f.id]
	tl.CI.CommitSHA = "h0" // the rollup of a commit that is no longer the head
	f.gh.timelines[f.id] = tl
	f.track()
	if _, cis := eventsOf[event.CIChanged](t, f.j, event.TypeCIChanged); len(cis) != 0 {
		t.Errorf("recorded CI of another commit than the head: %+v", cis)
	}

	tl.State = "MERGED"
	tl.CI.CommitSHA = "h1"
	f.gh.timelines[f.id] = tl
	f.track()
	if _, cis := eventsOf[event.CIChanged](t, f.j, event.TypeCIChanged); len(cis) != 0 {
		t.Errorf("recorded CI of a merged pull request: %+v", cis)
	}
}

func TestEventsOfAPassAreOrderedByTime(t *testing.T) {
	f := newHeadFixture(t)
	f.state("h1", "MERGEABLE", "m1", "SUCCESS")
	tl := f.gh.timelines[f.id]
	tl.Items = []github.TimelineItem{{Typename: github.ItemReadyForReview, ID: "RFRE_1", CreatedAt: created.Add(3 * time.Hour)}}
	tl.Reviews = []github.Review{{ID: "PRR_1", DatabaseID: 1, State: "APPROVED", SubmittedAt: created.Add(4 * time.Hour)}}
	f.gh.timelines[f.id] = tl
	f.pushed(push("PSH_1", "h0", "h1", created.Add(time.Hour), "push"))
	f.track()

	var prev time.Time
	for _, e := range events(t, f.j) {
		if e.Type == event.TypePRDiscovered {
			continue
		}
		if e.OccurredAt.Before(prev) {
			t.Errorf("%s at %v comes after an event at %v", e.Type, e.OccurredAt, prev)
		}
		prev = e.OccurredAt
	}
}

func TestPushChain(t *testing.T) {
	pushes := []github.Push{ // newest first
		push("4", "c", "d", created.Add(4*time.Hour), "push"),
		push("3", "b", "c", created.Add(3*time.Hour), "push"),
		push("2", "a", "b", created.Add(2*time.Hour), "push"),
		push("1", "", "a", created.Add(-time.Hour), "branch_creation"),
	}
	ids := func(chain []github.Push) (out []string) {
		for _, p := range chain {
			out = append(out, p.NodeID)
		}
		return out
	}
	tests := []struct {
		name, known, head string
		want              []string
	}{
		{"from the known head", "b", "d", []string{"3", "4"}},
		{"first track goes back to the opening head", "", "d", []string{"1", "2", "3", "4"}},
		{"head not shown yet", "d", "e", nil},
		{"known head beyond the page", "z", "d", []string{"1", "2", "3", "4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ids(pushChain(pushes, tt.known, tt.head, created))
			if len(got) != len(tt.want) {
				t.Fatalf("chain = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("chain = %v, want %v", got, tt.want)
				}
			}
		})
	}
}
