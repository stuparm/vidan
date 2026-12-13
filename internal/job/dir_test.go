package job

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/checkout"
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

// origin makes a repository with a master branch, and a clone of it that is
// one commit behind.
func origin(t *testing.T) (originDir, clone, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	originDir = t.TempDir()
	gitIn(t, originDir, "init", "-q", "-b", "master")
	if err := os.WriteFile(filepath.Join(originDir, "rules.yaml"), []byte("alert: ApiDown\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, originDir, "add", "-A")
	gitIn(t, originDir, "commit", "-q", "-m", "one")
	clone = filepath.Join(t.TempDir(), "clone")
	gitIn(t, originDir, "clone", "-q", originDir, clone)
	if err := os.WriteFile(filepath.Join(originDir, "rules.yaml"), []byte("alert: ApiDown\nfor: 5m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, originDir, "commit", "-q", "-am", "two")
	return originDir, clone, gitIn(t, originDir, "rev-parse", "HEAD")
}

// TestPrepare: the job's worktree is at the remote's branch head, fetched by
// SHA into a clone that lacked it, with no ref or FETCH_HEAD written; the
// directory's lock is held until Cleanup, which removes the worktree.
func TestPrepare(t *testing.T) {
	originDir, clone, head := origin(t)
	refs := gitIn(t, clone, "for-each-ref")
	d, err := Prepare(context.Background(), t.TempDir(), "20261208T100000Z-core-g-abcdef", []Repo{
		{Name: "acme/api", LocalDir: clone, Base: "master", URL: originDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	wt := d.Worktrees[0]
	if wt.SHA != head || wt.Path != filepath.Join(d.Path, "wt-1") || gitIn(t, wt.Path, "rev-parse", "HEAD") != head {
		t.Errorf("worktree %+v, want %s", wt, head)
	}
	if b, err := os.ReadFile(filepath.Join(wt.Path, "rules.yaml")); err != nil || !strings.Contains(string(b), "for: 5m") {
		t.Errorf("rules.yaml %q, %v", b, err)
	}
	if got := gitIn(t, clone, "for-each-ref"); got != refs {
		t.Errorf("refs changed:\n%s\nwas\n%s", got, refs)
	}
	if _, err := os.Stat(filepath.Join(clone, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Errorf("FETCH_HEAD written: %v", err)
	}
	if !session.Live(d.Path) {
		t.Error("the job's directory is not live")
	}
	if err := d.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) || session.Live(d.Path) {
		t.Errorf("after Cleanup: worktree %v, live %v", err, session.Live(d.Path))
	}
	if err := d.Cleanup(context.Background()); err != nil {
		t.Errorf("a second Cleanup: %v", err)
	}
}

// TestPrepareFails: a branch the remote lacks leaves nothing.
func TestPrepareFails(t *testing.T) {
	originDir, clone, _ := origin(t)
	state := t.TempDir()
	_, err := Prepare(context.Background(), state, "j", []Repo{{Name: "acme/api", LocalDir: clone, Base: "nope", URL: originDir}})
	if err == nil || !strings.Contains(err.Error(), "has no branch nope") {
		t.Fatalf("err %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(state, "runs")); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

// TestCloneLock: one holder at a time; a waiter gives up when ctx ends.
func TestCloneLock(t *testing.T) {
	_, clone, _ := origin(t)
	unlock, err := checkout.LockClone(context.Background(), clone)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300e6)
	defer cancel()
	if _, err := checkout.LockClone(ctx, clone); err == nil || !strings.Contains(err.Error(), "changing the clone's worktrees") {
		t.Errorf("second holder: %v", err)
	}
	unlock()
	unlock2, err := checkout.LockClone(context.Background(), clone)
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}
