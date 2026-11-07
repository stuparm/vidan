// Package poller turns what GitHub shows into journal events.
package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

// GitHub is the part of the GitHub client the poller uses.
type GitHub interface {
	SearchPullRequests(ctx context.Context, query string) (github.SearchResult, error)
	PullRequest(ctx context.Context, repo string, number int) (github.PullRequest, error)
	Now() time.Time
}

// Poller reads GitHub and appends what it finds to the journal.
type Poller struct {
	gh      GitHub
	journal *journal.Journal
	queries []string
	log     *slog.Logger
}

// New returns a poller that discovers pull requests with the given search
// queries.
func New(gh GitHub, j *journal.Journal, queries []string, log *slog.Logger) *Poller {
	return &Poller{gh: gh, journal: j, queries: queries, log: log}
}

// DiscoverResult summarizes one discovery pass.
type DiscoverResult struct {
	Found int // pull requests the queries returned, each counted once
	New   int // of those, the ones seen for the first time
}

// Discover runs every query once and records a pr.discovered event for each
// pull request not seen before. A failing query does not stop the others, but
// a rate limit stops the pass: the returned error then tells how long to wait
// (see github.RateLimitWait).
func (p *Poller) Discover(ctx context.Context) (DiscoverResult, error) {
	var (
		res  DiscoverResult
		errs []error
		seen = make(map[event.Subject]bool)
	)
	for _, query := range p.queries {
		found, err := p.gh.SearchPullRequests(ctx, query)
		if err != nil {
			errs = append(errs, fmt.Errorf("query %q: %w", query, err))
			if _, limited := github.RateLimitWait(err); limited {
				break
			}
			continue
		}
		if found.Incomplete || found.Total > len(found.Items) {
			p.log.Warn("discovery query returned a partial result",
				"query", query, "total", found.Total, "returned", len(found.Items), "incomplete", found.Incomplete)
		}

		for _, item := range found.Items {
			subject := event.Subject{Repo: item.Repo, PR: item.Number}
			if seen[subject] {
				continue
			}
			seen[subject] = true
			res.Found++

			isNew, err := p.discover(ctx, subject, query)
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
func (p *Poller) discover(ctx context.Context, subject event.Subject, query string) (bool, error) {
	key := event.DerivedKey(event.TypePRDiscovered, subject)
	known, err := p.journal.Has(ctx, key)
	if err != nil || known {
		return false, err
	}

	pr, err := p.gh.PullRequest(ctx, subject.Repo, subject.PR)
	if err != nil {
		return false, fmt.Errorf("%s#%d: %w", subject.Repo, subject.PR, err)
	}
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

	inserted, err := p.journal.Append(ctx, event.Event{
		DedupKey:      key,
		Type:          event.TypePRDiscovered,
		SchemaVersion: event.PRDiscoveredSchemaVersion,
		OccurredAt:    p.gh.Now(),
		Subject:       subject,
		Source:        event.SourceGitHub,
		Actor:         pr.User.Login,
		Agent:         event.AgentHuman,
		Data:          data,
	})
	if err != nil {
		return false, err
	}
	return len(inserted) == 1, nil
}
