package job

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
)

type fakeGitHub struct {
	byHead      map[string][]github.PullHead
	open        []github.PullHead
	heads       map[string]string
	err, headEr error
}

func (g fakeGitHub) PullRequestsByHead(_ context.Context, _, branch string) ([]github.PullHead, error) {
	return g.byHead[branch], g.err
}
func (g fakeGitHub) OpenPullRequests(context.Context, string, int) ([]github.PullHead, error) {
	return g.open, g.err
}
func (g fakeGitHub) BranchHead(_ context.Context, _, branch string) (string, bool, error) {
	sha, ok := g.heads[branch]
	return sha, ok, g.headEr
}

func pr(n int, ref, state string) github.PullHead {
	p := github.PullHead{Number: n, Title: "fix", State: state, HTMLURL: "https://github.com/acme/api/pull/1"}
	p.Head.Ref = ref
	return p
}

func TestExistingPR(t *testing.T) {
	ctx := context.Background()
	pattern := regexp.MustCompile(`^api-down-\d\d-\d\d-\d\dh-\d\dm$`)
	own := fakeGitHub{byHead: map[string][]github.PullHead{"api-down-05-06-14h-12m": {pr(7, "api-down-05-06-14h-12m", "closed")}}}
	if p, err := ExistingPR(ctx, own, "acme/api", "api-down-05-06-14h-12m", pattern); err != nil || p == nil || p.Number != 7 {
		t.Errorf("own branch, closed: %+v, %v", p, err)
	}
	other := fakeGitHub{open: []github.PullHead{pr(3, "other-12-01-01h-01m", "open"), pr(9, "api-down-11-30-09h-00m", "open")}}
	if p, err := ExistingPR(ctx, other, "acme/api", "api-down-05-06-14h-12m", pattern); err != nil || p == nil || p.Number != 9 {
		t.Errorf("another firing's, open: %+v, %v", p, err)
	}
	if p, err := ExistingPR(ctx, fakeGitHub{}, "acme/api", "api-down-05-06-14h-12m", pattern); err != nil || p != nil {
		t.Errorf("none: %+v, %v", p, err)
	}
	if p, err := ExistingPR(ctx, fakeGitHub{err: errors.New("502")}, "acme/api", "x", pattern); err == nil || p != nil {
		t.Errorf("a failed read: %+v, %v", p, err)
	}
}

func TestPRTextAndCompareURL(t *testing.T) {
	f := config.Fix{PR: config.FixPR{Footer: "From [the alert]({alert}) and [its triage]({report}).", NotReviewed: "_Not reviewed._",
		OpenPoints: "_Open:_\n{points}", LinkHosts: []string{"github.com"}}}
	out := FixOutcome{Answer: &FixAnswer{CommitSubject: "fix(a): b", PRBody: "Fixes it, cc @alice.\n\n🤖 Generated with [X](https://x.example.com)"},
		NotReviewed: true, OpenPoints: "a.go:1: say why"}
	text := prText(f, out, "https://chat.example.com/p1", "https://chat.example.com/p2", nil)
	want := "Fixes it, cc `@alice`.\n\n_Not reviewed._\n\n_Open:_\na.go:1: say why\n\nFrom [the alert](https://chat.example.com/p1) and [its triage](https://chat.example.com/p2)."
	if text.Title != "fix(a): b" || text.Body != want {
		t.Errorf("text %+v", text)
	}
	u, err := url.Parse(CompareURL("acme/api", "master", "api-down-05-06-14h-12m", text))
	if err != nil || u.Path != "/acme/api/compare/master...api-down-05-06-14h-12m" || u.Query().Get("title") != "fix(a): b" ||
		u.Query().Get("body") != want || u.Query().Get("expand") != "1" {
		t.Errorf("compare %s, %v", u, err)
	}
	long := CompareURL("acme/api", "master", "b", PRText{Title: "t", Body: strings.Repeat("x", 5000)})
	if strings.Contains(long, "body=") {
		t.Error("a long body went into the link")
	}
}

// committedFix runs a reviewed fix with the fake CLI and returns what
// Publish starts from.
func committedFix(t *testing.T, step string, change func(p *config.Pipeline)) (*Runner, *Dir, Job, FixOutcome) {
	t.Helper()
	r, _, d, j := fixJob(t, fixCLI(t, step, fixAnswer("fix", "config", "fix(rules): raise the window"), reviewOK, "", ""))
	if change != nil {
		change(&j.Pipeline)
	}
	out, _, err := r.RunFix(context.Background(), j, d, fixInv, "o", 5)
	if err != nil || out.Status != FixCommitted {
		t.Fatalf("fix %+v, %v", out, err)
	}
	return r, d, j, out
}

const raise = "printf 'alert: ApiDown\\nfor: 10m\\n' > rules.yaml;"

func TestPublish(t *testing.T) {
	ctx := context.Background()
	branch := "api-down-05-06-14h-12m"

	// publish off: committed and kept, pr.md written, nothing pushed.
	r, d, j, out := committedFix(t, raise, nil)
	r.GitHub = fakeGitHub{headEr: errors.New("must not be asked")}
	if n, err := r.Publish(ctx, j, d, &out, branch, "https://chat.example.com/a", "https://chat.example.com/r", 7); err != nil || n != 7 || out.Status != FixWouldPublish {
		t.Fatalf("off: %+v, %d, %v", out, n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(d.Path, "pr.md")); !strings.HasPrefix(string(b), "# fix: raise the window\n\nBody.") {
		t.Errorf("pr.md %q", b)
	}

	// A sensitive path: held, not pushed.
	r, d, j, out = committedFix(t, "printf 'module x\\n' > go.mod; "+wrote("go.mod", "module x\\n"), func(p *config.Pipeline) { p.Fix.Publish = "on" })
	r.GitHub = fakeGitHub{headEr: errors.New("must not be asked")}
	if _, err := r.Publish(ctx, j, d, &out, branch, "", "", 7); err != nil || out.Status != FixHeld || !strings.Contains(out.Reason, "go.mod") {
		t.Errorf("held: %+v, %v", out, err)
	}

	// A forbidden word in the branch.
	r, d, j, out = committedFix(t, raise, func(p *config.Pipeline) { p.Fix.Publish = "on" })
	if _, err := r.Publish(ctx, j, d, &out, "vidan-fix", "", "", 7); err != nil || out.Status != FixFailed || !strings.Contains(out.Reason, "never writes") {
		t.Errorf("forbidden: %+v, %v", out, err)
	}

	// publish on: pushed to the origin, recorded.
	r, d, j, out = committedFix(t, raise, func(p *config.Pipeline) { p.Fix.Publish = "on" })
	r.GitHub = fakeGitHub{heads: map[string]string{}}
	n, err := r.Publish(ctx, j, d, &out, branch, "", "", 7)
	if err != nil || n != 8 || out.Status != FixPushed || !strings.HasSuffix(out.URL, "/compare/master..."+branch+"?expand=1") {
		t.Fatalf("pushed: %+v, %d, %v", out, n, err)
	}
	wt := d.Worktrees[0]
	if head := gitIn(t, wt.Fetch.URL, "rev-parse", "refs/heads/"+branch); head != out.Commits[0] {
		t.Errorf("origin %s = %s", branch, head)
	}
	evs := jobEvents(t, r.Journal)
	if last := evs[len(evs)-1]; last.Type != event.TypeFixPushed || last.Subject.Job != j.ID {
		t.Errorf("last event %s", last.Type)
	}

	// The branch at the fix's own head (a retry): pushed, recorded again.
	r.GitHub = fakeGitHub{heads: map[string]string{branch: out.Commits[0]}}
	out.Status = FixCommitted
	if _, err := r.Publish(ctx, j, d, &out, branch, "", "", 8); err != nil || out.Status != FixPushed {
		t.Errorf("retry: %+v, %v", out, err)
	}
	// Someone else's branch of that name: left alone.
	r.GitHub = fakeGitHub{heads: map[string]string{branch: strings.Repeat("e", 40)}}
	out.Status = FixCommitted
	if _, err := r.Publish(ctx, j, d, &out, branch, "", "", 9); err != nil || out.Status != FixSkipped || !strings.Contains(out.Reason, "exists already") {
		t.Errorf("taken: %+v, %v", out, err)
	}
	// A failed read of the branch: failed, nothing pushed.
	r.GitHub = fakeGitHub{headEr: errors.New("502")}
	out.Status = FixCommitted
	if _, err := r.Publish(ctx, j, d, &out, "another", "", "", 9); err != nil || out.Status != FixFailed {
		t.Errorf("read failed: %+v, %v", out, err)
	}

	// The branch at a head an earlier job of this group pushed: pushed.
	earlier := strings.Repeat("a", 40)
	for i, e := range []struct {
		typ     event.Type
		payload any
	}{
		{event.TypeJobQueued, event.JobQueued{N: 1, Pipeline: j.Pipeline.Name, Group: j.Group, Kind: event.JobTriage}},
		{event.TypeFixPushed, event.FixPushed{N: 2, Repo: "acme/api", Branch: branch, SHA: earlier}},
	} {
		ev, _ := Event(e.typ, "earlier-job", i+1, e.payload, inbox.Engine, now)
		if _, err := r.Journal.Append(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	r.GitHub = fakeGitHub{heads: map[string]string{branch: earlier}}
	out.Status = FixCommitted
	if n, err := r.Publish(ctx, j, d, &out, branch, "", "", 10); err != nil || out.Status != FixPushed || n != 10 {
		t.Errorf("earlier push: %+v, %d, %v", out, n, err)
	}
}
