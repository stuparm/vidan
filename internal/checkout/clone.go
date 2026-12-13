package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// CloneLockName is the file, in a clone's git directory, that vidan holds a
// lock on while it fetches into the clone or adds or removes one of its
// worktrees: a review and a pipeline's job take turns, also from two vidan
// processes with different state directories.
const CloneLockName = "vidan-clone.lock"

// cloneLockWait bounds the wait for the clone lock when ctx has no deadline.
const cloneLockWait = 2 * time.Minute

// ErrCloneBusy is returned when the clone lock is not free before the wait
// ends: try again later.
var ErrCloneBusy = errors.New("another vidan run is changing the clone's worktrees")

// LockClone takes the clone lock of the clone at dir, waiting until ctx ends
// (at most cloneLockWait when it has no deadline), and returns the function
// that releases it.
func LockClone(ctx context.Context, dir string) (unlock func(), err error) {
	common, err := GitCommonDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(common, CloneLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cloneLockWait)
		defer cancel()
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("locking the clone %s: %w", dir, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("%w (%s)", ErrCloneBusy, dir)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// RemoteHead returns the commit the branch points at in the repository f.URL,
// asked from the remote (git ls-remote): nothing is written in the clone at
// dir, neither a ref nor FETCH_HEAD.
func RemoteHead(ctx context.Context, dir string, f Fetcher, branch string) (string, error) {
	ref := "refs/heads/" + branch
	args := []string{"-c", "credential.helper=", "-c", "credential.helper=" + credentialHelper, "ls-remote", "--", f.URL, ref}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(GitEnv(), "VIDAN_GIT_TOKEN="+f.Token)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("asking %s for %s: %w: %s", f.URL, branch, err, strings.TrimSpace(stderr.String()))
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name == ref && shaRe.MatchString(sha) {
			return sha, nil
		}
	}
	return "", fmt.Errorf("%s has no branch %s", f.URL, branch)
}
