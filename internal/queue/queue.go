// Package queue computes, from the journal alone, which pull requests wait for
// a review.
//
// A pull request waits from the moment it is discovered until someone its
// repository's rules name has approved it or requested changes. A review
// stops counting when it is dismissed, when its author's newer verdict
// replaces it, or when a review is requested again from its author or from a
// team the author reviews for. Drafts, closed pull requests and pull requests
// idle for longer than the window do not wait.
package queue

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
)

// Rules decide which pull requests wait for a review.
type Rules struct {
	// Repos holds every watched repository by "owner/name". A nil value is a
	// repository that is watched without review rules: its pull requests never
	// wait.
	Repos map[string]*RepoRules
	// Window is how long a pull request may be idle and still wait.
	Window time.Duration
	// OwnPRs lets the user's own pull requests wait too.
	OwnPRs bool
	// SkipAuthors are logins whose pull requests never wait.
	SkipAuthors []string
	// Authors, when not empty, are the only logins whose pull requests wait.
	Authors []string
	// Reviewer is the configured reviewer: only its runs answer an ask. Empty
	// (the daemon recorded no settings), no run does.
	Reviewer string
}

// RepoRules are the review rules of one repository.
type RepoRules struct {
	// UntilReviewedBy lists who ends the wait by approving or requesting
	// changes: a user's login, or a team as "org/slug".
	UntilReviewedBy []string
}

// Reason tells why a pull request does not wait.
type Reason string

// The reasons, in the order they are checked.
const (
	Closed     Reason = "closed"
	NotWatched Reason = "repository not watched"
	NoRules    Reason = "repository has no review rules"
	Draft      Reason = "draft"
	OwnPR      Reason = "own pull request"
	Skipped    Reason = "skipped author"
	NotListed  Reason = "author not listed"
	Reviewed   Reason = "reviewed"
	Idle       Reason = "idle"
)

// Entry is a pull request and where it stands.
type Entry struct {
	Repo   string
	PR     int
	Title  string
	Author string
	URL    string
	// LastActivity is the latest of: opened, a push, ready for review, a
	// review request, reopened, a review dismissed.
	LastActivity time.Time
	// Head is the head SHA of the latest recorded push, or empty while the
	// first one waits for its push (the pull request's head without a
	// recorded push is not reviewable yet). HeadEventID is the journal ID of
	// the pr.head_changed event that recorded it.
	Head        string
	HeadEventID string
	// LastPush is when the head last changed: the latest of the pull
	// request's creation and its recorded pushes.
	LastPush time.Time
	// Reason is empty for a pull request that waits.
	Reason Reason
	// Verdict is the review that ended the wait, when Reason is Reviewed.
	Verdict *Verdict
	// Asks are the asks for its review, oldest first, and Asked when the
	// oldest open one was accepted (zero for none). An open ask makes the
	// pull request wait whatever the rules say, unless it is closed or its
	// repository has no review rules.
	Asks  []Ask
	Asked time.Time
}

// Ask is an ask for one review of a pull request (docs/asks.md).
type Ask struct {
	Seq     int64     // of its pr.review_asked
	At      time.Time // when vidan accepted it
	Head    string    // the head on GitHub then
	Source  string
	Key     string
	ItemURL string
	// End says why the ask is over, empty while it is open, and RunID which
	// run answered it, for AskReviewed and AskReused.
	End   AskEnd
	RunID string
}

// AskEnd is why an ask is over. Each is for good: an ask never opens again.
type AskEnd string

const (
	// AskReviewed: a run of the reviewer succeeded that started after the
	// ask, or that reviewed the ask's head and finished after it.
	AskReviewed AskEnd = "reviewed"
	// AskReused: the ask's head was reviewed before the ask.
	AskReused AskEnd = "reused"
	// AskClosed: the pull request was closed or merged after the ask.
	AskClosed AskEnd = "closed"
	// AskFailed: the ask's head, or a head run after the ask, failed too
	// often to be tried again (see Failed).
	AskFailed AskEnd = "failed"
)

// Verdict is a review that ends a pull request's wait.
type Verdict struct {
	Author string
	State  string // APPROVED or CHANGES_REQUESTED
	For    string // the UntilReviewedBy entry it answers, as written there
	At     time.Time
}

// Queue is where every discovered pull request stands at one moment.
type Queue struct {
	Waiting []Entry // the longest idle first
	Others  []Entry // open pull requests that do not wait, by repository and number
	Closed  []Entry // by repository and number
}

// Build computes the queue from events (any order), as of now. me is the
// login of the user vidan watches GitHub as, whose own pull requests wait only
// with OwnPRs; with an empty me, no pull request counts as the user's own.
func Build(events []event.Event, rules Rules, me string, now time.Time) (Queue, error) {
	// Facts are applied in the order they happened on GitHub, not in the
	// order vidan recorded them: the first tracking pass of a pull request
	// records its whole history after its discovery.
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b event.Event) int {
		return cmp.Or(a.OccurredAt.Compare(b.OccurredAt), cmp.Compare(a.Seq, b.Seq))
	})

	prs := make(map[event.Subject]*pull)
	var order []event.Subject
	for _, e := range events {
		if e.Subject.Repo == "" || e.Subject.PR == 0 {
			continue
		}
		key := event.Subject{Repo: e.Subject.Repo, PR: e.Subject.PR}
		p, ok := prs[key]
		if !ok {
			p = &pull{repo: key.Repo, number: key.PR}
			prs[key] = p
			order = append(order, key)
		}
		if err := p.apply(e); err != nil {
			return Queue{}, fmt.Errorf("%s#%d seq %d (%s): %w", key.Repo, key.PR, e.Seq, e.Type, err)
		}
	}

	runs, err := Runs(events)
	if err != nil {
		return Queue{}, err
	}
	heads := Heads(runs, rules.Reviewer)
	prRuns := make(map[event.Subject][]*Run)
	for _, r := range runs {
		if r.Reviewer == rules.Reviewer {
			k := event.Subject{Repo: strings.ToLower(r.Repo), PR: r.PR}
			prRuns[k] = append(prRuns[k], r)
		}
	}

	repos := make(map[string]*RepoRules, len(rules.Repos))
	watched := make(map[string]bool, len(rules.Repos))
	for name, r := range rules.Repos {
		repos[strings.ToLower(name)] = r
		watched[strings.ToLower(name)] = true
	}

	var q Queue
	for _, key := range order {
		p := prs[key]
		if !p.discovered {
			continue
		}
		e := Entry{
			Repo: p.repo, PR: p.number, Title: p.title, Author: p.author, URL: p.url,
			LastActivity: p.lastActivity, Head: p.head, HeadEventID: p.headEventID, LastPush: p.lastPush,
		}
		e.Asks = p.endAsks(prRuns[event.Subject{Repo: strings.ToLower(p.repo), PR: p.number}], heads)
		for _, a := range e.Asks {
			if a.End == "" {
				e.Asked = a.At
				break
			}
		}
		r := repos[strings.ToLower(p.repo)]
		switch {
		case !p.open:
			e.Reason = Closed
		case !watched[strings.ToLower(p.repo)]:
			e.Reason = NotWatched
		case r == nil:
			e.Reason = NoRules
		case !e.Asked.IsZero():
			// Asked: it waits for its one review, whatever the rules say.
		case p.draft:
			e.Reason = Draft
		case !rules.OwnPRs && me != "" && strings.EqualFold(p.author, me):
			e.Reason = OwnPR
		case slices.ContainsFunc(rules.SkipAuthors, func(login string) bool { return strings.EqualFold(login, p.author) }):
			e.Reason = Skipped
		case len(rules.Authors) > 0 && !slices.ContainsFunc(rules.Authors, func(login string) bool { return strings.EqualFold(login, p.author) }):
			e.Reason = NotListed
		default:
			if v := p.verdict(r.UntilReviewedBy); v != nil {
				e.Reason, e.Verdict = Reviewed, v
			} else if now.Sub(p.lastActivity) > rules.Window {
				e.Reason = Idle
			}
		}
		switch e.Reason {
		case "":
			q.Waiting = append(q.Waiting, e)
		case Closed:
			q.Closed = append(q.Closed, e)
		default:
			q.Others = append(q.Others, e)
		}
	}

	byRepo := func(a, b Entry) int { return cmp.Or(strings.Compare(a.Repo, b.Repo), cmp.Compare(a.PR, b.PR)) }
	// Asked ones first, the oldest ask first: someone waits for them.
	slices.SortFunc(q.Waiting, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(boolRank(a.Asked.IsZero()), boolRank(b.Asked.IsZero())), a.Asked.Compare(b.Asked),
			a.LastActivity.Compare(b.LastActivity), byRepo(a, b))
	})
	slices.SortFunc(q.Others, byRepo)
	slices.SortFunc(q.Closed, byRepo)
	return q, nil
}

// boolRank orders false before true.
func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// pull is what the journal says about one pull request.
type pull struct {
	repo   string
	number int

	discovered         bool
	title, author, url string
	open, draft        bool
	lastActivity       time.Time
	closedAt           []time.Time // each close or merge
	asks               []Ask

	head, headEventID string
	lastPush          time.Time

	requests   []request
	reviews    []*review
	dismissals []dismissal
}

type request struct {
	reviewer string // lower-case login, or "org/slug" for a team
	at       time.Time
}

type review struct {
	id         int64
	seq        int64
	author     string // lower-case
	login      string // as GitHub shows it
	state      string
	at         time.Time
	teams      []string // lower-case "org/slug"
	teamsKnown bool     // false for schema version 1, which did not record teams
	dismissed  bool
}

type dismissal struct {
	reviewID int64
	author   string // lower-case
	at       time.Time
}

func (p *pull) touch(t time.Time) {
	if t.After(p.lastActivity) {
		p.lastActivity = t
	}
}

// apply folds one event into p. Event types the queue does not need are
// ignored, so that new types never break it.
func (p *pull) apply(e event.Event) error {
	switch e.Type {
	case event.TypePRDiscovered:
		var d event.PRDiscovered
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return err
		}
		p.discovered = true
		p.title, p.author, p.url = d.Title, d.Author, d.URL
		p.open, p.draft = d.State == "open", d.Draft
		p.touch(d.CreatedAt)
		// Discovery is recorded after a pull request's earlier pushes are,
		// so its creation only raises the last push.
		if d.CreatedAt.After(p.lastPush) {
			p.lastPush = d.CreatedAt
		}
	case event.TypeClosed, event.TypeMerged:
		p.open = false
		p.closedAt = append(p.closedAt, e.OccurredAt)
	case event.TypeReviewAsked:
		var a event.ReviewAsked
		if err := json.Unmarshal(e.Data, &a); err != nil {
			return err
		}
		p.asks = append(p.asks, Ask{Seq: e.Seq, At: e.OccurredAt, Head: a.HeadSHA, Source: a.Source, Key: a.Key, ItemURL: a.ItemURL})
	case event.TypeReopened:
		p.open = true
		p.touch(e.OccurredAt)
	case event.TypeConvertedToDraft:
		p.draft = true
	case event.TypeReadyForReview:
		p.draft = false
		p.touch(e.OccurredAt)
	case event.TypeReviewRequested:
		var r event.ReviewRequest
		if err := json.Unmarshal(e.Data, &r); err != nil {
			return err
		}
		if r.Reviewer.Login != "" {
			p.requests = append(p.requests, request{reviewer: strings.ToLower(r.Reviewer.Login), at: e.OccurredAt})
		}
		p.touch(e.OccurredAt)
	case event.TypeHeadChanged:
		var h event.HeadChanged
		if err := json.Unmarshal(e.Data, &h); err != nil {
			return err
		}
		// Events are applied in time order, so the last one names the head.
		// An observed time is when vidan first saw the head, a bound on the
		// push that is late but never early: it counts for the quiet period.
		p.head, p.headEventID = h.After, e.ID
		if e.OccurredAt.After(p.lastPush) {
			p.lastPush = e.OccurredAt
		}
		// But the first head of a pull request whose pushes cannot be read
		// is stamped with when vidan first saw it, which says nothing about
		// the pull request's activity.
		if h.Before != "" || h.TimeSource != event.TimeSourceObserved {
			p.touch(e.OccurredAt)
		}
	case event.TypeReviewSubmitted:
		var r event.ReviewSubmitted
		if err := json.Unmarshal(e.Data, &r); err != nil {
			return err
		}
		rv := &review{
			id: r.ReviewID, seq: e.Seq, author: strings.ToLower(e.Actor), login: e.Actor,
			state: r.State, at: e.OccurredAt, teamsKnown: e.SchemaVersion >= 2,
		}
		for _, t := range r.OnBehalfOf {
			rv.teams = append(rv.teams, strings.ToLower(t))
		}
		p.reviews = append(p.reviews, rv)
	case event.TypeReviewDismissed:
		var d event.ReviewDismissed
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return err
		}
		p.dismissals = append(p.dismissals, dismissal{reviewID: d.ReviewID, author: strings.ToLower(d.ReviewAuthor), at: e.OccurredAt})
		p.touch(e.OccurredAt)
	}
	return nil
}

// endAsks returns p's asks, each with why it is over, if it is. runs are the
// reviewer's runs of p, heads the reviewer's runs by head (Heads). Every
// reason holds for good once it holds, so an ask over stays over: the runs,
// the closes and the caps only ever grow.
func (p *pull) endAsks(runs []*Run, heads map[string]*HeadRuns) []Ask {
	asks := slices.Clone(p.asks)
	for i := range asks {
		a := &asks[i]
		var answer *Run // the run that answered it: the first after it, else the last of its head
		for _, r := range runs {
			switch {
			case !r.Succeeded():
			case r.Seq > a.Seq:
				if answer == nil || answer.Seq < a.Seq || r.Seq < answer.Seq {
					answer = r
				}
			case r.Head == a.Head:
				if answer == nil || (answer.Seq < a.Seq && r.Seq > answer.Seq) {
					answer = r
				}
			}
		}
		if answer != nil {
			a.End, a.RunID = AskReviewed, answer.ID
			if answer.Seq < a.Seq && answer.FinishedAt.Before(a.At) {
				a.End = AskReused
			}
			continue
		}
		if slices.ContainsFunc(p.closedAt, func(t time.Time) bool { return !t.Before(a.At) }) {
			a.End = AskClosed
			continue
		}
		if h := heads[HeadKey(p.repo, p.number, a.Head)]; h != nil && h.Failed() {
			a.End = AskFailed
			continue
		}
		for _, r := range runs {
			if h := heads[HeadKey(r.Repo, r.PR, r.Head)]; r.Seq > a.Seq && h != nil && h.Failed() {
				a.End = AskFailed
				break
			}
		}
	}
	return asks
}

// verdict returns the most recent review that ends the wait for one of
// entries, or nil.
func (p *pull) verdict(entries []string) *Verdict {
	p.markDismissed()

	// The teams an author reviews for on this pull request: GitHub records a
	// review on behalf of the requested teams its author belongs to, and an
	// author who answered for a team once still answers for it.
	teams := make(map[string]map[string]bool)
	latest := make(map[string]*review) // per author, the latest verdict
	for _, r := range p.reviews {
		if teams[r.author] == nil {
			teams[r.author] = make(map[string]bool)
		}
		if r.teamsKnown {
			for _, t := range r.teams {
				teams[r.author][t] = true
			}
		}
		// A comment is not a verdict and does not replace one.
		if r.state != "APPROVED" && r.state != "CHANGES_REQUESTED" && r.state != "DISMISSED" {
			continue
		}
		if l := latest[r.author]; l == nil || r.at.After(l.at) || (r.at.Equal(l.at) && r.seq > l.seq) {
			latest[r.author] = r
		}
	}

	var best *Verdict
	for author, r := range latest {
		if r.dismissed || r.state == "DISMISSED" || p.stale(r, teams[author]) {
			continue
		}
		for _, entry := range entries {
			who := strings.ToLower(entry)
			if who != author && !teams[author][who] {
				continue
			}
			if best == nil || r.at.After(best.At) || (r.at.Equal(best.At) && r.login < best.Author) {
				best = &Verdict{Author: r.login, State: r.state, For: entry, At: r.at}
			}
			break
		}
	}
	return best
}

// markDismissed marks the reviews that a dismissal refers to. A dismissal
// without a review id refers to its author's latest verdict before it.
func (p *pull) markDismissed() {
	for _, d := range p.dismissals {
		if d.reviewID != 0 {
			for _, r := range p.reviews {
				if r.id == d.reviewID {
					r.dismissed = true
				}
			}
			continue
		}
		var target *review
		for _, r := range p.reviews {
			if r.author != d.author || r.at.After(d.at) || (r.state != "APPROVED" && r.state != "CHANGES_REQUESTED") {
				continue
			}
			if target == nil || r.at.After(target.at) {
				target = r
			}
		}
		if target != nil {
			target.dismissed = true
		}
	}
}

// stale reports whether a review was requested again, from its author or a
// team the author reviews for, at or after the review: the requester wants a
// new review.
func (p *pull) stale(r *review, authorTeams map[string]bool) bool {
	for _, req := range p.requests {
		if !req.at.Before(r.at) && (req.reviewer == r.author || authorTeams[req.reviewer]) {
			return true
		}
	}
	return false
}
