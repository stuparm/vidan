// Package github is a small typed client for the parts of the GitHub REST API
// that vidan reads, and the one thing it writes: a pull request comment with
// a review (CreateIssueComment). Its types mirror GitHub's JSON; it knows
// nothing about vidan's events.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultAPIURL is the REST API of github.com.
const DefaultAPIURL = "https://api.github.com"

// Client calls the GitHub REST API. It is safe for concurrent use.
type Client struct {
	baseURL   string
	token     string
	userAgent string
	http      *http.Client
	clock     clock
}

// NewClient returns a client for the API at baseURL, authenticated with token.
// GitHub rejects requests without a User-Agent.
func NewClient(baseURL, token, userAgent string) *Client {
	return &Client{
		baseURL:   strings.TrimSuffix(baseURL, "/"),
		token:     token,
		userAgent: userAgent,
		http:      &http.Client{Timeout: 30 * time.Second},
	}
}

// Now returns the current time on GitHub's clock: the Date header of the last
// response plus the time elapsed since. Before the first response it is the
// local clock.
func (c *Client) Now() time.Time { return c.clock.now() }

// SearchResult is the first page of a pull request search.
type SearchResult struct {
	Total      int  // matches GitHub counted, including any beyond Items
	Incomplete bool // GitHub timed out and may have missed matches
	Items      []SearchItem
}

// SearchItem is a pull request found by a search.
type SearchItem struct {
	NodeID string
	Number int
	Repo   string // "owner/name"
	Title  string
	State  string // open or closed
}

// SearchPullRequests runs a search query and returns up to 100 pull requests,
// most recently updated first. Issues the query matches are dropped. The
// search index can lag behind GitHub by a few minutes.
func (c *Client) SearchPullRequests(ctx context.Context, query string) (SearchResult, error) {
	var page struct {
		TotalCount        int  `json:"total_count"`
		IncompleteResults bool `json:"incomplete_results"`
		Items             []struct {
			NodeID        string          `json:"node_id"`
			Number        int             `json:"number"`
			Title         string          `json:"title"`
			State         string          `json:"state"`
			RepositoryURL string          `json:"repository_url"`
			PullRequest   json.RawMessage `json:"pull_request"` // present only for pull requests
		} `json:"items"`
	}
	params := url.Values{"q": {query}, "per_page": {"100"}, "sort": {"updated"}, "order": {"desc"}}
	if err := c.get(ctx, "/search/issues", params, &page); err != nil {
		return SearchResult{}, err
	}

	res := SearchResult{Total: page.TotalCount, Incomplete: page.IncompleteResults}
	for _, it := range page.Items {
		if it.PullRequest == nil {
			continue
		}
		repo, err := repoFromURL(it.RepositoryURL)
		if err != nil {
			return SearchResult{}, err
		}
		res.Items = append(res.Items, SearchItem{NodeID: it.NodeID, Number: it.Number, Repo: repo, Title: it.Title, State: it.State})
	}
	return res, nil
}

// repoFromURL returns "owner/name" from an API repository URL such as
// https://api.github.com/repos/owner/name.
func repoFromURL(raw string) (string, error) {
	_, rest, ok := strings.Cut(raw, "/repos/")
	owner, name, slash := strings.Cut(rest, "/")
	if !ok || !slash || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("github: unexpected repository URL %q", raw)
	}
	return owner + "/" + name, nil
}

// PullRequest is the part of a pull request vidan reads.
type PullRequest struct {
	NodeID    string    `json:"node_id"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"` // "open" or "closed"
	Draft     bool      `json:"draft"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	User      User      `json:"user"`
	Base      Branch    `json:"base"`
	Head      Branch    `json:"head"`

	Merged         bool       `json:"merged"`
	MergedAt       *time.Time `json:"merged_at"`
	ClosedAt       *time.Time `json:"closed_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Commits        int        `json:"commits"`
	ChangedFiles   int        `json:"changed_files"`
	Additions      int        `json:"additions"`
	Deletions      int        `json:"deletions"`
}

// User is a GitHub account.
type User struct {
	Login string `json:"login"`
}

// Branch is one side of a pull request.
type Branch struct {
	Ref  string      `json:"ref"`
	SHA  string      `json:"sha"`
	Repo *Repository `json:"repo"` // nil when the head fork was deleted
}

// Repository identifies a repository.
type Repository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"` // "owner/name"
	// Private is false for a public repository, and also when GitHub left
	// it out: whoever needs it private must treat false as public.
	Private bool `json:"private"`
}

// PullRequest fetches pull request number in repo ("owner/name").
func (c *Client) PullRequest(ctx context.Context, repo string, number int) (PullRequest, error) {
	var pr PullRequest
	err := c.get(ctx, "/repos/"+repo+"/pulls/"+strconv.Itoa(number), nil, &pr)
	return pr, err
}

func (c *Client) get(ctx context.Context, path string, params url.Values, out any) error {
	body, err := c.do(ctx, http.MethodGet, path, params, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("github: GET %s: decode: %w", path, err)
	}
	return nil
}

// do sends a request and returns the body of a 200 response, or of a 201 to a
// POST (a created comment). Any other status becomes a RateLimitError or an
// APIError.
func (c *Client) do(ctx context.Context, method, path string, params url.Values, reqBody []byte) ([]byte, error) {
	target := c.baseURL + path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", c.userAgent)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", method, path, noAnswer(err))
	}
	defer resp.Body.Close()
	c.clock.observe(resp.Header)

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: read body: %w", method, path, noAnswer(err))
	}
	created := method == http.MethodPost && resp.StatusCode == http.StatusCreated
	if resp.StatusCode != http.StatusOK && !created {
		return nil, fmt.Errorf("github: %s %s: %w", method, path, responseError(resp, body, c.clock.now()))
	}
	return body, nil
}

// RateLimitError means GitHub refused a request because a rate limit was hit.
type RateLimitError struct {
	Resource string        // the limit's bucket: core, search, graphql, ...
	Wait     time.Duration // how long to wait before trying again
	Message  string
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limit (%s): retry in %s: %s", e.Resource, e.Wait.Round(time.Second), e.Message)
}

// APIError is any other unsuccessful response.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message) }

// RateLimitWait reports how long to wait if err is or wraps a RateLimitError.
func RateLimitWait(err error) (time.Duration, bool) {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return rl.Wait, true
	}
	return 0, false
}

// NoAnswerError means GitHub did not answer a request: the DNS lookup, the
// connection or reading the response failed or timed out, as when the
// machine is offline or wakes from sleep without a network. Its message is
// the underlying error's.
type NoAnswerError struct {
	Err error
}

func (e *NoAnswerError) Error() string { return e.Err.Error() }
func (e *NoAnswerError) Unwrap() error { return e.Err }

// noAnswer wraps err, from sending a request or reading its response, in a
// NoAnswerError when it is a network failure. A canceled context is not one,
// nor a certificate that fails verification: no network fixes that.
func noAnswer(err error) error {
	inner := err
	var ue *url.Error
	if errors.As(err, &ue) {
		inner = ue.Err // a url.Error is itself a net.Error
	}
	var ne net.Error
	network := errors.As(inner, &ne) || errors.Is(inner, io.EOF) || errors.Is(inner, io.ErrUnexpectedEOF)
	if !network || errors.Is(inner, context.Canceled) {
		return err
	}
	return &NoAnswerError{Err: err}
}

// Unreachable reports whether err is GitHub not answering at all: every error
// joined in it is a NoAnswerError. An error with an HTTP status (GitHub
// answered) or any other failure in it makes it false.
func Unreachable(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case *NoAnswerError:
		return true
	case interface{ Unwrap() []error }:
		errs := e.Unwrap()
		for _, x := range errs {
			if !Unreachable(x) {
				return false
			}
		}
		return len(errs) > 0
	case interface{ Unwrap() error }:
		return Unreachable(e.Unwrap())
	}
	return false
}

// responseError tells rate limits apart from other failures. GitHub answers
// both its primary and its secondary rate limits with 403 or 429, and also
// uses 403 for missing permissions, which waiting does not fix.
func responseError(resp *http.Response, body []byte, now time.Time) error {
	var payload struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"` // details, e.g. why a search query is invalid
	}
	_ = json.Unmarshal(body, &payload)
	msg := payload.Message
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	for _, e := range payload.Errors {
		if e.Message != "" {
			msg += ": " + e.Message
		}
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		limit := &RateLimitError{Resource: resp.Header.Get("X-RateLimit-Resource"), Message: msg}
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			limit.Wait = time.Duration(secs) * time.Second
			return limit
		}
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				limit.Wait = max(time.Unix(reset, 0).Sub(now), 0)
				return limit
			}
		}
		// GitHub's guidance for a secondary limit without either header: wait
		// at least a minute.
		if strings.Contains(strings.ToLower(msg), "rate limit") {
			limit.Wait = time.Minute
			return limit
		}
	}
	return &APIError{Status: resp.StatusCode, Message: msg}
}

// clock follows GitHub's clock from the Date headers of its responses.
type clock struct {
	mu   sync.Mutex
	date time.Time // the last Date header
	at   time.Time // when it was received, with a monotonic reading
}

func (c *clock) observe(h http.Header) {
	date, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.date, c.at = date.UTC(), time.Now()
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.date.IsZero() {
		return time.Now().UTC()
	}
	return c.date.Add(time.Since(c.at))
}
