package queue

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
)

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// at is t0 plus h hours.
func at(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }

// now is three days after t0; the window is two days unless a test says
// otherwise.
var now = at(72)

func rules() Rules {
	return Rules{
		Repos: map[string]*RepoRules{
			"acme/api": {UntilReviewedBy: []string{"me", "acme/core"}},
			"acme/web": nil,
		},
		Window: 48 * time.Hour,
	}
}

// journal builds events of acme/api#1 (or another pull request) with
// increasing seqs.
type journal struct {
	t      *testing.T
	repo   string
	pr     int
	events []event.Event
}

func newJournal(t *testing.T) *journal { return &journal{t: t, repo: "acme/api", pr: 1} }

func (j *journal) add(typ event.Type, when time.Time, actor string, payload any) *journal {
	j.t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		j.t.Fatal(err)
	}
	j.events = append(j.events, event.Event{
		Seq: int64(len(j.events) + 1), Type: typ, SchemaVersion: event.SchemaVersion(typ),
		OccurredAt: when, Subject: event.Subject{Repo: j.repo, PR: j.pr}, Actor: actor, Data: data,
	})
	return j
}

func (j *journal) discovered(author string, created time.Time) *journal {
	return j.add(event.TypePRDiscovered, created.Add(time.Minute), author,
		event.PRDiscovered{Title: "Add cache", Author: author, State: "open", CreatedAt: created})
}

// requested records a review request from a login, a team ("org/slug"), or,
// for "?", a reviewer GitHub does not show.
func (j *journal) requested(reviewer string, when time.Time) *journal {
	r := event.Reviewer{Kind: "user", Login: reviewer}
	switch {
	case reviewer == "?":
		r = event.Reviewer{Kind: "unknown"}
	case strings.Contains(reviewer, "/"):
		r.Kind = "team"
	}
	return j.add(event.TypeReviewRequested, when, "alice", event.ReviewRequest{Reviewer: r})
}

func (j *journal) reviewed(id int64, author, state string, when time.Time, teams ...string) *journal {
	if teams == nil {
		teams = []string{}
	}
	return j.add(event.TypeReviewSubmitted, when, author, event.ReviewSubmitted{ReviewID: id, State: state, CommitSHA: "h1", OnBehalfOf: teams})
}

// reviewedV1 is a review recorded before vidan recorded teams.
func (j *journal) reviewedV1(id int64, author, state string, when time.Time) *journal {
	j.add(event.TypeReviewSubmitted, when, author, struct {
		ReviewID  int64  `json:"review_id"`
		State     string `json:"state"`
		CommitSHA string `json:"commit_sha"`
	}{id, state, "h1"})
	j.events[len(j.events)-1].SchemaVersion = 1
	return j
}

func (j *journal) dismissed(id int64, author string, when time.Time) *journal {
	return j.add(event.TypeReviewDismissed, when, "carol", event.ReviewDismissed{ReviewID: id, ReviewAuthor: author, PreviousState: "APPROVED"})
}

func (j *journal) pushed(before string, when time.Time, source string) *journal {
	return j.pushedTo(before, "h2", when, source)
}

func (j *journal) pushedTo(before, after string, when time.Time, source string) *journal {
	j.add(event.TypeHeadChanged, when, "alice", event.HeadChanged{Before: before, After: after, TimeSource: source})
	j.events[len(j.events)-1].ID = "ev-" + after
	return j
}

func (j *journal) build(r Rules, me string) Queue {
	j.t.Helper()
	q, err := Build(j.events, r, me, now)
	if err != nil {
		j.t.Fatal(err)
	}
	return q
}

// stand returns where acme/api#1 (or the journal's pull request) stands.
func (j *journal) stand(r Rules) Entry {
	j.t.Helper()
	q := j.build(r, "me")
	for _, list := range [][]Entry{q.Waiting, q.Others, q.Closed} {
		for _, e := range list {
			if e.Repo == j.repo && e.PR == j.pr {
				return e
			}
		}
	}
	j.t.Fatalf("%s#%d is not in the queue at all", j.repo, j.pr)
	return Entry{}
}

func TestWhetherAPullRequestWaits(t *testing.T) {
	tests := []struct {
		name       string
		journal    func(j *journal)
		rules      func(r *Rules)
		wantReason Reason
		wantFor    string // the entry a Reviewed verdict answers
	}{
		{"requested from the team", func(j *journal) { j.discovered("alice", at(0)).requested("acme/core", at(50)) }, nil, "", ""},
		{"never requested: still waits", func(j *journal) { j.discovered("alice", at(50)) }, nil, "", ""},
		{"approved by me", func(j *journal) {
			j.discovered("alice", at(0)).requested("acme/core", at(1)).reviewed(1, "me", "APPROVED", at(2))
		}, nil, Reviewed, "me"},
		{"changes requested by a colleague for the team", func(j *journal) {
			j.discovered("alice", at(0)).requested("acme/core", at(1)).reviewed(1, "bob", "CHANGES_REQUESTED", at(2), "acme/core")
		}, nil, Reviewed, "acme/core"},
		{"a comment is not a verdict", func(j *journal) {
			j.discovered("alice", at(49)).reviewed(1, "me", "COMMENTED", at(50))
		}, nil, "", ""},
		{"approved by someone not listed", func(j *journal) {
			j.discovered("alice", at(49)).reviewed(1, "carol", "APPROVED", at(50), "acme/infra")
		}, nil, "", ""},
		{"approval dismissed", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(7, "me", "APPROVED", at(2)).dismissed(7, "me", at(50))
		}, nil, "", ""},
		{"dismissal without a review id", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(7, "me", "APPROVED", at(2)).dismissed(0, "me", at(50))
		}, nil, "", ""},
		{"dismissed before vidan saw it", func(j *journal) {
			j.discovered("alice", at(49)).reviewed(7, "me", "DISMISSED", at(50))
		}, nil, "", ""},
		{"approved, then requested again", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "me", "APPROVED", at(2)).requested("me", at(50))
		}, nil, "", ""},
		{"requested again in the same second", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "me", "APPROVED", at(50)).requested("me", at(50))
		}, nil, "", ""},
		{"request to someone else does not undo it", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "me", "APPROVED", at(2)).requested("carol", at(50))
		}, nil, Reviewed, "me"},
		{"team approval, then the author is requested again directly", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "bob", "APPROVED", at(2), "acme/core").requested("bob", at(50))
		}, nil, "", ""},
		{"my approval for the team, then the team is requested again", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "me", "APPROVED", at(2), "acme/core").requested("acme/core", at(50))
		}, nil, "", ""},
		{"a newer verdict, dismissed, does not bring back the older one", func(j *journal) {
			j.discovered("alice", at(0)).
				reviewed(1, "bob", "APPROVED", at(2), "acme/core").
				reviewed(2, "bob", "CHANGES_REQUESTED", at(3), "acme/core").
				dismissed(2, "bob", at(50))
		}, nil, "", ""},
		{"a later comment does not replace a verdict", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "bob", "APPROVED", at(2), "acme/core").reviewed(2, "bob", "COMMENTED", at(3))
		}, nil, Reviewed, "acme/core"},
		{"a review without recorded teams never counts for a team", func(j *journal) {
			j.discovered("alice", at(49)).reviewedV1(1, "bob", "APPROVED", at(50))
		}, nil, "", ""},
		{"an author who answered for the team once still does", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "bob", "COMMENTED", at(2), "acme/core").reviewed(2, "bob", "APPROVED", at(3))
		}, nil, Reviewed, "acme/core"},
		{"times decide, not the order vidan recorded them", func(j *journal) {
			j.discovered("alice", at(0)).requested("me", at(50)).reviewed(1, "me", "APPROVED", at(40))
		}, nil, "", ""},
		{"names are compared without case", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(1, "Bob", "APPROVED", at(2), "Acme/Core")
		}, func(r *Rules) { r.Repos["acme/api"].UntilReviewedBy = []string{"ACME/core"} }, Reviewed, "ACME/core"},
		{"draft", func(j *journal) {
			j.discovered("alice", at(50)).add(event.TypeConvertedToDraft, at(51), "alice", struct{}{})
		}, nil, Draft, ""},
		{"ready for review again", func(j *journal) {
			j.discovered("alice", at(0)).add(event.TypeConvertedToDraft, at(1), "alice", struct{}{}).add(event.TypeReadyForReview, at(50), "alice", struct{}{})
		}, nil, "", ""},
		{"own pull request", func(j *journal) { j.discovered("ME", at(50)) }, nil, OwnPR, ""},
		{"own pull request, own ones wanted", func(j *journal) { j.discovered("me", at(50)) }, func(r *Rules) { r.OwnPRs = true }, "", ""},
		{"skipped author", func(j *journal) { j.discovered("Renovate[bot]", at(50)) }, func(r *Rules) {
			r.SkipAuthors = []string{"carol", "renovate[bot]"}
		}, Skipped, ""},
		{"skipped list names someone else", func(j *journal) { j.discovered("alice", at(50)) }, func(r *Rules) {
			r.SkipAuthors = []string{"carol"}
		}, "", ""},
		{"authors list someone else", func(j *journal) { j.discovered("alice", at(50)) }, func(r *Rules) {
			r.Authors = []string{"carol"}
		}, NotListed, ""},
		{"authors list the author", func(j *journal) { j.discovered("Alice", at(50)) }, func(r *Rules) {
			r.Authors = []string{"carol", "alice"}
		}, "", ""},
		{"authors list me, own ones wanted", func(j *journal) { j.discovered("me", at(50)) }, func(r *Rules) {
			r.OwnPRs, r.Authors = true, []string{"me"}
		}, "", ""},
		{"a skipped author stays skipped", func(j *journal) { j.discovered("carol", at(50)) }, func(r *Rules) {
			r.SkipAuthors, r.Authors = []string{"carol"}, []string{"carol"}
		}, Skipped, ""},
		{"idle", func(j *journal) {
			j.discovered("alice", at(0)).requested("acme/core", at(1)).reviewed(1, "carol", "COMMENTED", at(70))
		}, func(r *Rules) { r.Window = 24 * time.Hour }, Idle, ""},
		{"a push keeps it waiting", func(j *journal) { j.discovered("alice", at(0)).pushed("h1", at(60), event.TimeSourceActivity) }, func(r *Rules) { r.Window = 24 * time.Hour }, "", ""},
		{"a first head seen late is no activity", func(j *journal) { j.discovered("alice", at(0)).pushed("", at(60), event.TimeSourceObserved) }, func(r *Rules) { r.Window = 24 * time.Hour }, Idle, ""},
		{"a dismissal is activity", func(j *journal) {
			j.discovered("alice", at(0)).reviewed(7, "me", "APPROVED", at(1)).dismissed(7, "me", at(60))
		}, func(r *Rules) { r.Window = 24 * time.Hour }, "", ""},
		{"a request without a known reviewer is activity", func(j *journal) { j.discovered("alice", at(0)).requested("?", at(60)) }, func(r *Rules) { r.Window = 24 * time.Hour }, "", ""},
		{"an unknown event type is ignored", func(j *journal) { j.discovered("alice", at(50)).add("pr.labeled", at(51), "alice", struct{}{}) }, nil, "", ""},
		{"closed", func(j *journal) { j.discovered("alice", at(50)).add(event.TypeMerged, at(51), "alice", struct{}{}) }, nil, Closed, ""},
		{"reopened", func(j *journal) {
			j.discovered("alice", at(0)).add(event.TypeClosed, at(1), "alice", struct{}{}).add(event.TypeReopened, at(50), "alice", struct{}{})
		}, nil, "", ""},
		{"history recorded after discovery does not undo it", func(j *journal) {
			// Discovered open and not a draft at hour 50; the first tracking
			// pass then records that it was closed and a draft before.
			j.discovered("alice", at(49)).
				add(event.TypeClosed, at(10), "alice", struct{}{}).
				add(event.TypeConvertedToDraft, at(11), "alice", struct{}{})
		}, nil, "", ""},
		{"repository without review rules", func(j *journal) { j.repo = "acme/web"; j.discovered("alice", at(50)) }, nil, NoRules, ""},
		{"repository not watched", func(j *journal) { j.repo = "acme/old"; j.discovered("alice", at(50)) }, nil, NotWatched, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := newJournal(t)
			tt.journal(j)
			r := rules()
			if tt.rules != nil {
				r.Repos["acme/api"] = &RepoRules{UntilReviewedBy: r.Repos["acme/api"].UntilReviewedBy}
				tt.rules(&r)
			}
			e := j.stand(r)
			if e.Reason != tt.wantReason {
				t.Fatalf("reason = %q (verdict %+v), want %q", e.Reason, e.Verdict, tt.wantReason)
			}
			if tt.wantFor != "" && (e.Verdict == nil || e.Verdict.For != tt.wantFor) {
				t.Errorf("verdict = %+v, want one for %s", e.Verdict, tt.wantFor)
			}
		})
	}
}

func TestDiscoveredClosedOrDraft(t *testing.T) {
	j := newJournal(t)
	j.add(event.TypePRDiscovered, at(50), "alice", event.PRDiscovered{Author: "alice", State: "closed", CreatedAt: at(0)})
	if e := j.stand(rules()); e.Reason != Closed {
		t.Errorf("discovered closed: reason %q", e.Reason)
	}
	j = newJournal(t)
	j.add(event.TypePRDiscovered, at(50), "alice", event.PRDiscovered{Author: "alice", State: "open", Draft: true, CreatedAt: at(0)})
	if e := j.stand(rules()); e.Reason != Draft {
		t.Errorf("discovered as a draft: reason %q", e.Reason)
	}
}

func TestOrderIsLongestIdleFirst(t *testing.T) {
	j := newJournal(t)
	for _, pr := range []struct {
		n    int
		last float64
	}{{1, 60}, {2, 30}, {3, 45}, {4, 30}} {
		j.pr = pr.n
		j.discovered("alice", at(pr.last))
	}
	q := j.build(rules(), "me")
	var got []int
	for _, e := range q.Waiting {
		got = append(got, e.PR)
	}
	if want := []int{2, 4, 3, 1}; len(got) != len(want) || got[0] != 2 || got[1] != 4 || got[2] != 3 || got[3] != 1 {
		t.Errorf("order = %v, want %v (ties by number)", got, want)
	}
}

func TestNoOwnPullRequestsWithoutMe(t *testing.T) {
	j := newJournal(t)
	j.discovered("me", at(50))
	if q := j.build(rules(), ""); len(q.Waiting) != 1 {
		t.Errorf("without a known user, %+v; want the pull request waiting, not own", q)
	}
}

func TestMalformedPayload(t *testing.T) {
	j := newJournal(t)
	j.discovered("alice", at(50))
	j.events = append(j.events, event.Event{Seq: 9, Type: event.TypeReviewSubmitted, OccurredAt: at(51),
		Subject: event.Subject{Repo: "acme/api", PR: 1}, Data: []byte(`{"state": 5}`)})
	if _, err := Build(j.events, rules(), "me", now); err == nil {
		t.Error("a malformed payload is not reported")
	}
}

func TestHeadAndLastPush(t *testing.T) {
	t.Run("discovered after its pushes", func(t *testing.T) {
		// Opened at hour 10 from a branch pushed at hours 5 and 8; vidan
		// discovers it at hour 40 and then records the pushes.
		j := newJournal(t)
		j.add(event.TypePRDiscovered, at(40), "alice", event.PRDiscovered{Author: "alice", State: "open", CreatedAt: at(10)})
		j.pushedTo("", "h1", at(5), event.TimeSourceActivity).pushedTo("h1", "h2", at(8), event.TimeSourceActivity)
		e := j.stand(rules())
		if e.Head != "h2" || e.HeadEventID != "ev-h2" || !e.LastPush.Equal(at(10)) {
			t.Errorf("head %s (%s), last push %v; want h2 and the creation at hour 10", e.Head, e.HeadEventID, e.LastPush)
		}
	})
	t.Run("a push after creation", func(t *testing.T) {
		j := newJournal(t)
		j.discovered("alice", at(10)).pushedTo("", "h1", at(5), event.TimeSourceActivity).pushedTo("h1", "h2", at(50), event.TimeSourceActivity)
		if e := j.stand(rules()); e.Head != "h2" || !e.LastPush.Equal(at(50)) {
			t.Errorf("head %s, last push %v; want h2 at hour 50", e.Head, e.LastPush)
		}
	})
	t.Run("no push recorded yet", func(t *testing.T) {
		j := newJournal(t)
		j.discovered("alice", at(50))
		if e := j.stand(rules()); e.Head != "" {
			t.Errorf("head %q; want none until its push is recorded", e.Head)
		}
	})
	t.Run("an observed first head counts for the last push", func(t *testing.T) {
		j := newJournal(t)
		j.discovered("alice", at(10)).pushedTo("", "h1", at(60), event.TimeSourceObserved)
		e := j.stand(rules())
		if e.Head != "h1" || !e.LastPush.Equal(at(60)) || !e.LastActivity.Equal(at(10)) {
			t.Errorf("head %s, last push %v, activity %v; want h1, push at 60, activity still at 10", e.Head, e.LastPush, e.LastActivity)
		}
	})
}
