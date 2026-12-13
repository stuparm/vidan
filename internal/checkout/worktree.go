package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// shaRe matches a full commit SHA.
var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// agentFiles are the files and directories that tell a coding agent what to
// do. A review restores them from the merge base, at every depth, so that a
// pull request cannot change what the reviewer is told.
var (
	agentFileNames = map[string]bool{"claude.md": true, "agents.md": true, ".mcp.json": true}
	agentDirNames  = map[string]bool{".claude": true, ".cursor": true}
)

// IsAgentPath reports whether a repository path is one of the agent files:
// a file named CLAUDE.md, AGENTS.md or .mcp.json, or anything under a
// directory named .claude or .cursor, at any depth. Names are compared
// without regard to case: on a disk that folds case (macOS's, by default),
// claude.md is the file the agent opens as CLAUDE.md.
func IsAgentPath(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	if agentFileNames[parts[len(parts)-1]] {
		return true
	}
	for _, d := range parts[:len(parts)-1] {
		if agentDirNames[d] {
			return true
		}
	}
	return false
}

// Fetcher gets commits a local clone does not have. URL is the repository to
// fetch from (https://github.com/<owner>/<repo>.git); Token, when set, is
// handed to git by a credential helper through the environment, never on a
// command line or in a file.
type Fetcher struct {
	URL   string
	Token string
}

// EnsureCommits makes sure every sha is a commit in the clone at dir,
// fetching the missing ones by SHA from f.URL. It creates no ref and writes
// no FETCH_HEAD.
func EnsureCommits(ctx context.Context, dir string, f Fetcher, shas ...string) error {
	var missing []string
	for _, sha := range shas {
		if !shaRe.MatchString(sha) {
			return fmt.Errorf("%q is not a full commit SHA", sha)
		}
		if _, err := git(ctx, dir, "cat-file", "-e", sha+"^{commit}"); err != nil {
			missing = append(missing, sha)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	args := []string{"-c", "credential.helper=", "-c", "credential.helper=" + credentialHelper,
		"fetch", "--no-tags", "--no-write-fetch-head", "--quiet", f.URL}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, append(args, missing...)...)...)
	cmd.Env = append(GitEnv(), "VIDAN_GIT_TOKEN="+f.Token)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("fetching %s from %s: %w: %s", strings.Join(missing, " "), f.URL, err, strings.TrimSpace(stderr.String()))
	}
	for _, sha := range missing {
		if _, err := git(ctx, dir, "cat-file", "-e", sha+"^{commit}"); err != nil {
			return fmt.Errorf("%s is still missing after the fetch", sha)
		}
	}
	return nil
}

// credentialHelper answers git's credential request with the token in
// VIDAN_GIT_TOKEN, and nothing when it is empty.
const credentialHelper = `!f() { test "$1" = get && test -n "$VIDAN_GIT_TOKEN" && echo username=x-access-token && echo "password=$VIDAN_GIT_TOKEN"; }; f`

// MergeBase returns the merge base of a and b in the clone at dir.
func MergeBase(ctx context.Context, dir, a, b string) (string, error) {
	out, err := git(ctx, dir, "merge-base", a, b)
	if err != nil {
		return "", err
	}
	if !shaRe.MatchString(out) {
		return "", fmt.Errorf("git merge-base printed %q", out)
	}
	return out, nil
}

// noHooks are the options of every git command that writes a worktree: the
// clone's hooks never run, and symbolic links are checked out as plain files.
var noHooks = []string{"-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false"}

// AddWorktree checks sha out, detached, as a new worktree of the clone at dir
// in the directory at (which must not exist), and restores the agent files
// from base there.
func AddWorktree(ctx context.Context, dir, at, sha, base string) error {
	if _, err := os.Lstat(at); err == nil {
		return fmt.Errorf("%s already exists", at)
	}
	args := append(append([]string{}, noHooks...), "worktree", "add", "--detach", "--quiet", at, sha)
	if _, err := git(ctx, dir, args...); err != nil {
		return err
	}
	if err := restoreAgentFiles(ctx, at, sha, base); err != nil {
		_ = RemoveWorktree(ctx, dir, at)
		return fmt.Errorf("restoring agent files: %w", err)
	}
	return nil
}

// restoreAgentFiles makes the agent files of the worktree at wt (checked out
// at head) those of base: changed ones get base's content, added ones are
// deleted, deleted ones come back.
func restoreAgentFiles(ctx context.Context, wt, head, base string) error {
	paths := map[string]bool{}
	inBase := map[string]bool{}
	for _, rev := range []string{head, base} {
		out, err := git(ctx, wt, "ls-tree", "-r", "-z", "--name-only", rev)
		if err != nil {
			return err
		}
		for _, p := range strings.Split(out, "\x00") {
			if p != "" && IsAgentPath(p) {
				paths[p] = true
				if rev == base {
					inBase[p] = true
				}
			}
		}
	}
	for p := range paths {
		if err := safeRepoPath(p); err != nil {
			return err
		}
		local := filepath.Join(wt, filepath.FromSlash(p))
		if !inBase[p] {
			if err := os.RemoveAll(local); err != nil {
				return err
			}
			continue
		}
		content, err := gitBytes(ctx, wt, "cat-file", "blob", base+":"+p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return err
		}
		if fi, err := os.Lstat(local); err == nil && !fi.Mode().IsRegular() {
			if err := os.RemoveAll(local); err != nil {
				return err
			}
		}
		if err := os.WriteFile(local, content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// safeRepoPath rejects a tree path that would leave the worktree.
func safeRepoPath(p string) error {
	clean := path.Clean(p)
	if clean != p || path.IsAbs(p) || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("unsafe path %q in the tree", p)
	}
	return nil
}

// RemoveWorktree removes the worktree at `at` from the clone at dir.
func RemoveWorktree(ctx context.Context, dir, at string) error {
	_, err := git(ctx, dir, "worktree", "remove", "--force", at)
	return err
}

// WorktreesUnder lists the clone's worktrees under root (vidan's run
// directories) whose directory still exists, so that runs that died can be
// cleaned up. Which of them are live is the caller's to know; worktrees
// elsewhere are never listed.
func WorktreesUnder(ctx context.Context, dir, root string) ([]string, error) {
	out, err := git(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var stale []string
	for _, line := range strings.Split(out, "\n") {
		p, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		if strings.HasPrefix(real, rootReal+string(filepath.Separator)) {
			stale = append(stale, p)
		}
	}
	return stale, nil
}

// ErrDiffTooLarge is returned by Diff for a diff over its limit.
var ErrDiffTooLarge = errors.New("the diff is too large")

// Diff returns the diff from base to head, as git prints it with no
// external diff or text conversion, and fails when it is over limit bytes.
func Diff(ctx context.Context, dir, base, head string, limit int) ([]byte, error) {
	out, err := gitBytes(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames", base, head)
	if err != nil {
		return nil, err
	}
	if len(out) > limit {
		return nil, fmt.Errorf("%w: %d bytes, over the limit of %d", ErrDiffTooLarge, len(out), limit)
	}
	return out, nil
}

// Commit is one commit of a pull request, in the shape `gh pr view --json
// commits` prints.
type Commit struct {
	OID             string `json:"oid"`
	MessageHeadline string `json:"messageHeadline"`
	MessageBody     string `json:"messageBody"`
}

// Commits lists the commits in base..head, oldest first.
func Commits(ctx context.Context, dir, base, head string) ([]Commit, error) {
	out, err := git(ctx, dir, "log", "--reverse", "--format=%H%x1f%s%x1f%b%x1e", base+".."+head)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x1f", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected git log record %q", rec)
		}
		commits = append(commits, Commit{OID: f[0], MessageHeadline: f[1], MessageBody: strings.TrimSpace(f[2])})
	}
	return commits, nil
}

// gitBytes runs git like git, returning stdout as is.
func gitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env, cmd.Stdout, cmd.Stderr = GitEnv(), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// branchChars are the characters a fix branch's name may hold.
var branchChars = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

// ValidBranch checks a branch vidan creates: git's rules for a ref name
// (check-ref-format) within plain characters, and never base, main, master
// or HEAD.
func ValidBranch(name, base string) error {
	bad := func(why string) error { return fmt.Errorf("the branch name %q %s", name, why) }
	switch {
	case !branchChars.MatchString(name):
		return bad("may hold only A-Z, a-z, 0-9, '.', '_', '/' and '-'")
	case strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, "."):
		return bad("may not start with '-' or '/', or end with '/' or '.'")
	case strings.Contains(name, "..") || strings.Contains(name, "//") || strings.HasSuffix(name, ".lock"):
		return bad("may not hold '..' or '//', or end with .lock")
	case name == base || name == "main" || name == "master" || name == "HEAD":
		return bad("names a branch vidan never writes")
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return bad("has a part that starts with '.' or ends with .lock")
		}
	}
	return nil
}
