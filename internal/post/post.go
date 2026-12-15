// Package post puts a recorded review on its pull request as a comment: the
// one thing vidan writes to GitHub. It does so when vidan reviews post asks,
// or, for a repository with review.post, when the daemon has reviewed a head
// (see Daemon).
//
// A head gets one comment. Before posting, Review looks for a comment of the
// token's own account whose last line is the marker of that head; it posts
// only when there is none. A lock in the state directory keeps two vidans on
// one machine from posting the same head at once (two machines are not
// covered). A comment found on GitHub with no event for it, after a crash or
// a request that timed out after GitHub took it, is recorded then.
package post

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/comment"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/outbound"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
)

// GitHub is what posting needs from GitHub.
type GitHub interface {
	PullRequest(ctx context.Context, repo string, number int) (github.PullRequest, error)
	Viewer(ctx context.Context) (github.Viewer, error)
	ListIssueComments(ctx context.Context, repo string, number int) ([]github.IssueComment, error)
	CreateIssueComment(ctx context.Context, repo string, number int, body string) (github.IssueComment, error)
}

// Request is one review to post.
type Request struct {
	Report   reviewer.Report // as reviews.Load returns it
	Header   string          // review.comment_header
	Force    bool            // post although the head has a comment or moved on
	DryRun   bool            // check and render, write nothing
	StateDir string          // where the lock is
	Source   event.Source    // cli for a command, engine for the daemon
	// Unattended is a post no person started: the daemon's. It also
	// refuses a public repository, a pull request from a fork or (unless
	// Asked) by another author, and a head whose comment is recorded (even
	// if it was deleted on GitHub); it never waits for the lock (Busy), and
	// never forces.
	Unattended bool
	// Asked says the review answers an ask for it (docs/asks.md): the
	// daemon posts it whoever wrote the pull request.
	Asked bool
	// Login is the token's account, when the caller knows it; otherwise
	// Review asks GitHub.
	Login string
}

// Status is what Review did.
type Status string

const (
	Posted        Status = "posted"
	AlreadyPosted Status = "already posted"
	Refused       Status = "refused"
	WouldPost     Status = "would post" // a dry run
	Busy          Status = "busy"       // unattended: another post holds the lock
)

// Outcome is what Review did and why.
type Outcome struct {
	Status    Status
	Reason    string // why it refused, or which comment the head already has
	URL       string // the comment's, when there is one
	Body      string // what is (or would be) posted
	Truncated bool
}

// Review posts req.Report on its pull request, unless it must not (Refused)
// or the head has a comment already (AlreadyPosted).
func Review(ctx context.Context, gh GitHub, j *journal.Journal, req Request) (Outcome, error) {
	r := req.Report
	if r.Reviewer != reviews.Reviewer || r.ReviewAt.IsZero() {
		return Outcome{Status: Refused, Reason: fmt.Sprintf("run %s is not a recorded review (reviewer %q)", r.RunID, r.Reviewer)}, nil
	}
	if r.Status != event.RunSucceeded {
		return Outcome{Status: Refused, Reason: fmt.Sprintf("run %s did not succeed (%s)", r.RunID, r.Status)}, nil
	}
	if req.Unattended && req.Force {
		return Outcome{}, errors.New("an unattended post never forces")
	}
	body, truncated, err := comment.Body(r, req.Header)
	if err != nil {
		return Outcome{}, err
	}
	if w, found := outbound.Forbidden(body); found {
		return Outcome{}, &ForbiddenError{Word: w}
	}
	out := Outcome{Body: body, Truncated: truncated}

	if !req.DryRun {
		unlock, err := lock(req.StateDir, !req.Unattended)
		if errors.Is(err, errLocked) {
			out.Status, out.Reason = Busy, "another vidan is posting"
			return out, nil
		}
		if err != nil {
			return Outcome{}, err
		}
		defer unlock()
	}
	if req.Unattended {
		// The journal first: a head whose comment was recorded is never
		// posted again by the daemon, even if the comment was deleted.
		recorded, err := commentRecorded(ctx, j, r.Repo, r.Number, r.HeadSHA)
		if err != nil {
			return Outcome{}, err
		}
		if recorded != "" {
			out.Status, out.URL, out.Reason = AlreadyPosted, recorded, "head "+r.HeadSHA[:10]+" has a recorded comment"
			return out, nil
		}
	}

	pr, err := gh.PullRequest(ctx, r.Repo, r.Number)
	if err != nil {
		return Outcome{}, fmt.Errorf("reading the pull request: %w", err)
	}
	switch {
	case pr.Merged:
		out.Status, out.Reason = Refused, "the pull request is merged"
		return out, nil
	case pr.State != "open":
		out.Status, out.Reason = Refused, "the pull request is closed"
		return out, nil
	case pr.Head.SHA != r.HeadSHA && !req.Force:
		out.Status, out.Reason = Refused, fmt.Sprintf("the review is of head %.10s and the pull request is at %.10s (--force posts it anyway)", r.HeadSHA, pr.Head.SHA)
		return out, nil
	}

	login := req.Login
	if login == "" {
		viewer, err := gh.Viewer(ctx)
		if err != nil {
			return Outcome{}, fmt.Errorf("reading the token's account: %w", err)
		}
		login = viewer.Login
	}
	if req.Unattended {
		if reason := unattendedRefusal(pr, login, req.Asked); reason != "" {
			out.Status, out.Reason = Refused, reason
			return out, nil
		}
	}
	comments, err := gh.ListIssueComments(ctx, r.Repo, r.Number)
	if err != nil {
		return Outcome{}, fmt.Errorf("reading the pull request's comments: %w", err)
	}
	if c, ok := ofHead(comments, login, r.HeadSHA); ok && !req.Force {
		out.Status, out.URL, out.Reason = AlreadyPosted, c.HTMLURL, "head "+r.HeadSHA[:10]+" has a comment already (--force posts another)"
		if !req.DryRun {
			if err := record(ctx, j, req, login, c, c.Body, isTruncated(c.Body), true); err != nil {
				return out, err
			}
		}
		return out, nil
	}
	if req.DryRun {
		out.Status = WouldPost
		return out, nil
	}

	c, err := gh.CreateIssueComment(ctx, r.Repo, r.Number, body)
	if err != nil {
		return Outcome{}, fmt.Errorf("posting the comment: %w", err)
	}
	out.Status, out.URL = Posted, c.HTMLURL
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now()
	}
	// The comment exists now: record it even if vidan is being stopped.
	return out, record(context.WithoutCancel(ctx), j, req, login, c, body, truncated, false)
}

// unattendedRefusal says why the daemon must not comment on pr, or "". A
// review that answers an ask is posted whoever wrote the pull request.
func unattendedRefusal(pr github.PullRequest, login string, asked bool) string {
	switch {
	case pr.Base.Repo == nil || pr.Base.Repo.ID == 0:
		return "GitHub did not say which repository the pull request is in"
	case !pr.Base.Repo.Private:
		return "the repository is public: the daemon posts only on private repositories (vidan reviews post posts by hand)"
	case pr.Head.Repo == nil || pr.Head.Repo.ID != pr.Base.Repo.ID:
		return "the pull request is from a fork: the daemon posts only on pull requests from the repository itself"
	case !asked && !strings.EqualFold(pr.User.Login, login):
		return fmt.Sprintf("the pull request is by %s: the daemon posts only on pull requests by %s", pr.User.Login, login)
	}
	return ""
}

// commentRecorded returns the URL of a comment recorded for a head of a pull
// request, by any run or command, or "". The repository matches without
// regard to case: runs record GitHub's spelling, commands the configuration's.
func commentRecorded(ctx context.Context, j *journal.Journal, repo string, pr int, head string) (string, error) {
	evs, err := j.Read(ctx, journal.Query{Types: []event.Type{event.TypeCommentPosted}})
	if err != nil {
		return "", err
	}
	for _, e := range evs {
		if e.Subject.PR != pr || !strings.EqualFold(e.Subject.Repo, repo) {
			continue
		}
		var c event.CommentPosted
		if err := json.Unmarshal(e.Data, &c); err != nil {
			return "", fmt.Errorf("comment.posted seq %d: %w", e.Seq, err)
		}
		if c.HeadSHA == head {
			return c.URL, nil
		}
	}
	return "", nil
}

// ofHead finds the comment of login whose marker names head.
func ofHead(comments []github.IssueComment, login, head string) (github.IssueComment, bool) {
	for _, c := range comments {
		if !strings.EqualFold(c.User.Login, login) {
			continue
		}
		if _, h, ok := comment.ParseMarker(c.Body); ok && h == head {
			return c, true
		}
	}
	return github.IssueComment{}, false
}

// record writes comment.posted for c, once per comment: a backfilled comment
// already recorded is left alone. body is what was posted, or for a
// backfilled comment its body as GitHub has it.
func record(ctx context.Context, j *journal.Journal, req Request, login string, c github.IssueComment, body string, truncated, backfilled bool) error {
	r := req.Report
	subject := event.Subject{Repo: r.Repo, PR: r.Number, RunID: r.RunID}
	key := event.DerivedKey(event.TypeCommentPosted, subject, strconv.FormatInt(c.ID, 10))
	if backfilled {
		has, err := j.Has(ctx, key)
		if err != nil || has {
			return err
		}
	}
	sum := sha256.Sum256([]byte(body))
	data, err := json.Marshal(event.CommentPosted{
		HeadSHA: r.HeadSHA, CommentID: c.ID, URL: c.HTMLURL, PostedAt: c.CreatedAt.UTC(),
		BodySHA256: hex.EncodeToString(sum[:]), Truncated: truncated, Forced: req.Force && !backfilled, Backfilled: backfilled,
	})
	if err != nil {
		return err
	}
	at := time.Now().UTC()
	if backfilled {
		at = c.CreatedAt.UTC()
	}
	ev := event.Event{
		DedupKey: key, Type: event.TypeCommentPosted, SchemaVersion: event.SchemaVersion(event.TypeCommentPosted),
		OccurredAt: at, Subject: subject, Source: req.Source, Actor: login, Agent: event.AgentVidan, Data: data,
	}
	if _, err := j.Write(ctx, journal.Batch{Events: []event.Event{ev}}); err != nil {
		return fmt.Errorf("recording the comment %s: %w", c.HTMLURL, err)
	}
	return nil
}

// isTruncated reports whether a body ends with the cut notice.
func isTruncated(body string) bool {
	return strings.Contains(body, "did not fit in a comment._")
}

// Comments returns the comments recorded for a run, oldest first.
func Comments(ctx context.Context, j *journal.Journal, repo string, pr int, runID string) ([]event.CommentPosted, error) {
	evs, err := j.Read(ctx, journal.Query{Repo: repo, PR: pr, Types: []event.Type{event.TypeCommentPosted}})
	if err != nil {
		return nil, err
	}
	var out []event.CommentPosted
	for _, e := range evs {
		if e.Subject.RunID != runID {
			continue
		}
		var c event.CommentPosted
		if err := json.Unmarshal(e.Data, &c); err != nil {
			return nil, fmt.Errorf("comment.posted seq %d: %w", e.Seq, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// Permanent reports whether a posting error will not go away by itself: the
// token may not comment there, the pull request is gone, or GitHub refused
// the body. A rate limit or a network error is not permanent.
func Permanent(err error) bool {
	if _, ok := github.RateLimitWait(err); ok {
		return false
	}
	var fw *ForbiddenError
	if errors.As(err, &fw) {
		return true
	}
	var api *github.APIError
	if errors.As(err, &api) {
		switch api.Status {
		case http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
			return true
		}
	}
	return false
}

// ForbiddenError is the refusal of a comment that would name vidan
// (package outbound). It is permanent: the same review would name it again.
type ForbiddenError struct{ Word string }

func (e *ForbiddenError) Error() string {
	return fmt.Sprintf("the comment holds %q, which vidan never writes", e.Word)
}

// errLocked is lock's answer when it must not wait and the lock is held.
var errLocked = errors.New("the posting lock is held")

// lock takes the posting lock of the state directory. With wait, it waits for
// another vidan's post to finish; without, it returns errLocked at once, so
// that a stopped command cannot stop the daemon.
func lock(stateDir string, wait bool) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, "post.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}
