package post

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/comment"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
)

var head = strings.Repeat("a", 40)

// fakeGitHub is a pull request with comments, as GitHub would answer for it.
type fakeGitHub struct {
	pr       github.PullRequest
	login    string
	comments []github.IssueComment
	created  int
	failPost error
	failRead error // reading the pull request fails
}

func (f *fakeGitHub) PullRequest(context.Context, string, int) (github.PullRequest, error) {
	if f.failRead != nil {
		return github.PullRequest{}, f.failRead
	}
	return f.pr, nil
}
func (f *fakeGitHub) Viewer(context.Context) (github.Viewer, error) {
	return github.Viewer{Login: f.login}, nil
}
func (f *fakeGitHub) ListIssueComments(context.Context, string, int) ([]github.IssueComment, error) {
	return f.comments, nil
}
func (f *fakeGitHub) CreateIssueComment(_ context.Context, _ string, _ int, body string) (github.IssueComment, error) {
	if f.failPost != nil {
		return github.IssueComment{}, f.failPost
	}
	f.created++
	c := github.IssueComment{ID: int64(100 + f.created), Body: body, User: github.User{Login: f.login},
		HTMLURL: fmt.Sprintf("https://github.com/acme/api/pull/7#issuecomment-%d", 100+f.created), CreatedAt: time.Now()}
	f.comments = append(f.comments, c)
	return c, nil
}

func openPR() *fakeGitHub {
	pr := github.PullRequest{Number: 7, State: "open"}
	pr.Head.SHA = head
	return &fakeGitHub{pr: pr, login: "me"}
}

func testReport() reviewer.Report {
	return reviewer.Report{
		RunID: "20261118T131116Z-acme-api-7-aaaaaaaaaa", Reviewer: "claude", Repo: "acme/api", Number: 7,
		Status: event.RunSucceeded, HeadSHA: head, ReviewAt: time.Date(2026, 11, 18, 13, 11, 16, 0, time.UTC),
		Summary: "Fine.",
	}
}

func setup(t *testing.T) (*journal.Journal, Request) {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j, Request{Report: testReport(), Header: comment.DefaultHeader, StateDir: t.TempDir(), Source: event.SourceCLI}
}

func recorded(t *testing.T, j *journal.Journal) []event.CommentPosted {
	t.Helper()
	cs, err := Comments(context.Background(), j, "acme/api", 7, testReport().RunID)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestPostOncePerHead(t *testing.T) {
	ctx := context.Background()
	j, req := setup(t)
	gh := openPR()
	out, err := Review(ctx, gh, j, req)
	if err != nil || out.Status != Posted || gh.created != 1 {
		t.Fatalf("first post: %+v, %v, created %d", out, err, gh.created)
	}
	if _, h, ok := comment.ParseMarker(gh.comments[0].Body); !ok || h != head {
		t.Errorf("posted body has no marker of the head:\n%s", gh.comments[0].Body)
	}
	cs := recorded(t, j)
	if len(cs) != 1 || cs[0].CommentID != 101 || cs[0].Backfilled || cs[0].BodySHA256 == "" {
		t.Fatalf("recorded = %+v", cs)
	}
	evs, _ := j.Read(ctx, journal.Query{Types: []event.Type{event.TypeCommentPosted}})
	if evs[0].Actor != "me" || evs[0].Source != event.SourceCLI {
		t.Errorf("event actor %q source %q", evs[0].Actor, evs[0].Source)
	}

	out, err = Review(ctx, gh, j, req)
	if err != nil || out.Status != AlreadyPosted || gh.created != 1 || len(recorded(t, j)) != 1 {
		t.Errorf("second post: %+v, %v, created %d, recorded %d", out, err, gh.created, len(recorded(t, j)))
	}

	req.Force = true
	if out, err = Review(ctx, gh, j, req); err != nil || out.Status != Posted || gh.created != 2 || len(recorded(t, j)) != 2 {
		t.Errorf("forced post: %+v, %v, created %d", out, err, gh.created)
	}
}

func TestBackfill(t *testing.T) {
	ctx := context.Background()
	j, req := setup(t)
	gh := openPR()
	body, _, _ := comment.Body(testReport(), comment.DefaultHeader)
	gh.comments = []github.IssueComment{{ID: 55, Body: body, User: github.User{Login: "Me"}, HTMLURL: "u55", CreatedAt: time.Now()}}
	for range 2 {
		out, err := Review(ctx, gh, j, req)
		if err != nil || out.Status != AlreadyPosted || out.URL != "u55" {
			t.Fatalf("Review = %+v, %v", out, err)
		}
	}
	if cs := recorded(t, j); len(cs) != 1 || !cs[0].Backfilled || cs[0].CommentID != 55 || gh.created != 0 {
		t.Errorf("recorded = %+v, created %d", cs, gh.created)
	}
}

func TestOthersMarkerDoesNotCount(t *testing.T) {
	j, req := setup(t)
	gh := openPR()
	body, _, _ := comment.Body(testReport(), comment.DefaultHeader)
	gh.comments = []github.IssueComment{{ID: 9, Body: body, User: github.User{Login: "mallory"}}}
	if out, err := Review(context.Background(), gh, j, req); err != nil || out.Status != Posted {
		t.Errorf("Review = %+v, %v", out, err)
	}
}

func TestRefused(t *testing.T) {
	cases := map[string]func(*fakeGitHub, *Request){
		"failed run":   func(_ *fakeGitHub, r *Request) { r.Report.Status = event.RunFailed },
		"noop run":     func(_ *fakeGitHub, r *Request) { r.Report.Reviewer = "noop" },
		"merged":       func(g *fakeGitHub, _ *Request) { g.pr.Merged, g.pr.State = true, "closed" },
		"closed":       func(g *fakeGitHub, _ *Request) { g.pr.State = "closed" },
		"head moved":   func(g *fakeGitHub, _ *Request) { g.pr.Head.SHA = strings.Repeat("b", 40) },
		"merged force": func(g *fakeGitHub, r *Request) { g.pr.Merged, g.pr.State, r.Force = true, "closed", true },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			j, req := setup(t)
			gh := openPR()
			change(gh, &req)
			out, err := Review(context.Background(), gh, j, req)
			if err != nil || out.Status != Refused || out.Reason == "" || gh.created != 0 {
				t.Errorf("Review = %+v, %v, created %d", out, err, gh.created)
			}
		})
	}
	// --force posts a review of a head the pull request has moved past.
	j, req := setup(t)
	gh := openPR()
	gh.pr.Head.SHA, req.Force = strings.Repeat("b", 40), true
	if out, err := Review(context.Background(), gh, j, req); err != nil || out.Status != Posted {
		t.Errorf("forced stale head: %+v, %v", out, err)
	}
}

func TestDryRun(t *testing.T) {
	j, req := setup(t)
	gh := openPR()
	req.DryRun = true
	out, err := Review(context.Background(), gh, j, req)
	if err != nil || out.Status != WouldPost || gh.created != 0 || out.Body == "" || len(recorded(t, j)) != 0 {
		t.Errorf("dry run: %+v, %v, created %d", out, err, gh.created)
	}
}

func TestPostError(t *testing.T) {
	j, req := setup(t)
	gh := openPR()
	gh.failPost = fmt.Errorf("github: POST x: %w", &github.APIError{Status: http.StatusForbidden, Message: "no"})
	_, err := Review(context.Background(), gh, j, req)
	if err == nil || !Permanent(err) || len(recorded(t, j)) != 0 {
		t.Errorf("err = %v, permanent %v", err, Permanent(err))
	}
	if Permanent(errors.New("connection reset")) || Permanent(&github.RateLimitError{Wait: time.Minute}) {
		t.Error("a network error or a rate limit counted as permanent")
	}
}

// unattendedPR is a pull request the daemon may comment on: private, from
// the repository itself, by the token's account.
func unattendedPR() *fakeGitHub {
	gh := openPR()
	gh.pr.Base.Repo = &github.Repository{ID: 1, FullName: "acme/api", Private: true}
	gh.pr.Head.Repo = &github.Repository{ID: 1, FullName: "acme/api", Private: true}
	gh.pr.User = github.User{Login: "Me"}
	return gh
}

func TestUnattended(t *testing.T) {
	ctx := context.Background()
	j, req := setup(t)
	req.Unattended, req.Source = true, event.SourceEngine
	gh := unattendedPR()
	if out, err := Review(ctx, gh, j, req); err != nil || out.Status != Posted || gh.created != 1 {
		t.Fatalf("unattended post: %+v, %v", out, err)
	}
	// The comment is deleted on GitHub: the recorded one keeps the daemon from posting again.
	gh.comments = nil
	if out, err := Review(ctx, gh, j, req); err != nil || out.Status != AlreadyPosted || gh.created != 1 {
		t.Errorf("after the comment was deleted: %+v, %v, created %d", out, err, gh.created)
	}
	// By hand, the same head is posted again (the CLI goes by GitHub's comments).
	req.Unattended, req.Source = false, event.SourceCLI
	if out, err := Review(ctx, gh, j, req); err != nil || out.Status != Posted || gh.created != 2 {
		t.Errorf("by hand after the deletion: %+v, %v", out, err)
	}
}

func TestUnattendedRecordedByOtherSpelling(t *testing.T) {
	ctx := context.Background()
	j, req := setup(t)
	gh := unattendedPR()
	req.Report.Repo = "Acme/API" // as GitHub spells it; the CLI recorded "acme/api"
	if _, err := Review(ctx, gh, j, Request{Report: testReport(), Header: req.Header, StateDir: req.StateDir, Source: event.SourceCLI}); err != nil {
		t.Fatal(err)
	}
	req.Unattended = true
	if out, err := Review(ctx, gh, j, req); err != nil || out.Status != AlreadyPosted || gh.created != 1 {
		t.Errorf("unattended after a CLI post: %+v, %v, created %d", out, err, gh.created)
	}
}

func TestUnattendedRefused(t *testing.T) {
	cases := map[string]func(*fakeGitHub){
		"public":       func(g *fakeGitHub) { g.pr.Base.Repo.Private = false },
		"no base repo": func(g *fakeGitHub) { g.pr.Base.Repo = nil },
		"no repo ids": func(g *fakeGitHub) {
			g.pr.Base.Repo = &github.Repository{FullName: "acme/api", Private: true}
			g.pr.Head.Repo = &github.Repository{FullName: "mallory/api", Private: true}
		},
		"fork": func(g *fakeGitHub) {
			g.pr.Head.Repo = &github.Repository{ID: 2, FullName: "mallory/api", Private: true}
		},
		"deleted fork":     func(g *fakeGitHub) { g.pr.Head.Repo = nil },
		"another's author": func(g *fakeGitHub) { g.pr.User.Login = "colleague" },
		"head moved":       func(g *fakeGitHub) { g.pr.Head.SHA = strings.Repeat("b", 40) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			j, req := setup(t)
			req.Unattended = true
			gh := unattendedPR()
			change(gh)
			out, err := Review(context.Background(), gh, j, req)
			if err != nil || out.Status != Refused || out.Reason == "" || gh.created != 0 {
				t.Errorf("Review = %+v, %v, created %d", out, err, gh.created)
			}
		})
	}
	// Asked: a colleague's pull request is posted, and every other refusal stays.
	for name, change := range cases {
		t.Run("asked/"+name, func(t *testing.T) {
			j, req := setup(t)
			req.Unattended, req.Asked = true, true
			gh := unattendedPR()
			change(gh)
			out, err := Review(context.Background(), gh, j, req)
			if name == "another's author" {
				if err != nil || out.Status != Posted || gh.created != 1 {
					t.Errorf("asked, a colleague's: %+v, %v", out, err)
				}
				return
			}
			if err != nil || out.Status != Refused || out.Reason == "" || gh.created != 0 {
				t.Errorf("Review = %+v, %v, created %d", out, err, gh.created)
			}
		})
	}
	// By hand, a public repository and a colleague's pull request are posted.
	j, req := setup(t)
	gh := unattendedPR()
	gh.pr.Base.Repo.Private, gh.pr.User.Login = false, "colleague"
	if out, err := Review(context.Background(), gh, j, req); err != nil || out.Status != Posted {
		t.Errorf("by hand: %+v, %v", out, err)
	}
}

func TestUnattendedNeverForces(t *testing.T) {
	j, req := setup(t)
	req.Unattended, req.Force = true, true
	if _, err := Review(context.Background(), unattendedPR(), j, req); err == nil {
		t.Error("an unattended forced post was not refused")
	}
}

func TestUnattendedLockBusy(t *testing.T) {
	j, req := setup(t)
	unlock, err := lock(req.StateDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	req.Unattended = true
	gh := unattendedPR()
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := Review(context.Background(), gh, j, req)
		if err != nil || out.Status != Busy || gh.created != 0 {
			t.Errorf("with the lock held: %+v, %v", out, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an unattended post waited for the lock")
	}
}

func TestLoginGiven(t *testing.T) {
	j, req := setup(t)
	gh := openPR()
	gh.login = "" // Viewer would answer no account
	gh.comments = nil
	req.Login = "me"
	out, err := Review(context.Background(), gh, j, req)
	if err != nil || out.Status != Posted {
		t.Fatalf("Review = %+v, %v", out, err)
	}
	evs, _ := j.Read(context.Background(), journal.Query{Types: []event.Type{event.TypeCommentPosted}})
	if len(evs) != 1 || evs[0].Actor != "me" {
		t.Errorf("events = %+v", evs)
	}
}

// TestNeverNamesVidan: a review whose text names vidan is never posted, and
// the refusal is permanent (the daemon tells of it instead of retrying).
func TestNeverNamesVidan(t *testing.T) {
	j, req := setup(t)
	gh := openPR()
	req.Report.Summary = "Checked with the run's VIDAN_CONTEXT files."
	out, err := Review(context.Background(), gh, j, req)
	var fw *ForbiddenError
	if !errors.As(err, &fw) || !Permanent(err) || gh.created != 0 || out.Status != "" {
		t.Errorf("Review = %+v, %v, created %d; want a permanent refusal and no comment", out, err, gh.created)
	}
}
