package oneshot

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/job"
	"github.com/stuparm/vidan/internal/session"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(checkout.GitEnv(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newClone makes a local clone with a base commit on main and a feature
// branch one commit ahead, and returns its directory, base and head.
func newClone(t *testing.T) (clone, base, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	clone = t.TempDir()
	gitIn(t, clone, "init", "-q", "-b", "main")
	write := func(p, content string) {
		if err := os.WriteFile(filepath.Join(clone, p), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package a\n")
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-q", "-m", "base")
	base = gitIn(t, clone, "rev-parse", "HEAD")
	gitIn(t, clone, "checkout", "-q", "-b", "feature")
	write("a.go", "package a // feature\n")
	gitIn(t, clone, "commit", "-q", "-am", "feat: change a", "-m", "Because ABC-1.")
	head = gitIn(t, clone, "rev-parse", "HEAD")
	gitIn(t, clone, "checkout", "-q", "main")
	return clone, base, head
}

func TestPrepare(t *testing.T) {
	clone, base, head := newClone(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	state := t.TempDir()
	pr := github.PullRequest{Number: 42, Title: "feat: change a", Body: "body", State: "open", HTMLURL: "https://github.com/acme/api/pull/42",
		User: github.User{Login: "dev"}, Head: github.Branch{Ref: "abc-1-change-a", SHA: head}, Base: github.Branch{Ref: "main", SHA: base}}
	run, err := Prepare(context.Background(), Input{StateDir: state, Repo: "acme/api", PR: pr,
		Target: Target{Kind: KindOpen, At: now, AtFrom: AtNow}, LocalDir: clone, Version: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != "20261116T120000Z-acme-api-42-"+head[:10] || run.MergeBase != base {
		t.Errorf("run = %+v", run)
	}
	var got struct {
		HeadRefName string `json:"headRefName"`
		State       string `json:"state"`
		Commits     []struct {
			OID             string `json:"oid"`
			MessageHeadline string `json:"messageHeadline"`
			MessageBody     string `json:"messageBody"`
		} `json:"commits"`
	}
	b, err := os.ReadFile(filepath.Join(run.Context, "pr.json"))
	if err != nil || json.Unmarshal(b, &got) != nil {
		t.Fatalf("pr.json: %v %s", err, b)
	}
	if got.HeadRefName != "abc-1-change-a" || got.State != "OPEN" || len(got.Commits) != 1 || got.Commits[0].OID != head ||
		got.Commits[0].MessageHeadline != "feat: change a" || got.Commits[0].MessageBody != "Because ABC-1." {
		t.Errorf("pr.json = %+v", got)
	}
	if diff, _ := os.ReadFile(filepath.Join(run.Context, "pr.diff")); !strings.Contains(string(diff), "+package a // feature") {
		t.Errorf("pr.diff = %s", diff)
	}
	if b, _ := os.ReadFile(filepath.Join(run.Checkout, "a.go")); string(b) != "package a // feature\n" {
		t.Errorf("checkout a.go = %q", b)
	}
	if err := run.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(run.Checkout); err == nil {
		t.Error("the worktree is still there")
	}
	if _, err := os.Stat(filepath.Join(run.Context, "meta.json")); err != nil {
		t.Error("the context went with the worktree")
	}
}

// prepareIn prepares a run of head in state, as of now, on clone.
func prepareIn(t *testing.T, state, clone, base, head string, now time.Time) (Run, error) {
	t.Helper()
	pr := github.PullRequest{Number: 42, Title: "t", State: "open", HTMLURL: "https://github.com/acme/api/pull/42",
		User: github.User{Login: "dev"}, Head: github.Branch{Ref: "feature", SHA: head}, Base: github.Branch{Ref: "main", SHA: base}}
	return Prepare(context.Background(), Input{StateDir: state, Repo: "acme/api", PR: pr,
		Target: Target{Kind: KindOpen, At: now, AtFrom: AtNow}, LocalDir: clone, Version: "test", Now: now})
}

func TestPrepareLeavesLiveRunsAlone(t *testing.T) {
	clone, base, head := newClone(t)
	state := t.TempDir()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	a, err := prepareIn(t, state, clone, base, head, now)
	if err != nil {
		t.Fatal(err)
	}
	// A second run of the same head in the same second: its own directory,
	// and a's worktree survives its Prepare.
	b, err := prepareIn(t, state, clone, base, head, now)
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != a.ID+"-2" || b.Dir == a.Dir {
		t.Errorf("second run %s in %s; want %s-2", b.ID, b.Dir, a.ID)
	}
	if _, err := os.Stat(filepath.Join(a.Checkout, "a.go")); err != nil {
		t.Errorf("a live run's worktree was removed: %v", err)
	}
	// A run that died (its lock released, its worktree left) is cleaned up
	// by the next Prepare.
	b.lock.Release()
	c, err := prepareIn(t, state, clone, base, head, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Checkout); !os.IsNotExist(err) {
		t.Errorf("a dead run's worktree is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.Checkout, "a.go")); err != nil {
		t.Errorf("a live run's worktree was removed by the third Prepare: %v", err)
	}
	for _, r := range []Run{a, c} {
		if err := r.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := r.Cleanup(context.Background()); err != nil {
			t.Errorf("a second Cleanup: %v", err)
		}
	}
	if session.Live(a.Dir) || session.Live(c.Dir) {
		t.Error("a cleaned-up run still holds its lock")
	}
}

func TestPrepareConcurrently(t *testing.T) {
	clone, base, head := newClone(t)
	gitIn(t, clone, "checkout", "-q", "-b", "other", base)
	if err := os.WriteFile(filepath.Join(clone, "b.go"), []byte("package a // other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-q", "-m", "other")
	other := gitIn(t, clone, "rev-parse", "HEAD")
	gitIn(t, clone, "checkout", "-q", "main")

	state := t.TempDir()
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	heads := []string{head, head, head, other, other}
	runs := make([]Run, len(heads))
	errs := make([]error, len(heads))
	var wg sync.WaitGroup
	for i, h := range heads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runs[i], errs[i] = prepareIn(t, state, clone, base, h, now)
		}()
	}
	wg.Wait()
	ids := map[string]bool{}
	for i, r := range runs {
		if errs[i] != nil {
			t.Fatalf("Prepare %d: %v", i, errs[i])
		}
		ids[r.ID] = true
		want := "a.go"
		if heads[i] == other {
			want = "b.go"
		}
		if _, err := os.Stat(filepath.Join(r.Checkout, want)); err != nil {
			t.Errorf("run %s lacks %s: %v", r.ID, want, err)
		}
	}
	if len(ids) != len(heads) {
		t.Errorf("run IDs %v are not all different", ids)
	}
	listed := gitIn(t, clone, "worktree", "list", "--porcelain")
	for _, r := range runs {
		real, _ := filepath.EvalSymlinks(r.Checkout)
		if !strings.Contains(listed, real) {
			t.Errorf("git worktree list lacks %s", r.Checkout)
		}
	}
	for _, r := range runs {
		if err := r.Cleanup(context.Background()); err != nil {
			t.Error(err)
		}
	}
	if left := gitIn(t, clone, "worktree", "list"); strings.Count(left, "\n") != 0 {
		t.Errorf("worktrees left:\n%s", left)
	}
}

func TestPrepareFailureLeavesNothing(t *testing.T) {
	clone, base, _ := newClone(t)
	state := t.TempDir()
	missing := strings.Repeat("d", 40) // a head the clone lacks, from a remote that does not exist
	pr := github.PullRequest{Number: 42, State: "open", Head: github.Branch{Ref: "x", SHA: missing}, Base: github.Branch{Ref: "main", SHA: base}}
	_, err := Prepare(context.Background(), Input{StateDir: state, Repo: "acme/api", PR: pr, LocalDir: clone, Version: "test",
		Target: Target{Kind: KindOpen, At: time.Now(), AtFrom: AtNow}, Now: time.Now(),
		Fetcher: checkout.Fetcher{URL: "file://" + filepath.Join(t.TempDir(), "none.git")}})
	if err == nil {
		t.Fatal("Prepare of a head no one has succeeded")
	}
	if entries, _ := os.ReadDir(filepath.Join(state, "runs")); len(entries) != 0 {
		t.Errorf("a failed Prepare left %d run directories", len(entries))
	}
}

// TestPrepareLeavesALiveJob: a review's Prepare, sweeping the worktrees of
// dead runs, leaves a live pipeline job's worktree in the same runs/ alone
// (the sweep of dead runs' worktrees is tested with reviews).
func TestPrepareLeavesALiveJob(t *testing.T) {
	clone, base, head := newClone(t)
	state := t.TempDir()
	d, err := job.Prepare(context.Background(), state, "20261208T100000Z-core-g-abcdef",
		[]job.Repo{{Name: "acme/api", LocalDir: clone, Base: "main", URL: clone}})
	if err != nil {
		t.Fatal(err)
	}
	wt := d.Worktrees[0].Path
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	pr := github.PullRequest{Number: 42, Title: "feat", State: "open", HTMLURL: "https://github.com/acme/api/pull/42",
		User: github.User{Login: "dev"}, Head: github.Branch{Ref: "feature", SHA: head}, Base: github.Branch{Ref: "main", SHA: base}}
	in := Input{StateDir: state, Repo: "acme/api", PR: pr, Target: Target{Kind: KindOpen, At: now, AtFrom: AtNow},
		LocalDir: clone, Version: "test", Now: now}
	run, err := Prepare(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("the live job's worktree was removed: %v", err)
	}
	_ = run.Cleanup(context.Background())
	if err := d.Cleanup(context.Background()); err != nil {
		t.Error(err)
	}
}
