package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

// Tracking state lives in journal cursors, one per pull request, keyed
// "track/owner/name#number". It is written in the same transaction as the
// events it led to.
const trackPrefix = "track/"

// trackOverlap is how far before the newest item already recorded the next
// read starts. Items read twice are dropped by their dedup keys; the overlap
// covers items GitHub makes visible slightly out of order.
const trackOverlap = 2 * time.Minute

// headWait is how long a new head may wait for its push to appear in the
// activity API before vidan records it with the time it saw the head.
const headWait = 5 * time.Minute

// tracking is the cursor value of a tracked pull request.
type tracking struct {
	Repo   string    `json:"repo"`
	PR     int       `json:"pr"`
	NodeID string    `json:"node_id"`
	Open   bool      `json:"open"`
	Since  time.Time `json:"since,omitzero"` // read the timeline from here; zero reads all of it

	// The last state recorded, to derive what changed.
	Head string `json:"head,omitempty"`
	// HeadPending is when vidan first saw HeadPendingSHA, a head whose push
	// the activity API did not show yet.
	HeadPending    time.Time    `json:"head_pending,omitzero"`
	HeadPendingSHA string       `json:"head_pending_sha,omitempty"`
	Merge          mergeability `json:"merge,omitzero"`
	CI             ciState      `json:"ci,omitzero"`
	// Changes counts the events derived from snapshots. It is part of their
	// dedup keys, so a state that returns (PENDING, SUCCESS, PENDING again)
	// is recorded each time; it advances in the same transaction as the
	// events, so a retried write derives the same keys.
	Changes int `json:"changes,omitempty"`
}

type mergeability struct {
	Head      string `json:"head,omitempty"`
	Mergeable string `json:"mergeable,omitempty"`
	Commit    string `json:"commit,omitempty"`
}

type ciState struct {
	Head  string `json:"head,omitempty"`
	State string `json:"state,omitempty"`
}

func trackKey(s event.Subject) string { return trackPrefix + s.Repo + "#" + strconv.Itoa(s.PR) }

func (t tracking) subject() event.Subject { return event.Subject{Repo: t.Repo, PR: t.PR} }

func (t tracking) cursor() (journal.Cursor, error) {
	value, err := json.Marshal(t)
	if err != nil {
		return journal.Cursor{}, fmt.Errorf("tracking %s: %w", trackKey(t.subject()), err)
	}
	return journal.Cursor{Key: trackKey(t.subject()), Value: string(value)}, nil
}

// tracking returns the tracking cursor of a pull request, and whether it has
// one.
func (p *Poller) tracking(ctx context.Context, s event.Subject) (tracking, bool, error) {
	value, ok, err := p.journal.Cursor(ctx, trackKey(s))
	if err != nil || !ok {
		return tracking{}, false, err
	}
	var t tracking
	if err := json.Unmarshal([]byte(value), &t); err != nil {
		return tracking{}, false, fmt.Errorf("tracking %s: %w", trackKey(s), err)
	}
	return t, true, nil
}

// TrackResult summarizes one tracking pass.
type TrackResult struct {
	Tracked int // open pull requests read
	Events  int // events recorded
	Closed  int // pull requests no longer tracked: merged, closed or gone
	// Open pull requests not read because their repository is not watched.
	Unwatched int
	// GraphQL points spent, and the budget left after the pass.
	Cost, Remaining int
}

// Track reads the timelines of all open tracked pull requests, records what is
// new, and stops tracking the ones that were merged, closed or deleted. Each
// pull request's events and its advanced cursor are written together. A
// failing batch does not stop the others, but a rate limit stops the pass.
//
// A pull request of a repository that is not watched is skipped and its
// cursor left as it is, so that watching the repository again resumes where
// tracking stopped.
func (p *Poller) Track(ctx context.Context) (TrackResult, error) {
	cursors, err := p.journal.Cursors(ctx, trackPrefix)
	if err != nil {
		return TrackResult{}, err
	}
	var (
		res  TrackResult
		errs []error
		open []tracking
	)
	for _, c := range cursors {
		var t tracking
		if err := json.Unmarshal([]byte(c.Value), &t); err != nil {
			return TrackResult{}, fmt.Errorf("tracking %s: %w", c.Key, err)
		}
		switch {
		case !t.Open:
		case !p.watches(t.Repo):
			res.Unwatched++
		default:
			open = append(open, t)
		}
	}

	for start := 0; start < len(open); start += github.MaxTimelinesPerQuery {
		batch := open[start:min(start+github.MaxTimelinesPerQuery, len(open))]
		reqs := make([]github.TimelineRequest, len(batch))
		for i, t := range batch {
			reqs[i] = github.TimelineRequest{NodeID: t.NodeID, Since: t.Since}
		}
		timelines, limit, err := p.gh.Timelines(ctx, reqs)
		if err != nil {
			errs = append(errs, err)
			if _, limited := github.RateLimitWait(err); limited {
				break
			}
			continue
		}
		res.Cost += limit.Cost
		res.Remaining = limit.Remaining

		// A failure to read the teams of new reviews holds back only those
		// reviews: the rest of the batch is recorded, and the reviews are
		// read again on the next pass.
		teams, teamsLimit, teamsErr := p.newReviewTeams(ctx, timelines)
		res.Cost += teamsLimit.Cost
		if teamsLimit.Cost > 0 {
			res.Remaining = teamsLimit.Remaining
		}
		if teamsErr != nil {
			errs = append(errs, teamsErr)
		}

		for i, tl := range timelines {
			recorded, stillOpen, err := p.record(ctx, batch[i], tl, teams)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			res.Tracked++
			res.Events += recorded
			if !stillOpen {
				res.Closed++
			}
		}
		if _, limited := github.RateLimitWait(teamsErr); limited {
			break
		}
	}
	return res, errors.Join(errs...)
}

// newReviewTeams reads the teams of the reviews in timelines that are not in
// the journal yet, and returns them by review node id. Reviews already in the
// journal are not read and are absent from the result, and so are new reviews
// GitHub did not resolve or that a failed read left out: record skips every
// review absent from the result. The rate limit returned is the last read's,
// with Cost summed over all reads.
func (p *Poller) newReviewTeams(ctx context.Context, timelines []github.Timeline) (map[string][]string, github.RateLimit, error) {
	var ids []string
	for _, tl := range timelines {
		for _, r := range tl.Reviews {
			known, err := p.journal.Has(ctx, event.NodeKey(r.ID))
			if err != nil {
				return nil, github.RateLimit{}, err
			}
			if !known {
				ids = append(ids, r.ID)
			}
		}
	}
	teams := make(map[string][]string, len(ids))
	var limit github.RateLimit
	for start := 0; start < len(ids); start += github.MaxReviewTeamsPerQuery {
		got, l, err := p.gh.ReviewTeams(ctx, ids[start:min(start+github.MaxReviewTeamsPerQuery, len(ids))])
		if err != nil {
			return teams, limit, fmt.Errorf("teams of new reviews: %w", err)
		}
		limit = github.RateLimit{Cost: limit.Cost + l.Cost, Remaining: l.Remaining, ResetAt: l.ResetAt}
		maps.Copy(teams, got)
	}
	return teams, limit, nil
}

// record writes the events of one timeline together with the advanced
// tracking cursor, and reports how many events were new and whether the pull
// request is still tracked. A review is recorded only when teams holds it
// (see newReviewTeams).
func (p *Poller) record(ctx context.Context, t tracking, tl github.Timeline, teams map[string][]string) (int, bool, error) {
	subject := t.subject()
	now := p.gh.Now()
	var events []event.Event
	for _, item := range tl.Items {
		ev, ok, err := itemEvent(subject, item)
		if err != nil {
			return 0, false, err
		}
		if ok {
			events = append(events, ev)
		}
	}
	for _, r := range tl.Reviews {
		onBehalfOf, ok := teams[r.ID]
		if !ok {
			continue
		}
		ev, err := reviewEvent(subject, r, onBehalfOf)
		if err != nil {
			return 0, false, err
		}
		events = append(events, ev)
	}

	if n := len(tl.Items); n > 0 {
		last := tl.Items[n-1].CreatedAt
		next := last.Add(-trackOverlap)
		if tl.HasMore {
			// Continue right at the last item: with the overlap, a burst of
			// more than a page of items inside it would be read forever.
			next = last
		}
		if next.After(t.Since) {
			t.Since = next
		}
	}
	if !tl.Found {
		p.log.Warn("tracked pull request no longer exists", "pr", trackKey(subject))
	}

	headCurrent := t.Head == tl.HeadSHA
	if tl.Found && tl.HeadSHA != "" && !headCurrent {
		pushes, err := p.headChanges(ctx, &t, tl, now)
		if err != nil {
			return 0, false, err
		}
		events = append(events, pushes...)
		headCurrent = t.Head == tl.HeadSHA
	}
	// State computed for a head is recorded only once the head itself is,
	// and only while the pull request is open.
	if headCurrent && tl.Found && tl.State == "OPEN" {
		snapshot, err := snapshotEvents(&t, tl, now)
		if err != nil {
			return 0, false, err
		}
		events = append(events, snapshot...)
	}
	t.Open = tl.Found && tl.State == "OPEN"

	// The journal's seq is the order in which the state machine applies
	// events, so it follows the time things happened on GitHub.
	sort.SliceStable(events, func(i, j int) bool { return events[i].OccurredAt.Before(events[j].OccurredAt) })

	c, err := t.cursor()
	if err != nil {
		return 0, false, err
	}
	inserted, err := p.journal.Write(ctx, journal.Batch{Events: events, Cursors: []journal.Cursor{c}})
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", trackKey(subject), err)
	}
	return len(inserted), t.Open, nil
}

// itemEvent maps a timeline item to an event; ok is false for an item type
// vidan does not record.
func itemEvent(subject event.Subject, item github.TimelineItem) (ev event.Event, ok bool, err error) {
	var (
		typ     event.Type
		payload any = struct{}{}
	)
	switch item.Typename {
	case github.ItemReviewRequested:
		typ, payload = event.TypeReviewRequested, event.ReviewRequest{Reviewer: reviewer(item.RequestedReviewer)}
	case github.ItemReviewRequestRemoved:
		typ, payload = event.TypeReviewRequestRemoved, event.ReviewRequest{Reviewer: reviewer(item.RequestedReviewer)}
	case github.ItemReviewDismissed:
		d := event.ReviewDismissed{PreviousState: item.PreviousReviewState}
		if item.Review != nil {
			d.ReviewID, d.ReviewAuthor = item.Review.DatabaseID, login(item.Review.Author)
		}
		typ, payload = event.TypeReviewDismissed, d
	case github.ItemReadyForReview:
		typ = event.TypeReadyForReview
	case github.ItemConvertToDraft:
		typ = event.TypeConvertedToDraft
	case github.ItemMerged:
		typ, payload = event.TypeMerged, event.Merged{MergeCommitSHA: oid(item.Commit)}
	case github.ItemClosed:
		typ, payload = event.TypeClosed, event.Closed{StateReason: item.StateReason}
	case github.ItemReopened:
		typ = event.TypeReopened
	case github.ItemBaseRefChanged:
		typ, payload = event.TypeBaseChanged, event.BaseChanged{From: item.PreviousRefName, To: item.CurrentRefName}
	case github.ItemAutomaticBaseChangeSucceeded:
		typ, payload = event.TypeBaseChanged, event.BaseChanged{From: item.OldBase, To: item.NewBase, Automatic: true}
	case github.ItemBaseRefForcePushed:
		fp := event.BaseForcePushed{Before: oid(item.BeforeCommit), After: oid(item.AfterCommit)}
		if item.Ref != nil {
			fp.Ref = item.Ref.Name
		}
		typ, payload = event.TypeBaseForcePushed, fp
	default:
		return event.Event{}, false, nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, false, err
	}
	return githubEvent(typ, event.NodeKey(item.ID), item.CreatedAt, subject, login(item.Actor), data), true, nil
}

// reviewEvent records a submitted review. Its time is when it was submitted,
// which is when it became visible.
func reviewEvent(subject event.Subject, r github.Review, onBehalfOf []string) (event.Event, error) {
	if onBehalfOf == nil {
		onBehalfOf = []string{} // version 2 always says: [] is "no team", never unknown
	}
	data, err := json.Marshal(event.ReviewSubmitted{ReviewID: r.DatabaseID, State: r.State, CommitSHA: oid(r.Commit), OnBehalfOf: onBehalfOf})
	if err != nil {
		return event.Event{}, err
	}
	return githubEvent(event.TypeReviewSubmitted, event.NodeKey(r.ID), r.SubmittedAt, subject, login(r.Author), data), nil
}

func reviewer(r *github.RequestedReviewer) event.Reviewer {
	if r == nil {
		return event.Reviewer{Kind: "unknown"}
	}
	switch r.Typename {
	case "Team":
		return event.Reviewer{Kind: "team", Login: github.TeamName(r.Organization, r.Slug)}
	case "User":
		return event.Reviewer{Kind: "user", Login: r.Login}
	case "Bot":
		return event.Reviewer{Kind: "bot", Login: r.Login}
	case "Mannequin":
		return event.Reviewer{Kind: "mannequin", Login: r.Login}
	}
	return event.Reviewer{Kind: "unknown", Login: r.Login}
}

// login is an account's login; GitHub shows a deleted account as "ghost".
func login(a *github.Account) string {
	if a == nil || a.Login == "" {
		return "ghost"
	}
	return a.Login
}

func oid(c *github.Commit) string {
	if c == nil {
		return ""
	}
	return c.OID
}
