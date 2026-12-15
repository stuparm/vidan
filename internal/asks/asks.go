// Package asks turns the items of a source into asks for a review: an item
// that links a pull request asks vidan to review that pull request once
// (docs/asks.md).
//
// It works in two steps. Decide runs with the source's poll and records an
// ask.received event for each pull request link of each new or changed item,
// in the poll's own batch: the first poll's are seeded, so that what was
// there before vidan read the source asks for nothing. Consumer runs in the
// daemon's GitHub loop: it reads those events after its cursor, makes sure
// the pull request is discovered and tracked, and records pr.review_asked,
// which makes the pull request wait in the review queue for one review.
package asks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/queue"
	"github.com/stuparm/vidan/internal/source"
)

// Query is the discovery query recorded for a pull request an ask made vidan
// discover.
const Query = "asked"

// CursorKey is the journal cursor holding the seq up to which the consumer
// has handled ask.received events.
const CursorKey = "asks:seq"

// maxAttempts is how many passes in a row one ask may fail for a reason that
// is neither a network error nor a rate limit before it is given up, with a
// note, so that it cannot hold the asks after it for ever.
const maxAttempts = 3

// Link is a pull request an item links.
type Link struct {
	Repo string // "owner/name", as the link spells it
	PR   int
}

var linkRE = regexp.MustCompile(`https://github\.com/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)/pull/([0-9]+)`)

// Links returns the pull requests the texts link, each once, in the order
// they first appear. Repository names compare without regard to case, as on
// GitHub.
func Links(texts ...string) []Link {
	var out []Link
	seen := map[string]bool{}
	for _, t := range texts {
		for _, m := range linkRE.FindAllStringSubmatch(t, -1) {
			n, err := strconv.Atoi(m[3])
			if err != nil || n <= 0 {
				continue
			}
			repo := m[1] + "/" + strings.TrimSuffix(m[2], ".git")
			k := strings.ToLower(repo) + "#" + m[3]
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, Link{Repo: repo, PR: n})
		}
	}
	return out
}

// itemLinks returns the pull requests an item links: in its url and every
// string of its data. Its title and brief are for people, and may end in a
// link cut short (a pull request's number cut is another's), so they ask
// for nothing.
func itemLinks(it source.Item) []Link {
	return Links(append([]string{it.URL}, source.Strings(it.Data)...)...)
}

// Decide is the source runner's Decide for the source review.asks reads: it
// adds an ask.received event for each pull request linked by an item the
// poll saw for the first time or changed. One item asks once per link, ever:
// the event's dedup key is the item's and the link's, so a changed item asks
// only for a link it did not have. The first poll's are seeded.
func Decide(ctx context.Context, r source.Result) (journal.Batch, error) {
	items := make(map[string]source.Item, len(r.Answer.Items))
	for _, it := range r.Answer.Items {
		items[it.Key] = it
	}
	var b journal.Batch
	for _, e := range r.Events {
		if e.Type != event.TypeItemSeen && e.Type != event.TypeItemChanged {
			continue
		}
		var p event.Item
		if err := json.Unmarshal(e.Data, &p); err != nil {
			return journal.Batch{}, fmt.Errorf("%s: %w", e.Type, err)
		}
		it, ok := items[p.Key]
		if !ok {
			continue
		}
		for _, l := range itemLinks(it) {
			payload := event.AskReceived{Source: p.Source, Key: p.Key, ItemURL: it.URL, Repo: l.Repo, PR: l.PR,
				Seeded: r.Previous.IsZero()}
			data, err := json.Marshal(payload)
			if err != nil {
				return journal.Batch{}, err
			}
			b.Events = append(b.Events, event.Event{
				DedupKey: event.DerivedKey(event.TypeAskReceived, event.Subject{}, p.Source, p.Key,
					strings.ToLower(l.Repo), strconv.Itoa(l.PR)),
				Type: event.TypeAskReceived, SchemaVersion: event.SchemaVersion(event.TypeAskReceived),
				OccurredAt: r.PolledAt, Subject: event.Subject{Item: event.ItemRef(p.Source, p.Key)},
				Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan, Data: data,
			})
		}
	}
	return b, nil
}

// Poller is the part of the GitHub poller the consumer uses.
type Poller interface {
	Ensure(ctx context.Context, repo string, number int, query string) (github.PullRequest, event.Subject, error)
}

// Consumer accepts the asks Decide recorded.
type Consumer struct {
	Journal *journal.Journal
	Poller  Poller
	// Repos are the repositories with review rules, by lower-case name,
	// spelled as the configuration spells them: only their pull requests
	// can be asked for.
	Repos map[string]string
	// Reviewer is the configured reviewer, whose runs tell whether the head
	// an ask names is reviewed already.
	Reviewer string
	Now      func() time.Time
	Log      *slog.Logger

	attempts map[int64]int // seq -> failed passes in this process
}

// Pass handles the ask.received events after the cursor, in seq order. It
// moves the cursor past every event it settles: seeded, accepted, or given
// up with a note. A network error or a rate limit stops the pass, so the next
// one starts from that ask; it returns that error.
func (c *Consumer) Pass(ctx context.Context) (accepted int, err error) {
	after := int64(0)
	if v, ok, err := c.Journal.Cursor(ctx, CursorKey); err != nil {
		return 0, err
	} else if ok {
		if after, err = strconv.ParseInt(v, 10, 64); err != nil {
			return 0, fmt.Errorf("journal cursor %s %q: %w", CursorKey, v, err)
		}
	}
	evs, err := c.Journal.Read(ctx, journal.Query{AfterSeq: after, Types: []event.Type{event.TypeAskReceived}})
	if err != nil {
		return 0, err
	}
	for _, e := range evs {
		if ctx.Err() != nil {
			return accepted, nil
		}
		batch, ok, err := c.settle(ctx, e)
		if err != nil {
			if _, limited := github.RateLimitWait(err); limited || github.Unreachable(err) || ctx.Err() != nil {
				return accepted, err
			}
			if c.attempts == nil {
				c.attempts = map[int64]int{}
			}
			if c.attempts[e.Seq]++; c.attempts[e.Seq] < maxAttempts {
				return accepted, err
			}
			c.log().Error("an ask could not be accepted; given up", "seq", e.Seq, "attempts", c.attempts[e.Seq], "err", err)
			batch, err = c.refusal(e, "it failed "+strconv.Itoa(maxAttempts)+" times: "+err.Error())
			if err != nil {
				return accepted, err
			}
		}
		delete(c.attempts, e.Seq)
		batch.Cursors = append(batch.Cursors, journal.Cursor{Key: CursorKey, Value: strconv.FormatInt(e.Seq, 10)})
		if _, err := c.Journal.Write(context.WithoutCancel(ctx), batch); err != nil {
			return accepted, err
		}
		if ok {
			accepted++
		}
	}
	return accepted, nil
}

// settle returns what to record for one ask.received event, and whether it
// is an accepted ask. An error is one the next pass may not have.
func (c *Consumer) settle(ctx context.Context, e event.Event) (journal.Batch, bool, error) {
	var a event.AskReceived
	if err := json.Unmarshal(e.Data, &a); err != nil {
		c.log().Warn("an ask.received event could not be read; skipped", "seq", e.Seq, "err", err)
		return journal.Batch{}, false, nil
	}
	if a.Seeded {
		return journal.Batch{}, false, nil
	}
	repo, ok := c.Repos[strings.ToLower(a.Repo)]
	if !ok {
		b, err := c.refusal(e, a.Repo+" has no review rules")
		return b, false, err
	}
	pr, subject, err := c.Poller.Ensure(ctx, repo, a.PR, Query)
	if err != nil {
		var api *github.APIError
		if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusGone) {
			b, err := c.refusal(e, "GitHub does not show it")
			return b, false, err
		}
		return journal.Batch{}, false, err
	}
	if pr.State != "open" {
		b, err := c.refusal(e, "it is "+pr.State)
		return b, false, err
	}

	now := c.now()
	data, err := json.Marshal(event.ReviewAsked{Source: a.Source, Key: a.Key, ItemURL: a.ItemURL, HeadSHA: pr.Head.SHA})
	if err != nil {
		return journal.Batch{}, false, err
	}
	ask := event.Event{
		DedupKey: event.DerivedKey(event.TypeReviewAsked, subject, a.Source, a.Key),
		Type:     event.TypeReviewAsked, SchemaVersion: event.SchemaVersion(event.TypeReviewAsked),
		OccurredAt: now, Subject: subject,
		Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan, Data: data,
	}
	note, err := c.acceptedNote(ctx, subject, pr, a)
	if err != nil {
		return journal.Batch{}, false, err
	}
	ev, _, err := inbox.NewEvent(note, inbox.Engine, now)
	if err != nil {
		return journal.Batch{}, false, err
	}
	return journal.Batch{Events: []event.Event{ask, ev}}, true, nil
}

// acceptedNote is the notification of an accepted ask. Whether a review
// follows is known now when the head is reviewed already (the ask is
// answered by that review) or failed too often (no review follows).
func (c *Consumer) acceptedNote(ctx context.Context, subject event.Subject, pr github.PullRequest, a event.AskReceived) (inbox.Notification, error) {
	evs, err := c.Journal.Read(ctx, journal.Query{Repo: subject.Repo, PR: subject.PR,
		Types: []event.Type{event.TypeRunStarted, event.TypeRunFinished}})
	if err != nil {
		return inbox.Notification{}, err
	}
	runs, err := queue.Runs(evs)
	if err != nil {
		return inbox.Notification{}, err
	}
	h := queue.Heads(runs, c.Reviewer)[queue.HeadKey(subject.Repo, subject.PR, pr.Head.SHA)]
	head := short(pr.Head.SHA)
	note := inbox.Notification{Kind: inbox.KindAskEnded, Repo: subject.Repo, PR: subject.PR, URL: pr.HTMLURL,
		Key: noteKey(a)}
	asked := "Asked by " + itemRef(a) + "."
	switch {
	case h != nil && !h.ReviewedAt.IsZero():
		note.Title = "asked: " + pr.Title + " · already reviewed at " + head
		note.RunID = h.ReviewedBy
		note.Body = asked + "\n\nvidan reviewed head " + head + " before the ask: that review answers it."
	case h != nil && h.Failed():
		note.Title = "asked: " + pr.Title + " · not reviewed: head " + head + " failed too often"
		note.Body = asked + "\n\nvidan's runs of head " + head + " failed too often to try again; no review follows."
	default:
		note.Kind, note.Title = inbox.KindReviewAsked, "asked: "+pr.Title
		note.Body = asked + "\n\nvidan reviews head " + head + " next, within the review budget."
	}
	return note, nil
}

// refusal is the batch of an ask that cannot be accepted: a note that says
// why.
func (c *Consumer) refusal(e event.Event, why string) (journal.Batch, error) {
	var a event.AskReceived
	_ = json.Unmarshal(e.Data, &a)
	link := fmt.Sprintf("https://github.com/%s/pull/%d", a.Repo, a.PR)
	ev, _, err := inbox.NewEvent(inbox.Notification{
		Kind: inbox.KindAskEnded, Title: fmt.Sprintf("asked: %s#%d · not reviewed: %s", a.Repo, a.PR, why),
		Body: "Asked by " + itemRef(a) + ".\n\nNot reviewed: " + why + ".", URL: link,
		Repo: a.Repo, PR: a.PR, Key: noteKey(a),
	}, inbox.Engine, c.now())
	if err != nil {
		return journal.Batch{}, err
	}
	return journal.Batch{Events: []event.Event{ev}}, nil
}

func noteKey(a event.AskReceived) string {
	return fmt.Sprintf("ask:%s:%s:%s#%d", a.Source, a.Key, strings.ToLower(a.Repo), a.PR)
}

func itemRef(a event.AskReceived) string {
	if a.ItemURL != "" {
		return a.ItemURL
	}
	return "item " + a.Key + " of source " + a.Source
}

func short(sha string) string { return sha[:min(len(sha), 10)] }

func (c *Consumer) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Consumer) log() *slog.Logger {
	if c.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return c.Log
}
