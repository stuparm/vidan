// Package job runs a pipeline's job: its directory and worktrees, the
// investigation and the delivery sessions, and the events that record them.
package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/session"
)

// Repo is a repository a job reads, at the head of its base branch.
type Repo struct {
	Name     string // "owner/name"
	LocalDir string // the local clone
	Base     string // the branch
	Token    string // for the fetch; empty for a public repository
	// URL is where the branch is asked for and fetched from; empty:
	// https://github.com/<Name>.git.
	URL string
}

// Worktree is a repository checked out for a job.
type Worktree struct {
	Repo, LocalDir, Path string
	Base, SHA            string
	// Git is the worktree's git as recorded right after it was added, before
	// any session ran in it; Fetch is where its base came from (a fix's
	// branch is pushed there).
	Git   checkout.WorktreeGit
	Fetch checkout.Fetcher
}

// Dir is a job's directory, <state>/runs/<job>, held by its lock from
// Prepare until Cleanup, with the job's worktrees as its direct children
// (wt-1, wt-2, ...): a review's Prepare removes only worktrees whose run
// directory's lock is free, so it never takes a live job's.
type Dir struct {
	ID        string
	Path      string
	Context   string // what the sessions read: the items, the message
	Tmp, Zdot string
	Worktrees []Worktree

	lock *session.Lock
}

// Prepare makes the job's directory under stateDir's runs/ and checks each
// repository out, detached, at the head of its base branch as the remote has
// it now (git ls-remote, then a fetch by SHA: no ref is written in the
// clone), under the clone's lock. On error nothing is left: no worktree, no
// directory, no lock.
func Prepare(ctx context.Context, stateDir, id string, repos []Repo) (*Dir, error) {
	runs := filepath.Join(stateDir, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	runs, err := filepath.EvalSymlinks(runs)
	if err != nil {
		return nil, err
	}
	if !session.PlainPath.MatchString(runs) {
		return nil, fmt.Errorf("the state directory %s has a character other than letters, digits and _@%%+=:,./-, which a session's tool rules cannot hold", runs)
	}
	name, path, lock, err := session.NewDir(runs, id)
	if err != nil {
		return nil, err
	}
	d := &Dir{ID: name, Path: path, Context: filepath.Join(path, "context"), Tmp: filepath.Join(path, "tmp"),
		Zdot: filepath.Join(path, "zdot"), lock: lock}
	ok := false
	defer func() {
		if !ok {
			_ = d.removeWorktrees(context.WithoutCancel(ctx))
			_ = os.RemoveAll(d.Path)
			d.lock.Release()
		}
	}()
	for _, dir := range []string{d.Context, d.Tmp, d.Zdot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	for i, r := range repos {
		wt := Worktree{Repo: r.Name, LocalDir: r.LocalDir, Path: filepath.Join(path, "wt-"+strconv.Itoa(i+1)), Base: r.Base}
		if err := d.add(ctx, r, &wt); err != nil {
			return nil, fmt.Errorf("checking %s out at %s: %w", r.Name, r.Base, err)
		}
	}
	ok = true
	return d, nil
}

// add checks one repository out under the clone lock.
func (d *Dir) add(ctx context.Context, r Repo, wt *Worktree) error {
	unlock, err := checkout.LockClone(ctx, r.LocalDir)
	if err != nil {
		return err
	}
	defer unlock()
	f := checkout.Fetcher{URL: r.URL, Token: r.Token}
	if f.URL == "" {
		f.URL = "https://github.com/" + r.Name + ".git"
	}
	if wt.SHA, err = checkout.RemoteHead(ctx, r.LocalDir, f, r.Base); err != nil {
		return err
	}
	if err := checkout.EnsureCommits(ctx, r.LocalDir, f, wt.SHA); err != nil {
		return err
	}
	if err := checkout.AddWorktree(ctx, r.LocalDir, wt.Path, wt.SHA, wt.SHA); err != nil {
		return err
	}
	d.Worktrees = append(d.Worktrees, *wt)
	g, err := checkout.OpenWorktreeGit(ctx, wt.Path)
	if err != nil {
		return err
	}
	d.Worktrees[len(d.Worktrees)-1].Git, d.Worktrees[len(d.Worktrees)-1].Fetch = g, f
	return nil
}

// Cleanup removes the job's worktrees and releases its lock; the directory,
// with what the sessions wrote, stays. It may be called more than once.
func (d *Dir) Cleanup(ctx context.Context) error {
	err := d.removeWorktrees(ctx)
	if err == nil {
		d.lock.Release()
	}
	return err
}

func (d *Dir) removeWorktrees(ctx context.Context) error {
	var errs []error
	for _, wt := range d.Worktrees {
		if _, err := os.Stat(wt.Path); err != nil {
			continue
		}
		unlock, err := checkout.LockClone(ctx, wt.LocalDir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, checkout.RemoveWorktree(ctx, wt.LocalDir, wt.Path))
		unlock()
	}
	return errors.Join(errs...)
}
