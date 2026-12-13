package oneshot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// DiffLimit is the largest diff a review takes (D19): a bigger pull request
// is refused rather than reviewed in part.
const DiffLimit = 4 << 20

// Run is a prepared review: its directory, the pull request's code checked
// out, and the context snapshot the reviewer reads. A run holds a lock on
// its directory from Prepare until Cleanup, so that another run's Prepare
// never removes its worktree.
type Run struct {
	ID  string
	Dir string
	// Context holds pr.json, pr.diff and meta.json.
	Context string
	// Checkout is the worktree of the local clone at the pull request's head.
	Checkout string
	// Tmp is the reviewer's temporary directory.
	Tmp string
	// Skills is the copy of the set's skills the reviewer reads and runs;
	// empty without a set.
	Skills string
	// Zdot is an empty directory the reviewer's shell reads its zsh
	// configuration from, so that none of the user's applies.
	Zdot      string
	MergeBase string
	LocalDir  string
	// GitDir is the local clone's git directory, which holds the history.
	GitDir string

	lock *session.Lock
}

// Input is what Prepare needs.
type Input struct {
	StateDir string
	Repo     string // as configured, "owner/name"
	PR       github.PullRequest
	Target   Target
	LocalDir string
	Fetcher  checkout.Fetcher
	Version  string // vidan's
	Now      time.Time
	// ID names the run; RunID's when empty. If a directory of that name
	// exists, the run's ID gets a suffix.
	ID string
	// Set is copied into the run, when it has skills.
	Set skillset.Set
}

// RunID names a run: when it was prepared, the repository, the number and
// the head, so that a directory listing reads in time order.
func RunID(now time.Time, repo string, number int, head string) string {
	if len(head) > 10 {
		head = head[:10]
	}
	return fmt.Sprintf("%s-%s-%d-%s", now.UTC().Format("20060102T150405Z"), strings.ReplaceAll(repo, "/", "-"), number, head)
}

// Prepare makes the run's directory under the state dir, checks the pull
// request's head out as a worktree of the local clone (fetching the head and
// base commits if the clone lacks them), and writes the context snapshot.
// Worktrees of earlier runs that died are removed first; a live run's, in
// this process or another, is left alone. On error neither a worktree nor
// the run's directory is left, and the run's lock is released; fetched
// commits stay in the clone's object store.
func Prepare(ctx context.Context, in Input) (Run, error) {
	runs := filepath.Join(in.StateDir, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return Run{}, err
	}
	runs, err := filepath.EvalSymlinks(runs)
	if err != nil {
		return Run{}, err
	}
	if !session.PlainPath.MatchString(runs) {
		return Run{}, fmt.Errorf("the state directory %s has a character other than letters, digits and _@%%+=:,./-, which a review's tool rules cannot hold", runs)
	}
	id := in.ID
	if id == "" {
		id = RunID(in.Now, in.Repo, in.PR.Number, in.PR.Head.SHA)
	}
	r, err := newRun(runs, id, in.LocalDir)
	if err != nil {
		return Run{}, err
	}
	prepared := false
	defer func() {
		if !prepared { // nothing of a run that never ran is kept
			_ = os.RemoveAll(r.Dir)
			r.lock.Release()
		}
	}()

	// The clone lock: a pipeline's job, in this process or another, adds
	// and removes worktrees of the same clone.
	unlock, err := checkout.LockClone(ctx, in.LocalDir)
	if err != nil {
		return Run{}, err
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	wts, err := checkout.WorktreesUnder(ctx, in.LocalDir, runs)
	if err != nil {
		return Run{}, err
	}
	for _, wt := range wts {
		if session.Live(filepath.Dir(wt)) {
			continue
		}
		if err := checkout.RemoveWorktree(ctx, in.LocalDir, wt); err != nil {
			return Run{}, fmt.Errorf("removing the worktree of an earlier run: %w", err)
		}
	}
	for _, d := range []string{r.Context, r.Tmp, r.Zdot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return Run{}, err
		}
	}
	if len(in.Set.Skills) > 0 {
		r.Skills = filepath.Join(r.Dir, "skills")
		if err := session.CopySkills(in.Set, r.Skills); err != nil {
			return Run{}, err
		}
	}
	if r.GitDir, err = checkout.GitCommonDir(ctx, in.LocalDir); err != nil {
		return Run{}, err
	}

	head, base := in.PR.Head.SHA, in.PR.Base.SHA
	if err := checkout.EnsureCommits(ctx, in.LocalDir, in.Fetcher, head, base); err != nil {
		return Run{}, err
	}
	if r.MergeBase, err = checkout.MergeBase(ctx, in.LocalDir, base, head); err != nil {
		return Run{}, err
	}
	diff, err := checkout.Diff(ctx, in.LocalDir, r.MergeBase, head, DiffLimit)
	if err != nil {
		return Run{}, err
	}
	commits, err := checkout.Commits(ctx, in.LocalDir, r.MergeBase, head)
	if err != nil {
		return Run{}, err
	}
	if err := checkout.AddWorktree(ctx, in.LocalDir, r.Checkout, head, r.MergeBase); err != nil {
		return Run{}, err
	}
	unlock()
	locked = false
	if err := writeContext(r, in, diff, commits); err != nil {
		_ = r.removeWorktree(context.WithoutCancel(ctx))
		return Run{}, err
	}
	prepared = true
	return r, nil
}

// Cleanup removes the run's worktree from the local clone and releases the
// run's lock. The run's directory, with its context snapshot, stays. It may
// be called more than once.
func (r Run) Cleanup(ctx context.Context) error {
	err := r.removeWorktree(ctx)
	if err == nil {
		r.lock.Release()
	}
	return err
}

func (r Run) removeWorktree(ctx context.Context) error {
	if _, err := os.Stat(r.Checkout); err != nil {
		return nil
	}
	unlock, err := checkout.LockClone(ctx, r.LocalDir)
	if err != nil {
		return err
	}
	defer unlock()
	return checkout.RemoveWorktree(ctx, r.LocalDir, r.Checkout)
}

// prContext is pr.json: the pull request in the shape `gh pr view --json`
// prints, which the skills' scripts read.
type prContext struct {
	Number      int               `json:"number"`
	URL         string            `json:"url"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	Author      ghUser            `json:"author"`
	State       string            `json:"state"`
	IsDraft     bool              `json:"isDraft"`
	HeadRefName string            `json:"headRefName"`
	HeadRefOid  string            `json:"headRefOid"`
	BaseRefName string            `json:"baseRefName"`
	BaseRefOid  string            `json:"baseRefOid"`
	CreatedAt   time.Time         `json:"createdAt"`
	MergedAt    *time.Time        `json:"mergedAt"`
	Commits     []checkout.Commit `json:"commits"`
}

type ghUser struct {
	Login string `json:"login"`
}

// meta is meta.json: what the run reviews and how it was prepared.
type meta struct {
	RunID        string    `json:"run_id"`
	Repo         string    `json:"repo"`
	Number       int       `json:"number"`
	Kind         string    `json:"kind"`
	HeadSHA      string    `json:"head_sha"`
	BaseRef      string    `json:"base_ref"`
	BaseSHA      string    `json:"base_sha"`
	MergeBase    string    `json:"merge_base"`
	ReviewAt     time.Time `json:"review_at"`
	ReviewAtFrom string    `json:"review_at_from"`
	PreparedAt   time.Time `json:"prepared_at"`
	DiffBytes    int       `json:"diff_bytes"`
	Commits      int       `json:"commits"`
	LocalDir     string    `json:"local_dir"`
	Vidan        string    `json:"vidan"`
}

func writeContext(r Run, in Input, diff []byte, commits []checkout.Commit) error {
	pr := in.PR
	state := strings.ToUpper(pr.State)
	if pr.Merged {
		state = "MERGED"
	}
	if commits == nil {
		commits = []checkout.Commit{}
	}
	files := map[string]any{
		"pr.json": prContext{
			Number: pr.Number, URL: pr.HTMLURL, Title: pr.Title, Body: pr.Body, Author: ghUser{pr.User.Login},
			State: state, IsDraft: pr.Draft, HeadRefName: pr.Head.Ref, HeadRefOid: pr.Head.SHA,
			BaseRefName: pr.Base.Ref, BaseRefOid: pr.Base.SHA, CreatedAt: pr.CreatedAt, MergedAt: pr.MergedAt,
			Commits: commits,
		},
		"meta.json": meta{
			RunID: r.ID, Repo: in.Repo, Number: pr.Number, Kind: in.Target.Kind, HeadSHA: pr.Head.SHA,
			BaseRef: pr.Base.Ref, BaseSHA: pr.Base.SHA, MergeBase: r.MergeBase, ReviewAt: in.Target.At.UTC(),
			ReviewAtFrom: in.Target.AtFrom, PreparedAt: in.Now.UTC(), DiffBytes: len(diff), Commits: len(commits),
			LocalDir: in.LocalDir, Vidan: in.Version,
		},
	}
	for name, v := range files {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(r.Context, name), append(b, '\n'), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(r.Context, "pr.diff"), diff, 0o600)
}
