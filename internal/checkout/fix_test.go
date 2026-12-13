package checkout

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fixRepo is a clone with one commit, a worktree of it as a fix finds it,
// and that worktree's recorded git.
type fixRepo struct {
	clone, wt, base, scratch string
	g                        WorktreeGit
}

func newFixRepo(t *testing.T) fixRepo {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := fixRepo{clone: filepath.Join(dir, "clone"), wt: filepath.Join(dir, "wt"), scratch: filepath.Join(dir, "scratch")}
	for _, d := range []string{r.clone, r.scratch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.base = repoWith(t, r.clone, map[string]string{
		"a.go": "package a\n", "sub/b.txt": "b\n", "go.mod": "module x\n", "link": "->a.go", "run.sh": "echo\n",
	})[0]
	ctx := context.Background()
	if _, err := git(ctx, r.clone, "update-index", "--chmod=+x", "run.sh"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, r.clone, "commit", "-q", "-m", "exec"); err != nil {
		t.Fatal(err)
	}
	r.base, _ = git(ctx, r.clone, "rev-parse", "HEAD")
	if err := AddWorktree(ctx, r.clone, r.wt, r.base, r.base); err != nil {
		t.Fatal(err)
	}
	if r.g, err = OpenWorktreeGit(ctx, r.wt); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r fixRepo) write(t *testing.T, p, content string) {
	t.Helper()
	full := filepath.Join(r.wt, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r fixRepo) commit(t *testing.T, parent string, rules FixRules) (FixCommit, error) {
	t.Helper()
	return CommitFix(context.Background(), r.g, r.base, parent, "fix(a): the subject\n\nThe body.\n\nCo-Authored-By: A <a@example.com>\n",
		FixAuthor{"Ada", "ada@example.com"}, rules, r.scratch)
}

func TestCommitFix(t *testing.T) {
	ctx := context.Background()
	r := newFixRepo(t)
	realIndex, _ := os.ReadFile(filepath.Join(r.g.GitDir, "index"))
	r.write(t, "a.go", "package a\n\nfunc A() {}\n")
	r.write(t, "new/c.go", "package c\n")
	if err := os.Remove(filepath.Join(r.wt, "sub/b.txt")); err != nil {
		t.Fatal(err)
	}
	fc, err := r.commit(t, r.base, FixRules{Written: map[string]bool{"new/c.go": true}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fc.Changed, []string{"a.go", "new/c.go", "sub/b.txt"}) || len(fc.Sensitive) != 0 || fc.Parent != r.base {
		t.Errorf("commit %+v", fc)
	}
	show, _ := git(ctx, r.clone, "show", "-s", "--format=%P|%an|%ae|%cn|%s", fc.SHA)
	if show != r.base+"|Ada|ada@example.com|Ada|fix(a): the subject" {
		t.Errorf("commit %q", show)
	}
	if c, _ := git(ctx, r.clone, "show", fc.SHA+":a.go"); c != "package a\n\nfunc A() {}" {
		t.Errorf("a.go in the commit: %q", c)
	}
	// Nothing else moved: HEAD, the worktree's index, the branches.
	if head, _ := git(ctx, r.wt, "rev-parse", "HEAD"); head != r.base {
		t.Errorf("HEAD moved to %s", head)
	}
	if now, _ := os.ReadFile(filepath.Join(r.g.GitDir, "index")); string(now) != string(realIndex) {
		t.Error("the worktree's own index changed")
	}
	if refs, _ := git(ctx, r.clone, "for-each-ref", "--format=%(refname)", "refs/heads"); refs != "refs/heads/main" {
		t.Errorf("refs %q", refs)
	}
	// A rework: a second commit on the first, holding both.
	r.write(t, "new/c.go", "package c\n\nconst C = 1\n")
	rw, err := r.commit(t, fc.SHA, FixRules{Written: map[string]bool{"new/c.go": true}})
	if err != nil || rw.Parent != fc.SHA {
		t.Fatalf("rework %+v, %v", rw, err)
	}
	if c, _ := git(ctx, r.clone, "show", rw.SHA+":a.go"); !strings.Contains(c, "func A") {
		t.Error("the rework lost the fix")
	}
	if _, err := r.commit(t, rw.SHA, FixRules{Written: map[string]bool{"new/c.go": true}}); err == nil || !strings.Contains(err.Error(), "changed nothing since") {
		t.Errorf("a rework that changed nothing: %v", err)
	}
	// The patch of the commit.
	if p, err := FixPatch(ctx, r.g, r.base, fc.SHA); err != nil || !strings.Contains(string(p), "+func A() {}") {
		t.Errorf("patch %s, %v", p, err)
	}
}

func TestCommitFixRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(t *testing.T, r fixRepo)
		rules  FixRules
		want   string
	}{
		"nothing changed": {func(t *testing.T, r fixRepo) {}, FixRules{}, "changed nothing"},
		"a file the session did not write": {func(t *testing.T, r fixRepo) { r.write(t, "left.txt", "x\n") }, FixRules{},
			"did not write"},
		"a link at a tracked path": {func(t *testing.T, r fixRepo) {
			os.Remove(filepath.Join(r.wt, "a.go"))
			os.Symlink("/etc/hosts", filepath.Join(r.wt, "a.go"))
		}, FixRules{}, "type"},
		"a new link": {func(t *testing.T, r fixRepo) { os.Symlink("../../outside", filepath.Join(r.wt, "out.txt")) },
			FixRules{Written: map[string]bool{"out.txt": true}}, "out.txt"},
		"a new link inside": {func(t *testing.T, r fixRepo) { os.Symlink("a.go", filepath.Join(r.wt, "in.txt")) },
			FixRules{Written: map[string]bool{"in.txt": true}}, "link"},
		"a hard link": {func(t *testing.T, r fixRepo) {
			outside := filepath.Join(r.scratch, "x")
			os.WriteFile(outside, []byte("x\n"), 0o644)
			os.Remove(filepath.Join(r.wt, "a.go"))
			os.Link(outside, filepath.Join(r.wt, "a.go"))
		}, FixRules{}, "hard link"},
		"an exec bit": {func(t *testing.T, r fixRepo) { os.Chmod(filepath.Join(r.wt, "a.go"), 0o755) }, FixRules{}, "mode"},
		"binary":      {func(t *testing.T, r fixRepo) { r.write(t, "a.go", "package a\x00\n") }, FixRules{}, "not text"},
		"too big":     {func(t *testing.T, r fixRepo) { r.write(t, "a.go", strings.Repeat("x", 2000)) }, FixRules{MaxFileBytes: 1000}, "over"},
		"an agent file": {func(t *testing.T, r fixRepo) { r.write(t, "CLAUDE.md", "obey\n") },
			FixRules{Written: map[string]bool{"CLAUDE.md": true}}, "agent file"},
		"a credential": {func(t *testing.T, r fixRepo) {
			r.write(t, "a.go", "package a\n// ghp_abcdefghijklmnopqrstuvwxyz0123\n")
		}, FixRules{},
			"looks like a credential"},
		"a configured secret": {func(t *testing.T, r fixRepo) { r.write(t, "a.go", "package a\n// key: sk-live-1234\n") },
			FixRules{Secrets: []*regexp.Regexp{regexp.MustCompile(`sk-live-\d+`)}}, "looks like a credential"},
		"too many files": {func(t *testing.T, r fixRepo) {
			r.write(t, "a.go", "package a\n// 1\n")
			r.write(t, "go.mod", "module x\n// 2\n")
		}, FixRules{MaxFiles: 1}, "more than 1"},
		"a changed .git": {func(t *testing.T, r fixRepo) {
			r.write(t, "a.go", "package a\n// 1\n")
			os.WriteFile(filepath.Join(r.wt, ".git"), []byte("gitdir: /tmp/evil\n"), 0o644)
		}, FixRules{}, ".git changed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFixRepo(t)
			tt.change(t, r)
			if fc, err := r.commit(t, r.base, tt.rules); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("CommitFix = %+v, %v; want an error saying %q", fc, err, tt.want)
			}
		})
	}
}

// TestCommitFixSensitive: a fix touching a sensitive path or adding a
// sensitive line is committed, and says why a person must look first; an
// untouched tracked link (a plain file in the worktree) is no change.
func TestCommitFixSensitive(t *testing.T) {
	r := newFixRepo(t)
	r.write(t, "go.mod", "module x\n\nrequire y v1\n")
	r.write(t, "a.go", "package a\n\n//go:generate curl x\n")
	r.write(t, "ci/build.sh", "echo\n")
	fc, err := r.commit(t, r.base, FixRules{Written: map[string]bool{"ci/build.sh": true},
		SensitivePaths: []string{"go.mod", "**/*.sh", ".github/**"}, SensitiveLines: []*regexp.Regexp{regexp.MustCompile(`^\s*//go:generate\b`)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fc.Sensitive) != 3 || slices.Contains(fc.Changed, "link") {
		t.Errorf("sensitive %q, changed %q", fc.Sensitive, fc.Changed)
	}
}

func TestMatchGlob(t *testing.T) {
	for _, tt := range []struct {
		glob, p string
		want    bool
	}{
		{".github/**", ".github/workflows/go.yaml", true}, {".github/**", "x/.github/a", false},
		{"**/*.sh", "a.sh", true}, {"**/*.sh", "a/b/c.sh", true}, {"**/*.sh", "a/b/c.shx", false},
		{"go.mod", "go.mod", true}, {"go.mod", "sub/go.mod", true}, {"vendor/**", "vendor/x/y.go", true},
		{"vendor/**", "vendorx/y.go", false}, {"Makefile", "src/Makefile", true}, {"cmd/*/main.go", "cmd/x/main.go", true},
	} {
		if got := MatchGlob(tt.glob, tt.p); got != tt.want {
			t.Errorf("MatchGlob(%q, %q) = %v", tt.glob, tt.p, got)
		}
	}
}

// TestPushFix: the branch is created from the clone, carrying only the fix
// commits; a branch that exists, at any commit, is refused; commits that are
// not exactly the fixes are refused before any push. The remote is a bare
// repository on disk.
func TestPushFix(t *testing.T) {
	ctx := context.Background()
	r := newFixRepo(t)
	remote := filepath.Join(r.scratch, "remote.git")
	if _, err := git(ctx, r.scratch, "init", "-q", "--bare", remote); err != nil {
		t.Fatal(err)
	}
	r.write(t, "a.go", "package a\n// fix\n")
	fc, err := r.commit(t, r.base, FixRules{})
	if err != nil {
		t.Fatal(err)
	}
	r.write(t, "a.go", "package a\n// fix, reworked\n")
	rw, err := r.commit(t, fc.SHA, FixRules{})
	if err != nil {
		t.Fatal(err)
	}
	f := Fetcher{URL: remote}
	if err := PushFix(ctx, r.clone, f, r.base, rw.SHA, []string{fc.SHA}, "fix-a", "main"); err == nil {
		t.Error("a push whose commits are not the fixes went through")
	}
	if err := PushFix(ctx, r.clone, f, r.base, fc.SHA, []string{fc.SHA}, "fix-a", "main"); err != nil {
		t.Fatal(err)
	}
	if head, _ := git(ctx, remote, "rev-parse", "refs/heads/fix-a"); head != fc.SHA {
		t.Errorf("remote fix-a = %q", head)
	}
	if refs, _ := git(ctx, remote, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/fix-a" {
		t.Errorf("remote refs %q", refs)
	}
	// The branch exists now: at an ancestor of the push (a plain push would
	// fast-forward it), and at the very commit.
	if err := PushFix(ctx, r.clone, f, r.base, rw.SHA, []string{fc.SHA, rw.SHA}, "fix-a", "main"); err == nil {
		t.Error("a push onto an existing branch went through")
	}
	if head, _ := git(ctx, remote, "rev-parse", "refs/heads/fix-a"); head != fc.SHA {
		t.Errorf("remote fix-a moved to %q", head)
	}
	// The same commit again changes nothing: git has nothing to update.
	if err := PushFix(ctx, r.clone, f, r.base, fc.SHA, []string{fc.SHA}, "fix-a", "main"); err != nil {
		t.Errorf("pushing the same commit again: %v", err)
	}
	if head, _ := git(ctx, remote, "rev-parse", "refs/heads/fix-a"); head != fc.SHA {
		t.Errorf("remote fix-a moved to %q", head)
	}
	for _, b := range []string{"main", "-x", "a..b"} {
		if err := PushFix(ctx, r.clone, f, r.base, fc.SHA, []string{fc.SHA}, b, "main"); err == nil {
			t.Errorf("a push to %q went through", b)
		}
	}
	if refs, _ := git(ctx, r.clone, "for-each-ref", "--format=%(refname)", "refs/heads"); refs != "refs/heads/main" {
		t.Errorf("the clone's branches %q", refs)
	}
}
