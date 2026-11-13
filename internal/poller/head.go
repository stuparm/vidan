package poller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
)

// headChanges returns the events that bring the pull request from the head
// recorded in t to tl.HeadSHA, and advances t.Head when it records them.
//
// Pushes come from the activity API, which has their times. The pushes are
// followed from the current head back through their before commits, rather
// than taken by time, because branch names are reused across pull requests.
// When the activity API does not show the push yet, nothing is recorded and
// the head waits, up to headWait; after that, or when the head's repository
// cannot be read (a deleted or inaccessible fork), the change is recorded with
// the time vidan first saw it. A waiting head that is replaced before it is
// recorded (for example while vidan was stopped) starts a new wait for the
// new head.
func (p *Poller) headChanges(ctx context.Context, t *tracking, tl github.Timeline, now time.Time) ([]event.Event, error) {
	subject := t.subject()
	if t.HeadPending.IsZero() || t.HeadPendingSHA != tl.HeadSHA {
		t.HeadPending, t.HeadPendingSHA = now, tl.HeadSHA
	}

	var pushes []github.Push
	readable := tl.HeadRepo != ""
	if readable {
		var err error
		pushes, err = p.gh.BranchPushes(ctx, tl.HeadRepo, tl.HeadRef)
		var apiErr *github.APIError
		switch {
		case err == nil:
		case errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusForbidden):
			readable = false
		default:
			if _, limited := github.RateLimitWait(err); limited {
				return nil, err
			}
			// A passing failure: wait, like for a push not shown yet.
			p.log.Warn("reading branch activity failed", "pr", trackKey(subject), "err", err)
			pushes = nil
		}
	}

	if chain := pushChain(pushes, t.Head, tl.HeadSHA, tl.CreatedAt); len(chain) > 0 {
		events := make([]event.Event, 0, len(chain))
		for _, push := range chain {
			ev, err := pushEvent(subject, push)
			if err != nil {
				return nil, err
			}
			events = append(events, ev)
		}
		t.Head, t.HeadPending, t.HeadPendingSHA = tl.HeadSHA, time.Time{}, ""
		return events, nil
	}
	if readable && now.Sub(t.HeadPending) < headWait {
		return nil, nil
	}

	data, err := json.Marshal(event.HeadChanged{Before: t.Head, After: tl.HeadSHA, TimeSource: event.TimeSourceObserved})
	if err != nil {
		return nil, err
	}
	ev := derivedEvent(t, event.TypeHeadChanged, t.HeadPending, "github", data)
	t.Head, t.HeadPending, t.HeadPendingSHA = tl.HeadSHA, time.Time{}, ""
	return []event.Event{ev}, nil
}

// pushChain returns, oldest first, the pushes that led from the head known
// before (empty if none) to head. Without a known head, it goes back to the
// push that created the head the pull request was opened with. It returns
// nothing when the push to head is not among pushes; when the pushes do not
// reach back to the known head (more than a page of pushes since), the chain
// starts where they do.
func pushChain(pushes []github.Push, known, head string, created time.Time) []github.Push {
	byAfter := make(map[string]github.Push, len(pushes))
	for _, p := range pushes { // newest first: keep the latest push of a commit
		if _, ok := byAfter[p.After]; !ok {
			byAfter[p.After] = p
		}
	}

	var chain []github.Push
	for at := head; len(chain) < len(pushes); {
		p, ok := byAfter[at]
		if !ok {
			break
		}
		chain = append(chain, p)
		if known != "" && p.Before == known {
			break
		}
		if known == "" && p.Timestamp.Before(created) {
			break
		}
		at = p.Before
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

func pushEvent(subject event.Subject, p github.Push) (event.Event, error) {
	data, err := json.Marshal(event.HeadChanged{
		Before:     p.Before,
		After:      p.After,
		Forced:     p.Type == "force_push",
		Activity:   p.Type,
		TimeSource: event.TimeSourceActivity,
	})
	if err != nil {
		return event.Event{}, err
	}
	return githubEvent(event.TypeHeadChanged, event.NodeKey(p.NodeID), p.Timestamp, subject, login(p.Actor), data), nil
}

// snapshotEvents records the mergeability and the CI state of the current
// head when they differ from what t holds.
func snapshotEvents(t *tracking, tl github.Timeline, now time.Time) ([]event.Event, error) {
	var events []event.Event
	if tl.Mergeable != "" {
		m := mergeability{Head: tl.HeadSHA, Mergeable: tl.Mergeable, Commit: tl.MergeCommitSHA}
		if m != t.Merge {
			data, err := json.Marshal(event.MergeabilityChanged{HeadSHA: m.Head, Mergeable: m.Mergeable, MergeCommitSHA: m.Commit})
			if err != nil {
				return nil, err
			}
			events = append(events, derivedEvent(t, event.TypeMergeabilityChanged, now, "github", data))
			t.Merge = m
		}
	}
	// A rollup of another commit than the head is a snapshot taken in the
	// middle of a push; the next pass reads a consistent one.
	if tl.CI != nil && tl.CI.CommitSHA == tl.HeadSHA {
		state := tl.CI.State
		if state == "" {
			state = "none"
		}
		c := ciState{Head: tl.HeadSHA, State: state}
		if c != t.CI {
			data, err := json.Marshal(event.CIChanged{HeadSHA: c.Head, State: state, CheckRuns: tl.CI.CheckRuns, StatusContexts: tl.CI.StatusContexts})
			if err != nil {
				return nil, err
			}
			events = append(events, derivedEvent(t, event.TypeCIChanged, now, "github", data))
			t.CI = c
		}
	}
	return events, nil
}

// derivedEvent is an event vidan derives from a snapshot. Its dedup key is
// the pull request's change counter: see tracking.Changes.
func derivedEvent(t *tracking, typ event.Type, occurred time.Time, actor string, data []byte) event.Event {
	t.Changes++
	key := event.DerivedKey(typ, t.subject(), "change", strconv.Itoa(t.Changes))
	return githubEvent(typ, key, occurred, t.subject(), actor, data)
}
