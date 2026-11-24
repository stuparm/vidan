package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// IssueComment is a comment in a pull request's conversation: GitHub keeps
// those as the comments of the issue behind the pull request.
type IssueComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
}

// maxCommentPages bounds ListIssueComments: 50 pages of 100 comments.
const maxCommentPages = 50

// ListIssueComments returns the conversation comments of a pull request,
// oldest first.
func (c *Client) ListIssueComments(ctx context.Context, repo string, number int) ([]IssueComment, error) {
	path := "/repos/" + repo + "/issues/" + strconv.Itoa(number) + "/comments"
	var all []IssueComment
	for page := 1; page <= maxCommentPages; page++ {
		var batch []IssueComment
		params := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if err := c.get(ctx, path, params, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("github: %s has more than %d comments", path, maxCommentPages*100)
}

// CreateIssueComment posts body as a new conversation comment on a pull
// request. It is the one call of this client that writes to GitHub.
func (c *Client) CreateIssueComment(ctx context.Context, repo string, number int, body string) (IssueComment, error) {
	path := "/repos/" + repo + "/issues/" + strconv.Itoa(number) + "/comments"
	req, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return IssueComment{}, err
	}
	resp, err := c.do(ctx, http.MethodPost, path, nil, req)
	if err != nil {
		return IssueComment{}, err
	}
	var comment IssueComment
	if err := json.Unmarshal(resp, &comment); err != nil {
		return IssueComment{}, fmt.Errorf("github: POST %s: decode: %w", path, err)
	}
	if comment.ID == 0 || comment.HTMLURL == "" {
		return IssueComment{}, fmt.Errorf("github: POST %s: the answer has no comment id or URL", path)
	}
	return comment, nil
}
