// Package poller turns what GitHub shows into journal events.
package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

// GitHub is the part of the GitHub client the poller uses.
type GitHub interface {
	SearchPullRequests(ctx context.Context, query string) (github.SearchResult, error)
	PullRequest(ctx context.Context, repo string, number int) (github.PullRequest, error)
	Timelines(ctx context.Context, reqs []github.TimelineRequest) ([]github.Timeline, github.RateLimit, error)
	ReviewTeams(ctx context.Context, ids []string) (map[string][]string, github.RateLimit, error)
	Viewer(ctx context.Context) (github.Viewer, error)
	BranchPushes(ctx context.Context, repo, branch string) ([]github.Push, error)
	Now() time.Time
}

// Repo is a repository the poller watches, with the search queries that
// discover its pull requests.
type Repo struct {
	Name    string   // owner/name
	Queries []string // search queries, without a repo qualifier
}

// search is one discovery query as sent to GitHub, and the repository its
// repo: qualifier limits it to.
type search struct {
	repo, query string
}

// Poller reads GitHub and appends what it finds to the journal.
type Poller struct {
	gh       GitHub
	journal  *journal.Journal
	searches []search
	watched  map[string]bool // by lower-case owner/name
	log      *slog.Logger
}

// New returns a poller that watches the given repositories: it discovers
// their pull requests with their queries, each limited to its repository by
// an added repo: qualifier, and tracks only pull requests of these
// repositories.
func New(gh GitHub, j *journal.Journal, repos []Repo, log *slog.Logger) *Poller {
	p := &Poller{gh: gh, journal: j, watched: make(map[string]bool), log: log}
	for _, r := range repos {
		p.watched[strings.ToLower(r.Name)] = true
		for _, q := range r.Queries {
			p.searches = append(p.searches, search{repo: r.Name, query: q + " repo:" + r.Name})
		}
	}
	return p
}

// watches reports whether repo is a watched repository. GitHub compares
// repository names without regard to case, and so does vidan.
func (p *Poller) watches(repo string) bool { return p.watched[strings.ToLower(repo)] }

// DiscoverResult summarizes one discovery pass.
type DiscoverResult struct {
	Found int // pull requests the queries returned, each counted once
	New   int // of those, the ones seen for the first time
}

// Discover runs every query once and records a pr.discovered event for each
// pull request not seen before, which also starts tracking it. A pull request
// of a repository other than the one the query is limited to is skipped. A
// failing query does not stop the others, but a rate limit stops the pass:
// the returned error then tells how long to wait (see github.RateLimitWait).
func (p *Poller) Discover(ctx context.Context) (DiscoverResult, error) {
	var (
		res  DiscoverResult
		errs []error
		seen = make(map[event.Subject]bool)
	)
	for _, s := range p.searches {
		found, err := p.gh.SearchPullRequests(ctx, s.query)
		if err != nil {
			errs = append(errs, fmt.Errorf("query %q: %w", s.query, err))
			if _, limited := github.RateLimitWait(err); limited {
				break
			}
			continue
		}
		if found.Incomplete || found.Total > len(found.Items) {
			p.log.Warn("discovery query returned a partial result",
				"query", s.query, "total", found.Total, "returned", len(found.Items), "incomplete", found.Incomplete)
		}

		// The repo: qualifier should keep other repositories out; a renamed
		// repository, or a query that widens the search, can let them in.
		items := slices.DeleteFunc(slices.Clone(found.Items), func(item github.SearchItem) bool {
			return !strings.EqualFold(item.Repo, s.repo)
		})
		if skipped := len(found.Items) - len(items); skipped > 0 {
			p.log.Warn("discovery query returned pull requests of other repositories; skipped",
				"query", s.query, "skipped", skipped)
		}
		for _, item := range items {
			subject := event.Subject{Repo: item.Repo, PR: item.Number}
			if seen[subject] {
				continue
			}
			seen[subject] = true
			res.Found++

			isNew, err := p.discover(ctx, subject, item, s.query)
			if err != nil {
				errs = append(errs, err)
				if _, limited := github.RateLimitWait(err); limited {
					return res, errors.Join(errs...)
				}
				continue
			}
			if isNew {
				res.New++
			}
		}
	}
	return res, errors.Join(errs...)
}

// discover records the pull request unless it was discovered before, and
// reports whether it recorded it. The journal is checked first, so a known
// pull request costs no request to GitHub.
func (p *Poller) discover(ctx context.Context, subject event.Subject, item github.SearchItem, query string) (bool, error) {
	key := event.DerivedKey(event.TypePRDiscovered, subject)
	known, err := p.journal.Has(ctx, key)
	if err != nil {
		return false, err
	}
	if known {
		return false, p.retrack(ctx, subject, item)
	}

	pr, err := p.gh.PullRequest(ctx, subject.Repo, subject.PR)
	if err != nil {
		return false, fmt.Errorf("%s#%d: %w", subject.Repo, subject.PR, err)
	}
	return p.recordDiscovered(ctx, subject, pr, query)
}

// Ensure makes sure vidan discovered and tracks the pull request repo#number,
// which no discovery query may find, such as one a review ask names
// (docs/asks.md): it reads the pull request from GitHub, records it as
// discovered by query when it is new, and tracks it like any other. It
// returns the pull request as GitHub shows it now, and its subject, whose
// repository is spelled as GitHub spells it. A repository the poller does not
// watch is refused.
//
// Only the loop that runs Discover and Track may call it: a tracking cursor
// is written whole, and two writers would lose each other's progress.
func (p *Poller) Ensure(ctx context.Context, repo string, number int, query string) (github.PullRequest, event.Subject, error) {
	if !p.watches(repo) {
		return github.PullRequest{}, event.Subject{}, fmt.Errorf("%s is not watched", repo)
	}
	pr, err := p.gh.PullRequest(ctx, repo, number)
	if err != nil {
		return github.PullRequest{}, event.Subject{}, fmt.Errorf("%s#%d: %w", repo, number, err)
	}
	subject := event.Subject{Repo: repo, PR: number}
	if pr.Base.Repo != nil && strings.EqualFold(pr.Base.Repo.FullName, repo) {
		subject.Repo = pr.Base.Repo.FullName
	}
	known, err := p.journal.Has(ctx, event.DerivedKey(event.TypePRDiscovered, subject))
	if err != nil {
		return pr, subject, err
	}
	if known {
		err = p.retrack(ctx, subject, github.SearchItem{NodeID: pr.NodeID, Number: number, Repo: subject.Repo, Title: pr.Title, State: pr.State})
	} else {
		_, err = p.recordDiscovered(ctx, subject, pr, query)
	}
	return pr, subject, err
}

// recordDiscovered records pr as discovered by query, and starts tracking it, unless
// its discovery is recorded already; it reports whether it recorded it.
func (p *Poller) recordDiscovered(ctx context.Context, subject event.Subject, pr github.PullRequest, query string) (bool, error) {
	key := event.DerivedKey(event.TypePRDiscovered, subject)
	payload := event.PRDiscovered{
		NodeID:    pr.NodeID,
		Title:     pr.Title,
		Author:    pr.User.Login,
		URL:       pr.HTMLURL,
		State:     pr.State,
		Draft:     pr.Draft,
		BaseRef:   pr.Base.Ref,
		BaseSHA:   pr.Base.SHA,
		HeadRef:   pr.Head.Ref,
		HeadSHA:   pr.Head.SHA,
		CreatedAt: pr.CreatedAt,
		Query:     query,
	}
	if pr.Head.Repo != nil {
		payload.HeadRepo = pr.Head.Repo.FullName
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("%s#%d: %w", subject.Repo, subject.PR, err)
	}

	track, err := tracking{Repo: subject.Repo, PR: subject.PR, NodeID: pr.NodeID, Open: pr.State == "open"}.cursor()
	if err != nil {
		return false, err
	}
	inserted, err := p.journal.Write(ctx, journal.Batch{
		Events:  []event.Event{githubEvent(event.TypePRDiscovered, key, p.gh.Now(), subject, pr.User.Login, data)},
		Cursors: []journal.Cursor{track},
	})
	if err != nil {
		return false, err
	}
	return len(inserted) == 1, nil
}

// retrack makes sure a known pull request is tracked: one discovered before
// tracking existed gets a cursor, and one that was closed and is open again
// resumes from where its timeline was left, so that the reopening is recorded.
func (p *Poller) retrack(ctx context.Context, subject event.Subject, item github.SearchItem) error {
	t, tracked, err := p.tracking(ctx, subject)
	if err != nil {
		return err
	}
	if tracked && (t.Open || item.State != "open") {
		return nil
	}
	t.Repo, t.PR, t.NodeID, t.Open = subject.Repo, subject.PR, item.NodeID, true
	c, err := t.cursor()
	if err != nil {
		return err
	}
	_, err = p.journal.Write(ctx, journal.Batch{Cursors: []journal.Cursor{c}})
	return err
}

// githubEvent is an event observed on GitHub: see the actor and agent rule in
// package event.
func githubEvent(t event.Type, dedupKey string, occurred time.Time, subject event.Subject, actor string, data []byte) event.Event {
	return event.Event{
		DedupKey:      dedupKey,
		Type:          t,
		SchemaVersion: event.SchemaVersion(t),
		OccurredAt:    occurred,
		Subject:       subject,
		Source:        event.SourceGitHub,
		Actor:         actor,
		Agent:         event.AgentHuman,
		Data:          data,
	}
}
