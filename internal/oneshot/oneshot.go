// Package oneshot decides whether and how vidan reviews one pull request named
// on the command line, outside the queue.
package oneshot

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
)

// Retention is about how long the production data the skills read is kept
// (metrics, profiles, logs): a review as of an older time finds less.
const Retention = 30 * 24 * time.Hour

// Kinds of pull request a review accepts.
const (
	KindOpen   = "open"
	KindDraft  = "draft"
	KindMerged = "merged"
)

// Where a review's time comes from.
const (
	AtNow      = "now"
	AtMergedAt = "merged_at"
	AtAsOf     = "--as-of"
)

// Target is a pull request vidan will review, and as of when.
type Target struct {
	Kind string
	// At is the review time: the data a review reads ends there.
	At     time.Time
	AtFrom string
	// Old is set when At is older than Retention.
	Old bool
}

// Decide applies the review policy to pr: an open pull request is reviewed
// as of now, a draft too (marked), a merged one only when allowMerged and as
// of its merge, and a closed one never. asOf, when not zero, sets the review
// time instead; it must not be in the future or before the pull request was
// opened.
func Decide(pr github.PullRequest, allowMerged bool, now, asOf time.Time) (Target, error) {
	var t Target
	switch {
	case pr.State == "open" && pr.Draft:
		t = Target{Kind: KindDraft, At: now, AtFrom: AtNow}
	case pr.State == "open":
		t = Target{Kind: KindOpen, At: now, AtFrom: AtNow}
	case pr.Merged && pr.MergedAt != nil:
		if !allowMerged {
			return Target{}, fmt.Errorf("pull request #%d was merged %s: review it with --merged, as of its merge", pr.Number, stamp(*pr.MergedAt))
		}
		t = Target{Kind: KindMerged, At: *pr.MergedAt, AtFrom: AtMergedAt}
	case pr.State == "closed":
		when := ""
		if pr.ClosedAt != nil {
			when = " " + stamp(*pr.ClosedAt)
		}
		return Target{}, fmt.Errorf("pull request #%d was closed without merge%s: vidan reviews open and merged pull requests", pr.Number, when)
	default:
		return Target{}, fmt.Errorf("pull request #%d has state %q, which vidan does not know", pr.Number, pr.State)
	}
	if !asOf.IsZero() {
		switch {
		case asOf.After(now):
			return Target{}, fmt.Errorf("--as-of %s is in the future", stamp(asOf))
		case asOf.Before(pr.CreatedAt):
			return Target{}, fmt.Errorf("--as-of %s is before the pull request was opened (%s)", stamp(asOf), stamp(pr.CreatedAt))
		}
		t.At, t.AtFrom = asOf, AtAsOf
	}
	// The review time is kept to the second, the precision every record of
	// it has.
	t.At = t.At.UTC().Truncate(time.Second)
	t.Old = now.Sub(t.At) > Retention
	return t, nil
}

// FindRepo returns the configured repository the URL's "owner/name" names,
// matched without regard to case, under its configured name. It must have a
// review section and a local_dir.
func FindRepo(cfg config.Config, repo string) (string, config.Repo, error) {
	for _, name := range cfg.GitHub.RepoNames() {
		if !strings.EqualFold(name, repo) {
			continue
		}
		r := cfg.GitHub.Repos[name]
		var errs []error
		if r.Review == nil {
			errs = append(errs, fmt.Errorf("github.repos[%s] has no review section, so no skills to review it with", name))
		}
		if r.LocalDir == "" {
			errs = append(errs, fmt.Errorf("github.repos[%s].local_dir is required: the local clone a review checks the pull request out from", name))
		}
		return name, r, errors.Join(errs...)
	}
	return "", config.Repo{}, fmt.Errorf("%s is not in github.repos: vidan reviews only the repositories its configuration lists", repo)
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
