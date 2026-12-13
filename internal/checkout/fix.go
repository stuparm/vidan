package checkout

// A fix's commit and push. A fix session ran model-written code in the
// worktree (inside the sandbox), so nothing in the worktree is trusted:
// git runs with the git directory vidan recorded before the session; every
// changed file is read once, never through a link out of the worktree, into
// a private index; the commit is built from that index with commit-tree
// (HEAD, branches and the worktree's own index never change); the tree is
// checked before anything is pushed; and a push only ever creates a branch.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// WorktreeGit is a worktree's git as vidan recorded it right after adding
// the worktree, before any session ran in it.
type WorktreeGit struct {
	Worktree string // the worktree, resolved
	GitDir   string // its administrative directory, <common>/worktrees/<name>
	Common   string // the clone's git directory
	pointer  []byte // the worktree's .git file as git wrote it
}

// OpenWorktreeGit records the git of the worktree at wt. Call it before
// anything else runs in the worktree.
func OpenWorktreeGit(ctx context.Context, wt string) (WorktreeGit, error) {
	real, err := filepath.EvalSymlinks(wt)
	if err != nil {
		return WorktreeGit{}, err
	}
	b, err := readPointer(real)
	if err != nil {
		return WorktreeGit{}, err
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok || !filepath.IsAbs(dir) {
		return WorktreeGit{}, fmt.Errorf("%s/.git is not a worktree's pointer to its git directory", real)
	}
	gitDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return WorktreeGit{}, err
	}
	out, err := gitIn(ctx, real, nil, nil, "--git-dir="+gitDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return WorktreeGit{}, err
	}
	common, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		return WorktreeGit{}, err
	}
	if filepath.Dir(gitDir) != filepath.Join(common, "worktrees") {
		return WorktreeGit{}, fmt.Errorf("the git directory %s of %s is not one of its clone's worktrees", gitDir, real)
	}
	return WorktreeGit{Worktree: real, GitDir: gitDir, Common: common, pointer: b}, nil
}

func readPointer(wt string) ([]byte, error) {
	p := filepath.Join(wt, ".git")
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return nil, fmt.Errorf("%s is not a worktree's .git file", p)
	}
	return os.ReadFile(p)
}

// Verify checks that the worktree's .git file is still the one git wrote.
func (g WorktreeGit) Verify() error {
	b, err := readPointer(g.Worktree)
	if err != nil || !bytes.Equal(b, g.pointer) {
		return fmt.Errorf("the worktree's .git changed since it was added: nothing more is done with it")
	}
	return nil
}

// fixGitConfig keeps the clone's own configuration from running anything or
// changing what a command reads: no fsmonitor or hook, links as plain files,
// no external diff, paths taken literally.
var fixGitConfig = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false",
	"-c", "core.untrackedCache=false", "-c", "core.quotePath=false", "-c", "diff.external=", "--literal-pathspecs"}

// run runs git on the worktree with its recorded git directory, after
// checking the .git file. index, when set, replaces the worktree's index.
func (g WorktreeGit) run(ctx context.Context, index string, stdin []byte, env []string, args ...string) ([]byte, error) {
	if err := g.Verify(); err != nil {
		return nil, err
	}
	env = append(slices.Clone(env), "GIT_OPTIONAL_LOCKS=0")
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
	}
	full := append(append([]string{"--git-dir=" + g.GitDir, "--work-tree=" + g.Worktree}, fixGitConfig...), args...)
	return gitIn(ctx, g.Worktree, stdin, env, full...)
}

// gitIn runs git in dir under GitEnv plus env, with stdin, and returns its
// stdout as is.
func gitIn(ctx context.Context, dir string, stdin []byte, env []string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, append(GitEnv(), env...), &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", subcommand(args), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func subcommand(args []string) string {
	for i, a := range args {
		if a == "-c" {
			continue
		}
		if i > 0 && args[i-1] == "-c" || strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return "?"
}

// Changed lists what the worktree changed from HEAD: tracked files that
// differ, and untracked ones (ignored files aside). It writes nothing but a
// private index in scratch, removed after.
func (g WorktreeGit) Changed(ctx context.Context, scratch string) ([]string, error) {
	index := filepath.Join(scratch, "changed.index")
	b, err := os.ReadFile(filepath.Join(g.GitDir, "index"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(index, b, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(index)
	_, _ = g.run(ctx, index, nil, nil, "update-index", "-q", "--refresh")
	var out []string
	for _, args := range [][]string{{"diff-files", "-z", "--name-only"}, {"ls-files", "-z", "--others", "--exclude-standard"}} {
		b, err := g.run(ctx, index, nil, nil, args...)
		if err != nil {
			return nil, err
		}
		for _, p := range strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00") {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// FixRules are the checks of a fix's tree.
type FixRules struct {
	// Written are the repository paths the sessions wrote with their file
	// tools: the only new files a fix may add (anything else a command left
	// behind refuses the fix).
	Written map[string]bool
	// SensitivePaths (globs, ** spans directories; a glob without / matches
	// at any depth) and SensitiveLines (added lines) make a fix wait for a
	// person: it is committed, never pushed.
	SensitivePaths []string
	SensitiveLines []*regexp.Regexp
	// Secrets are what an added line may never hold, besides the built-in
	// credential shapes: such a fix is refused.
	Secrets []*regexp.Regexp
	// MaxFiles and MaxFileBytes bound the fix; 0: 50 files, 1 MiB a file.
	MaxFiles     int
	MaxFileBytes int64
}

// FixAuthor is a commit's author and committer.
type FixAuthor struct{ Name, Email string }

// FixCommit is a fix vidan committed.
type FixCommit struct {
	SHA, Parent, Tree string
	// Changed are the repository paths the fix changed from base, sorted.
	Changed []string
	// Sensitive say why a person must look before the fix is pushed; empty:
	// it may be pushed.
	Sensitive []string
}

// credentialShapes are added lines no fix may hold: tokens and keys in their
// well-known shapes.
var credentialShapes = []*regexp.Regexp{
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,})`),
	regexp.MustCompile(`\bxox[abprs]-[\w-]{10,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\bya29\.[\w-]{20,}`),
	regexp.MustCompile(`\beyJ[\w-]{10,}\.eyJ[\w-]{10,}\.[\w-]{10,}`),
}

// CommitFix commits what the worktree changed from base (the commit the
// worktree was added at) as a child of parent (base, or the fix a rework
// follows): every changed file is read once into a private index and the
// tree is checked first. An error means nothing was committed.
func CommitFix(ctx context.Context, g WorktreeGit, base, parent, message string, author FixAuthor, rules FixRules, scratch string) (FixCommit, error) {
	if !shaRe.MatchString(base) || !shaRe.MatchString(parent) {
		return FixCommit{}, fmt.Errorf("base %q and parent %q must be full commit SHAs", base, parent)
	}
	if rules.MaxFiles == 0 {
		rules.MaxFiles = 50
	}
	if rules.MaxFileBytes == 0 {
		rules.MaxFileBytes = 1 << 20
	}
	head, err := g.run(ctx, "", nil, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return FixCommit{}, err
	}
	if strings.TrimSpace(string(head)) != base {
		return FixCommit{}, fmt.Errorf("the worktree is at %s, not at the base %s", strings.TrimSpace(string(head)), base)
	}
	// A private copy of the worktree's index (which the session could not
	// write: it lives in the clone's git directory), refreshed.
	index := filepath.Join(scratch, "fix.index")
	b, err := os.ReadFile(filepath.Join(g.GitDir, "index"))
	if err != nil {
		return FixCommit{}, err
	}
	if err := os.WriteFile(index, b, 0o600); err != nil {
		return FixCommit{}, err
	}
	defer os.Remove(index)
	_, _ = g.run(ctx, index, nil, nil, "update-index", "-q", "--refresh")
	modes, err := indexModes(ctx, g, index)
	if err != nil {
		return FixCommit{}, err
	}
	changed, err := g.run(ctx, index, nil, nil, "diff-files", "-z", "--name-status")
	if err != nil {
		return FixCommit{}, err
	}
	untracked, err := g.run(ctx, index, nil, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return FixCommit{}, err
	}
	root, err := os.OpenRoot(g.Worktree)
	if err != nil {
		return FixCommit{}, err
	}
	defer root.Close()

	var info bytes.Buffer // update-index -z --index-info
	stage := func(p, mode string, exec bool) error {
		content, executable, err := readFixFile(root, p, rules.MaxFileBytes)
		if err != nil {
			return err
		}
		if executable != exec {
			return fmt.Errorf("%s: the fix changes the file's mode", p)
		}
		sha, err := g.run(ctx, "", content, nil, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return err
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", mode, strings.TrimSpace(string(sha)), p)
		return nil
	}
	fields := strings.Split(strings.TrimSuffix(string(changed), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, p := fields[i], fields[i+1]
		switch status {
		case "D":
			fmt.Fprintf(&info, "0 %s\t%s\x00", strings.Repeat("0", 40), p)
		case "M":
			mode := modes[p]
			if mode != "100644" && mode != "100755" {
				return FixCommit{}, fmt.Errorf("%s: the fix changes a %s entry, which is not a plain file", p, mode)
			}
			if err := stage(p, mode, mode == "100755"); err != nil {
				return FixCommit{}, err
			}
		default:
			return FixCommit{}, fmt.Errorf("%s: the fix changes the file's type (%s)", p, status)
		}
	}
	for _, p := range strings.Split(strings.TrimSuffix(string(untracked), "\x00"), "\x00") {
		if p == "" {
			continue
		}
		if !rules.Written[p] {
			return FixCommit{}, fmt.Errorf("%s: a new file the session did not write (a command left it)", p)
		}
		if err := stage(p, "100644", false); err != nil {
			return FixCommit{}, err
		}
	}
	if info.Len() == 0 {
		return FixCommit{}, fmt.Errorf("the fix changed nothing")
	}
	if _, err := g.run(ctx, index, info.Bytes(), nil, "update-index", "-z", "--index-info"); err != nil {
		return FixCommit{}, err
	}
	tree, err := g.run(ctx, index, nil, nil, "write-tree")
	if err != nil {
		return FixCommit{}, err
	}
	fc := FixCommit{Parent: parent, Tree: strings.TrimSpace(string(tree))}
	if err := checkFixTree(ctx, g, base, &fc, rules); err != nil {
		return FixCommit{}, err
	}
	parentTree, err := g.run(ctx, "", nil, nil, "rev-parse", "--verify", parent+"^{tree}")
	if err != nil {
		return FixCommit{}, err
	}
	if strings.TrimSpace(string(parentTree)) == fc.Tree {
		return FixCommit{}, fmt.Errorf("the fix changed nothing since %s", parent)
	}
	env := []string{"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + author.Name, "GIT_COMMITTER_EMAIL=" + author.Email}
	sha, err := g.run(ctx, "", []byte(message), env, "commit-tree", fc.Tree, "-p", parent, "-F", "-")
	if err != nil {
		return FixCommit{}, err
	}
	fc.SHA = strings.TrimSpace(string(sha))
	if !shaRe.MatchString(fc.SHA) {
		return FixCommit{}, fmt.Errorf("commit-tree answered %q", fc.SHA)
	}
	return fc, nil
}

// indexModes maps each path of the index to its mode.
func indexModes(ctx context.Context, g WorktreeGit, index string) (map[string]string, error) {
	out, err := g.run(ctx, index, nil, nil, "ls-files", "-z", "-s")
	if err != nil {
		return nil, err
	}
	modes := map[string]string{}
	for _, e := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(e, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 {
			modes[p] = f[0]
		}
	}
	return modes, nil
}

// readFixFile reads the file at the repository path p once, from the root
// (which never follows a link out of the worktree): a regular file with one
// name, not a link itself, at most max bytes and no NUL (text). It says
// whether the file is executable.
func readFixFile(root *os.Root, p string, max int64) ([]byte, bool, error) {
	f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", p, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	switch {
	case !st.Mode().IsRegular():
		return nil, false, fmt.Errorf("%s is not a regular file", p)
	case !ok || sys.Nlink != 1:
		return nil, false, fmt.Errorf("%s has more than one name (a hard link)", p)
	case st.Size() > max:
		return nil, false, fmt.Errorf("%s is over %d bytes", p, max)
	}
	if lst, err := root.Lstat(p); err != nil || lst.Mode()&os.ModeSymlink != 0 || !os.SameFile(st, lst) {
		return nil, false, fmt.Errorf("%s is, or became, a link", p)
	}
	content, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(content)) > max {
		return nil, false, fmt.Errorf("%s is over %d bytes", p, max)
	}
	if bytes.IndexByte(content, 0) >= 0 {
		return nil, false, fmt.Errorf("%s is not text", p)
	}
	return content, st.Mode().Perm()&0o111 != 0, nil
}

// checkFixTree checks the fix's tree against base: plain files only, no
// agent file or .git name, within the caps; no added line with a secret;
// and notes what makes it wait for a person.
func checkFixTree(ctx context.Context, g WorktreeGit, base string, fc *FixCommit, rules FixRules) error {
	raw, err := g.run(ctx, "", nil, nil, "diff-tree", "-r", "-z", "--no-renames", "--raw", base, fc.Tree)
	if err != nil {
		return err
	}
	parts := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		meta, p := strings.Fields(strings.TrimPrefix(parts[i], ":")), parts[i+1]
		if len(meta) < 5 {
			return fmt.Errorf("diff-tree: unreadable entry %q", parts[i])
		}
		oldMode, newMode := meta[0], meta[1]
		switch {
		case newMode == "000000", newMode == "100644", newMode == "100755" && oldMode == "100755":
		default:
			return fmt.Errorf("%s: the fix makes it a %s entry", p, newMode)
		}
		if IsAgentPath(p) {
			return fmt.Errorf("%s is an agent file, which a fix never changes", p)
		}
		for _, name := range strings.Split(p, "/") {
			if strings.EqualFold(name, ".git") {
				return fmt.Errorf("%s is inside .git", p)
			}
		}
		fc.Changed = append(fc.Changed, p)
		for _, glob := range rules.SensitivePaths {
			if MatchGlob(glob, p) {
				fc.Sensitive = append(fc.Sensitive, fmt.Sprintf("%s matches %s", p, glob))
			}
		}
	}
	if len(fc.Changed) > rules.MaxFiles {
		return fmt.Errorf("the fix changes %d files, more than %d", len(fc.Changed), rules.MaxFiles)
	}
	slices.Sort(fc.Changed)
	patch, err := g.run(ctx, "", nil, nil, "diff-tree", "-r", "-p", "-U0", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", base, fc.Tree)
	if err != nil {
		return err
	}
	file := ""
	for _, line := range strings.Split(string(patch), "\n") {
		if p, ok := strings.CutPrefix(line, "+++ b/"); ok {
			file = p
			continue
		}
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		added := line[1:]
		for _, re := range append(slices.Clone(credentialShapes), rules.Secrets...) {
			if re.MatchString(added) {
				return fmt.Errorf("%s: an added line looks like a credential", file)
			}
		}
		for _, re := range rules.SensitiveLines {
			if re.MatchString(added) {
				fc.Sensitive = append(fc.Sensitive, fmt.Sprintf("%s adds a line matching %s", file, re))
			}
		}
	}
	return nil
}

// MatchGlob matches a repository path against a glob: path.Match per path
// element, ** for any number of elements; a glob without / matches the
// path's last element at any depth.
func MatchGlob(glob, p string) bool {
	if !strings.Contains(glob, "/") {
		ok, _ := path.Match(glob, path.Base(p))
		return ok
	}
	return matchParts(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchParts(glob, p []string) bool {
	for len(glob) > 0 {
		if glob[0] == "**" {
			for i := 0; i <= len(p); i++ {
				if matchParts(glob[1:], p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 {
			return false
		}
		if ok, _ := path.Match(glob[0], p[0]); !ok {
			return false
		}
		glob, p = glob[1:], p[1:]
	}
	return len(p) == 0
}

// FixPatch is the diff from base to the worktree as it is (a fix that was not
// committed, kept for a person), or to commit when one is given.
func FixPatch(ctx context.Context, g WorktreeGit, base, commit string) ([]byte, error) {
	if commit != "" {
		return g.run(ctx, "", nil, nil, "diff-tree", "-r", "-p", "--binary", "--no-ext-diff", "--no-textconv", base, commit)
	}
	return g.run(ctx, "", nil, nil, "diff", "--binary", "--no-ext-diff", "--no-textconv", base)
}

// PushFix pushes sha as the new branch of f.URL from the clone at dir, under
// the clone lock: base..sha must be exactly fixes, oldest first; the push
// only creates the branch (an empty lease: one that exists at another
// commit, even an ancestor a plain push would fast-forward, is refused; at
// sha itself there is nothing to update, and the push succeeds); no hook
// runs, and no tag or submodule goes along.
func PushFix(ctx context.Context, dir string, f Fetcher, base, sha string, fixes []string, branch, baseBranch string) error {
	if err := ValidBranch(branch, baseBranch); err != nil {
		return err
	}
	for _, s := range append([]string{base, sha}, fixes...) {
		if !shaRe.MatchString(s) {
			return fmt.Errorf("%q is not a full commit SHA", s)
		}
	}
	unlock, err := LockClone(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	revs, err := git(ctx, dir, "rev-list", "--reverse", base+".."+sha)
	if err != nil {
		return err
	}
	if got := strings.Fields(revs); !slices.Equal(got, fixes) {
		return fmt.Errorf("%s..%s holds %v, not the fix commits %v", base, sha, got, fixes)
	}
	ref := "refs/heads/" + branch
	args := []string{"-C", dir, "-c", "credential.helper=", "-c", "credential.helper=" + credentialHelper, "-c", "core.hooksPath=/dev/null",
		"-c", "push.followTags=false", "-c", "push.recurseSubmodules=no", "-c", "push.gpgSign=false",
		"push", "--quiet", "--no-verify", "--force-with-lease=" + ref + ":", f.URL, sha + ":" + ref}
	if _, err := gitIn(ctx, dir, nil, []string{"VIDAN_GIT_TOKEN=" + f.Token}, args...); err != nil {
		return fmt.Errorf("pushing %s to %s: %w", branch, f.URL, err)
	}
	return nil
}
