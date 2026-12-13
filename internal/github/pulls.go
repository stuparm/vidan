package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PullHead is a pull request as the list endpoint gives it: enough to tell
// which branch it is from and where it stands.
type PullHead struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	State     string     `json:"state"` // open or closed
	Draft     bool       `json:"draft"`
	HTMLURL   string     `json:"html_url"`
	CreatedAt time.Time  `json:"created_at"`
	MergedAt  *time.Time `json:"merged_at"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
}

// PullRequestsByHead returns repo's pull requests ("owner/name") opened from
// branch of the same owner, in any state, newest first.
func (c *Client) PullRequestsByHead(ctx context.Context, repo, branch string) ([]PullHead, error) {
	owner, _, ok := strings.Cut(repo, "/")
	if !ok || branch == "" {
		return nil, fmt.Errorf("github: pull requests by head: bad repo %q or branch %q", repo, branch)
	}
	var prs []PullHead
	params := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "per_page": {"100"}}
	if err := c.get(ctx, "/repos/"+repo+"/pulls", params, &prs); err != nil {
		return nil, err
	}
	return prs, nil
}

// OpenPullRequests returns every open pull request of repo, page by page. A
// repository with more than max open is an error, never a partial list: a
// caller looking for one would take "not in the list" for "not there".
func (c *Client) OpenPullRequests(ctx context.Context, repo string, max int) ([]PullHead, error) {
	var all []PullHead
	for page := 1; ; page++ {
		var batch []PullHead
		params := url.Values{"state": {"open"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if err := c.get(ctx, "/repos/"+repo+"/pulls", params, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(all) > max {
			return nil, fmt.Errorf("github: %s has more than %d open pull requests", repo, max)
		}
		if len(batch) < 100 {
			return all, nil
		}
	}
}

// BranchHead returns the commit branch points at in repo, and whether the
// branch exists. Only GitHub's own "not found" means it does not; any other
// failure is an error.
func (c *Client) BranchHead(ctx context.Context, repo, branch string) (sha string, found bool, err error) {
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	var b struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	err = c.get(ctx, "/repos/"+repo+"/branches/"+strings.Join(parts, "/"), nil, &b)
	var apiErr *APIError
	switch {
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound:
		return "", false, nil
	case err != nil:
		return "", false, err
	case b.Commit.SHA == "":
		return "", false, fmt.Errorf("github: branch %s of %s: no commit in the answer", branch, repo)
	}
	return b.Commit.SHA, true, nil
}
