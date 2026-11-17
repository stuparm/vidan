package oneshot

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/github"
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
