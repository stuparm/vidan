package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serve starts a fake API whose handler is h, and a client for it.
func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "secret-token", "vidan/test")
}

func TestRequestHeaders(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		want := map[string]string{
			"Authorization":        "Bearer secret-token",
			"Accept":               "application/vnd.github+json",
			"X-Github-Api-Version": "2022-11-28",
			"User-Agent":           "vidan/test",
		}
		for k, v := range want {
			if got := r.Header.Get(k); got != v {
				t.Errorf("header %s = %q, want %q", k, got, v)
			}
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Write([]byte(`{"number": 1}`))
	})
	if _, err := c.PullRequest(context.Background(), "acme/api", 1); err != nil {
		t.Fatal(err)
	}
}

func TestSearchPullRequests(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/issues" {
			t.Errorf("path = %s", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("q") != "is:pr review-requested:@me" || q.Get("per_page") != "100" || q.Get("sort") != "updated" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{
			"total_count": 140, "incomplete_results": true,
			"items": [
				{"node_id": "PR_1", "number": 7, "title": "Add cache", "repository_url": "https://api.github.com/repos/acme/api", "pull_request": {"url": "x"}},
				{"node_id": "I_2", "number": 8, "title": "An issue", "repository_url": "https://api.github.com/repos/acme/api"}
			]}`))
	})
	res, err := c.SearchPullRequests(context.Background(), "is:pr review-requested:@me")
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 140 || !res.Incomplete {
		t.Errorf("total/incomplete = %d/%v", res.Total, res.Incomplete)
	}
	want := SearchItem{NodeID: "PR_1", Number: 7, Repo: "acme/api", Title: "Add cache"}
	if len(res.Items) != 1 || res.Items[0] != want {
		t.Errorf("items = %+v, want only %+v (the issue dropped)", res.Items, want)
	}
}

func TestPullRequest(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/api/pulls/7" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{
			"node_id": "PR_1", "number": 7, "title": "Add cache", "state": "open", "draft": true,
			"html_url": "https://github.com/acme/api/pull/7", "created_at": "2026-11-01T10:00:00Z",
			"user": {"login": "alice"},
			"base": {"ref": "main", "sha": "b1", "repo": {"id": 41, "full_name": "acme/api", "private": true}},
			"head": {"ref": "cache", "sha": "h1", "repo": null}
		}`))
	})
	pr, err := c.PullRequest(context.Background(), "acme/api", 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.User.Login != "alice" || !pr.Draft || pr.Base.SHA != "b1" || pr.Head.Ref != "cache" || pr.Head.Repo != nil {
		t.Errorf("pull request = %+v", pr)
	}
	if b := pr.Base.Repo; b == nil || b.ID != 41 || b.FullName != "acme/api" || !b.Private {
		t.Errorf("base repo = %+v", pr.Base.Repo)
	}
	if !pr.CreatedAt.Equal(time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("created_at = %v", pr.CreatedAt)
	}
}

func TestNowFollowsGitHubClock(t *testing.T) {
	githubTime := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", githubTime.Format(http.TimeFormat))
		w.Write([]byte(`{}`))
	})
	if d := time.Since(c.Now()); d < -time.Minute || d > time.Minute {
		t.Errorf("before any response, Now() is %s off the local clock", d)
	}
	if _, err := c.PullRequest(context.Background(), "acme/api", 1); err != nil {
		t.Fatal(err)
	}
	if d := c.Now().Sub(githubTime); d < 0 || d > time.Second {
		t.Errorf("Now() = %v, want just after %v", c.Now(), githubTime)
	}
}

func TestErrors(t *testing.T) {
	githubTime := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name      string
		status    int
		headers   map[string]string
		body      string
		wantWait  time.Duration // 0 means not a rate limit
		wantError string
	}{
		{
			name:   "primary limit",
			status: http.StatusForbidden,
			headers: map[string]string{
				"X-RateLimit-Remaining": "0",
				"X-RateLimit-Reset":     strconv.FormatInt(githubTime.Add(90*time.Second).Unix(), 10),
				"X-RateLimit-Resource":  "search",
			},
			body:     `{"message": "API rate limit exceeded"}`,
			wantWait: 90 * time.Second,
		},
		{
			name:     "secondary limit with Retry-After",
			status:   http.StatusTooManyRequests,
			headers:  map[string]string{"Retry-After": "30"},
			body:     `{"message": "You have exceeded a secondary rate limit"}`,
			wantWait: 30 * time.Second,
		},
		{
			name:     "secondary limit without headers",
			status:   http.StatusForbidden,
			body:     `{"message": "You have exceeded a secondary rate limit"}`,
			wantWait: time.Minute,
		},
		{
			name:      "missing permission",
			status:    http.StatusForbidden,
			headers:   map[string]string{"X-RateLimit-Remaining": "4000"},
			body:      `{"message": "Resource protected by organization SAML enforcement"}`,
			wantError: "HTTP 403: Resource protected by organization SAML enforcement",
		},
		{
			name:      "invalid search query",
			status:    http.StatusUnprocessableEntity,
			body:      `{"message": "Validation Failed", "errors": [{"message": "The listed team cannot be searched", "resource": "Search"}]}`,
			wantError: "HTTP 422: Validation Failed: The listed team cannot be searched",
		},
		{
			name:      "not found",
			status:    http.StatusNotFound,
			body:      `{"message": "Not Found"}`,
			wantError: "HTTP 404: Not Found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := serve(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Date", githubTime.Format(http.TimeFormat))
				for k, v := range tt.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			})
			_, err := c.PullRequest(context.Background(), "acme/api", 1)
			if err == nil {
				t.Fatal("no error")
			}
			wait, limited := RateLimitWait(err)
			if tt.wantWait > 0 {
				// The clock has advanced slightly past the Date header.
				if !limited || wait > tt.wantWait || wait < tt.wantWait-time.Second {
					t.Errorf("RateLimitWait = %s, %v; want about %s", wait, limited, tt.wantWait)
				}
				return
			}
			var apiErr *APIError
			if limited || !errors.As(err, &apiErr) || apiErr.Error() != tt.wantError {
				t.Errorf("err = %v, want APIError %q", err, tt.wantError)
			}
		})
	}
}

func TestTokenPrefersEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", " from-env \n")
	got, err := Token(context.Background())
	if err != nil || got != "from-env" {
		t.Errorf("Token() = %q, %v", got, err)
	}
}

func TestTokenFromGitHubCLI(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n[ \"$1 $2\" = \"auth token\" ] && echo from-gh\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", dir)
	got, err := Token(context.Background())
	if err != nil || got != "from-gh" {
		t.Errorf("Token() = %q, %v", got, err)
	}

	t.Setenv("PATH", t.TempDir()) // no gh
	if _, err := Token(context.Background()); err == nil {
		t.Error("Token() without GITHUB_TOKEN and gh succeeded")
	}
}

func TestListIssueComments(t *testing.T) {
	var pages []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/api/issues/7/comments" || r.URL.Query().Get("per_page") != "100" {
			t.Errorf("request = %s", r.URL)
		}
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		var items []string
		n := 100
		if page == "2" {
			n = 1
		}
		for i := 0; i < n; i++ {
			items = append(items, fmt.Sprintf(`{"id": %s%d, "body": "b", "html_url": "u", "user": {"login": "alice"}}`, page, i))
		}
		w.Write([]byte("[" + strings.Join(items, ",") + "]"))
	})
	comments, err := c.ListIssueComments(context.Background(), "acme/api", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 101 || strings.Join(pages, ",") != "1,2" || comments[0].User.Login != "alice" {
		t.Errorf("%d comments from pages %v", len(comments), pages)
	}
}

func TestCreateIssueComment(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/api/issues/7/comments" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["body"] != "hello" {
			t.Errorf("body = %v, %v", body, err)
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id": 42, "html_url": "https://github.com/acme/api/pull/7#issuecomment-42", "body": "hello", "user": {"login": "me"}}`))
	})
	comment, err := c.CreateIssueComment(context.Background(), "acme/api", 7, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if comment.ID != 42 || !strings.HasSuffix(comment.HTMLURL, "issuecomment-42") {
		t.Errorf("comment = %+v", comment)
	}
}

func TestCreateIssueCommentRefused(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message": "Resource not accessible by personal access token"}`))
	})
	_, err := c.CreateIssueComment(context.Background(), "acme/api", 7, "hello")
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusForbidden {
		t.Errorf("err = %v, want an APIError 403", err)
	}
}

func TestCreatedOnlyForPost(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{}`))
	})
	if _, err := c.PullRequest(context.Background(), "acme/api", 7); err == nil {
		t.Error("a 201 to a GET was taken as success")
	}
}
