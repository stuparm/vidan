// Package checkout gets a pull request's code onto disk for a review, from a
// local clone of its repository.
package checkout

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// GitEnv is the environment of every git command vidan runs: the user's and
// the system's git configuration are not read (an insteadOf there would turn
// HTTPS into SSH, a helper there could prompt), and git never prompts. A
// repository's own .git/config still applies.
func GitEnv() []string {
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	for _, k := range []string{"HOME", "PATH", "USER", "LANG", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// git runs git with args in dir under GitEnv and returns its trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env, cmd.Stdout, cmd.Stderr = GitEnv(), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// remoteRe matches a GitHub remote URL in its SSH, scp-like and HTTPS forms.
var remoteRe = regexp.MustCompile(`^(?:https://github\.com/|ssh://git@github\.com/|git@github\.com:)([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+?)(?:\.git)?/?$`)

// RepoFromRemote returns "owner/name" from a GitHub remote URL.
func RepoFromRemote(url string) (string, bool) {
	m := remoteRe.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", false
	}
	return m[1] + "/" + m[2], true
}

// Origin checks that dir is the top of a git work tree and returns the
// GitHub repository its origin remote points at, as "owner/name".
func Origin(ctx context.Context, dir string) (string, error) {
	top, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not a git work tree: %w", dir, err)
	}
	if !samePath(top, dir) {
		return "", fmt.Errorf("%s is inside the work tree %s, not its top", dir, top)
	}
	url, err := git(ctx, dir, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", fmt.Errorf("%s has no origin remote: %w", dir, err)
	}
	repo, ok := RepoFromRemote(url)
	if !ok {
		return "", fmt.Errorf("%s: origin %q is not a GitHub repository URL", dir, url)
	}
	return repo, nil
}

// GitCommonDir returns the git directory that holds the history of the clone
// at dir, absolute, also when dir is a linked worktree.
func GitCommonDir(ctx context.Context, dir string) (string, error) {
	return git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// samePath reports whether two paths name the same directory.
func samePath(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}
