package job

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/outbound"
)

// GitHubReads are the reads of GitHub a fix needs; *github.Client has them.
type GitHubReads interface {
	PullRequestsByHead(ctx context.Context, repo, branch string) ([]github.PullHead, error)
	OpenPullRequests(ctx context.Context, repo string, max int) ([]github.PullHead, error)
	BranchHead(ctx context.Context, repo, branch string) (string, bool, error)
}

// What publishing a committed fix came to, besides FixFailed and
// FixSkipped.
const (
	FixExists       = "exists"        // the alert has a pull request already: no fix ran
	FixPushed       = "pushed"        // the branch is pushed: a person opens the pull request
	FixHeld         = "held"          // committed, not pushed: it changes what a person must see first
	FixWouldPublish = "would_publish" // publish is off: committed and kept, nothing pushed
)

// maxOpenPRs bounds the open pull requests read to find an alert's.
const maxOpenPRs = 3000

// pushTimeout bounds a push, which a stop does not cut short.
const pushTimeout = 2 * time.Minute

// ExistingPR is the pull request the job's alert has already: its own
// branch's, in any state; else an open one from another firing (pattern).
// A merged fix of another firing does not count: the alert fires again, so
// that fix needs a release, which a new fix run finds. A failed read is an
// error, never "none".
func ExistingPR(ctx context.Context, gh GitHubReads, repo, branch string, pattern *regexp.Regexp) (*github.PullHead, error) {
	own, err := gh.PullRequestsByHead(ctx, repo, branch)
	if err != nil {
		return nil, fmt.Errorf("couldn't check GitHub for this alert's pull request: %w", err)
	}
	if len(own) > 0 {
		return &own[0], nil
	}
	open, err := gh.OpenPullRequests(ctx, repo, maxOpenPRs)
	if err != nil {
		return nil, fmt.Errorf("couldn't check GitHub for this alert's pull request: %w", err)
	}
	for i := range open {
		if pattern.MatchString(open[i].Head.Ref) {
			return &open[i], nil
		}
	}
	return nil, nil
}

// PRText is the pull request vidan prepares for a person to open.
type PRText struct{ Title, Body string }

// prText is the pull request of a committed fix: the session's title (else
// the commit's subject) and body, sanitized, the review's notes, and the
// configured footer with {alert} and {report}.
func prText(f config.Fix, out FixOutcome, alertLink, reportURL string, strip []string) PRText {
	title := out.Answer.PRTitle
	if strings.TrimSpace(title) == "" {
		title, _, _ = strings.Cut(commitMessage(out.Answer, ""), "\n")
	}
	body := strings.TrimSpace(out.Answer.PRBody)
	if body == "" {
		body = "_The fix run wrote no description._"
	}
	body = outbound.PRBody(body, f.PR.LinkHosts, strip)
	if out.NotReviewed && f.PR.NotReviewed != "" {
		body += "\n\n" + f.PR.NotReviewed
	}
	if out.OpenPoints != "" && f.PR.OpenPoints != "" {
		points := outbound.PRBody(out.OpenPoints, f.PR.LinkHosts, strip)
		body += "\n\n" + strings.ReplaceAll(f.PR.OpenPoints, "{points}", points)
	}
	if f.PR.Footer != "" {
		body += "\n\n" + strings.NewReplacer("{alert}", alertLink, "{report}", reportURL).Replace(f.PR.Footer)
	}
	return PRText{Title: outbound.PRTitle(title, strip), Body: body}
}

// CompareURL is where a person opens the pull request of branch into base:
// GitHub's compare page, with the title, and the body when it is short
// enough for a link, filled in; with no title, the short link alone.
func CompareURL(repo, base, branch string, text PRText) string {
	esc := func(ref string) string {
		parts := strings.Split(ref, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return strings.Join(parts, "/")
	}
	link := "https://github.com/" + repo + "/compare/" + esc(base) + "..." + esc(branch) + "?expand=1"
	if text.Title == "" {
		return link
	}
	q := url.Values{"expand": {"1"}, "title": {text.Title}}
	if len(text.Body) <= 4000 {
		q.Set("body", text.Body)
	}
	return "https://github.com/" + repo + "/compare/" + esc(base) + "..." + esc(branch) + "?" + q.Encode()
}

// Publish takes a committed fix the rest of the way, and updates out: pr.md
// holds the pull request as it would be opened; a fix that changes what a
// person must see first is held; with publish off it is kept; otherwise the
// branch is pushed (create only) unless it exists: at the fix's own head (a
// retry), or at a head this group pushed before (fix.pushed), it counts as
// pushed; any other branch of that name is left alone. A push is recorded as
// fix.pushed at n; it returns the next n.
func (r *Runner) Publish(ctx context.Context, j Job, d *Dir, out *FixOutcome, branch, alertLink, reportURL string, n int) (int, error) {
	f := j.Pipeline.Fix
	if out.Status != FixCommitted || len(out.Commits) == 0 {
		return n, nil
	}
	i := slices.IndexFunc(d.Worktrees, func(w Worktree) bool { return w.Repo == f.Repo })
	if i < 0 {
		return n, fmt.Errorf("%s is not checked out for the job", f.Repo)
	}
	wt := d.Worktrees[i]
	home, _ := os.UserHomeDir()
	text := prText(*f, *out, alertLink, reportURL, []string{wt.Git.Worktree, d.Path, home})
	// The short link goes into the fix line, the knowledge and the events;
	// the one with the text filled in, often several KB, into pr.md only.
	out.Branch, out.Title = branch, text.Title
	out.URL = CompareURL(f.Repo, wt.Base, branch, PRText{})
	prefilled := CompareURL(f.Repo, wt.Base, branch, text)
	if err := os.WriteFile(filepath.Join(d.Path, "pr.md"), []byte("# "+text.Title+"\n\n"+text.Body+"\n\n---\nOpen it, filled in: "+prefilled+"\n"), 0o600); err != nil {
		return n, err
	}
	for _, s := range []string{branch, text.Title, text.Body} {
		if w, found := outbound.Forbidden(s, j.Pipeline.Forbidden...); found {
			out.Status, out.Reason = FixFailed, fmt.Sprintf("not published: the pull request holds %q, which vidan never writes", w)
			return n, nil
		}
	}
	if err := checkout.ValidBranch(branch, wt.Base); err != nil {
		out.Status, out.Reason = FixFailed, "not published: "+err.Error()
		return n, nil
	}
	if len(out.Commit.Sensitive) > 0 {
		out.Status = FixHeld
		out.Reason = "it waits for a person: " + strings.Join(out.Commit.Sensitive, "; ")
		return n, nil
	}
	if f.Publish != "on" {
		out.Status = FixWouldPublish
		return n, nil
	}
	head := out.Commits[len(out.Commits)-1]
	remote, found, err := r.GitHub.BranchHead(ctx, f.Repo, branch)
	if err != nil {
		out.Status, out.Reason = FixFailed, "couldn't check GitHub for the branch: "+err.Error()
		return n, nil
	}
	if found {
		earlier, err := r.pushedHeads(ctx, j.Pipeline.Name, j.Group)
		if err != nil {
			return n, err
		}
		if remote != head && !slices.Contains(earlier, remote) {
			out.Status, out.Reason = FixSkipped, fmt.Sprintf("the branch `%s` exists already, with other commits", branch)
			return n, nil
		}
		if remote != head {
			out.Status = FixPushed // an earlier job of this group pushed it; its link stands
			return n, nil
		}
	} else {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushTimeout)
		err := checkout.PushFix(pctx, wt.LocalDir, wt.Fetch, wt.SHA, head, out.Commits, branch, wt.Base)
		cancel()
		if err != nil {
			out.Status, out.Reason = FixFailed, "the fix branch couldn't be pushed: "+err.Error()
			return n, nil
		}
	}
	if err := r.write(context.WithoutCancel(ctx), event.TypeFixPushed, j.ID, n,
		event.FixPushed{N: n, Repo: f.Repo, Branch: branch, SHA: head, URL: out.URL}); err != nil {
		return n, err
	}
	out.Status = FixPushed
	return n + 1, nil
}

// pushedHeads are the heads this pipeline's jobs of group pushed before.
func (r *Runner) pushedHeads(ctx context.Context, pipeline, group string) ([]string, error) {
	evs, err := r.Journal.Read(ctx, journal.Query{Types: []event.Type{event.TypeFixPushed, event.TypeJobQueued}})
	if err != nil {
		return nil, err
	}
	ofGroup := map[string]bool{}
	var heads []string
	for _, e := range evs {
		switch e.Type {
		case event.TypeJobQueued:
			var q event.JobQueued
			if json.Unmarshal(e.Data, &q) == nil && q.Pipeline == pipeline && q.Group == group {
				ofGroup[e.Subject.Job] = true
			}
		case event.TypeFixPushed:
			var p event.FixPushed
			if json.Unmarshal(e.Data, &p) == nil && ofGroup[e.Subject.Job] {
				heads = append(heads, p.SHA)
			}
		}
	}
	return heads, nil
}
