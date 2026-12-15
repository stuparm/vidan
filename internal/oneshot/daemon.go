package oneshot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/scheduler"
	"github.com/stuparm/vidan/internal/skillset"
)

// PrepareTimeout bounds preparing a run in the daemon, so that a stalled git
// fetch cannot hold discovery and tracking.
const PrepareTimeout = 5 * time.Minute

// Daemon is the reviewer vidan run uses: a review of a waiting head as vidan
// review does it, prepared, run and recorded through the scheduler.
type Daemon struct {
	Config   config.Config // with review.claude
	GitHub   *github.Client
	Token    string
	StateDir string
	Version  string                  // vidan's
	Sets     map[string]skillset.Set // by configured repository name, checked at start
	Guard    string                  // the vidan binary, for the guard hook
}

// prepared is a run the daemon prepared and has not cleaned up yet.
type prepared struct {
	run Run
	in  ReviewInput
}

// Name implements scheduler.Reviewer.
func (d *Daemon) Name() string { return reviews.Reviewer }

// Prepare implements scheduler.Reviewer. Only a diff over the limit makes a
// head unreviewable; everything else that fails is tried again later.
func (d *Daemon) Prepare(ctx context.Context, job scheduler.Job) scheduler.Prepared {
	notNow := func(err error) scheduler.Prepared { return scheduler.Prepared{Status: scheduler.NotNow, Err: err} }
	ctx, cancel := context.WithTimeout(ctx, PrepareTimeout)
	defer cancel()

	name, r, err := FindRepo(d.Config, job.Repo)
	if err != nil {
		return notNow(err)
	}
	set, ok := d.Sets[name]
	if !ok {
		return notNow(fmt.Errorf("no skill set was checked for %s", name))
	}
	cl := *d.Config.Review.Claude
	cli := CheckCLI(ctx, cl)
	if len(cli.Problems) > 0 {
		return scheduler.Prepared{Status: scheduler.NotNow, Blocked: true, Err: errors.New(cli.Problems[0])}
	}
	pr, err := d.GitHub.PullRequest(ctx, name, job.PR)
	switch {
	case err != nil:
		return notNow(fmt.Errorf("reading the pull request: %w", err))
	case pr.State != "open":
		return notNow(fmt.Errorf("the pull request is %s", pr.State))
	case pr.Draft && !job.Asked:
		return notNow(errors.New("the pull request is a draft"))
	case pr.Head.SHA != job.Head:
		return notNow(fmt.Errorf("the head moved to %s", pr.Head.SHA))
	}
	target, err := Decide(pr, false, job.StartedAt, time.Time{})
	if err != nil {
		return notNow(err)
	}
	run, err := Prepare(ctx, Input{
		StateDir: d.StateDir, Repo: name, PR: pr, Target: target, LocalDir: r.LocalDir,
		Fetcher: checkout.Fetcher{URL: "https://github.com/" + name + ".git", Token: d.Token},
		Version: d.Version, Now: job.StartedAt, ID: job.RunID, Set: set,
	})
	switch {
	case errors.Is(err, checkout.ErrDiffTooLarge):
		return scheduler.Prepared{Status: scheduler.Unreviewable, Err: err}
	case errors.Is(err, ErrSkillsChanged):
		return scheduler.Prepared{Status: scheduler.NotNow, Blocked: true, Err: err}
	case err != nil:
		return notNow(fmt.Errorf("preparing the run: %w", err))
	}
	in := ReviewInput{Run: run, Repo: job.Repo, PR: pr, Target: target, Set: set, Claude: cl, CLIVersion: cli.Version,
		MinSeverity: d.Config.Review.MinSeverity, StartedAt: job.StartedAt, Guard: d.Guard,
		BugPass: NewBugPassInput(d.Config, job.Repo, set)}
	return scheduler.Prepared{
		Status: scheduler.CanRun, RunID: run.ID, Review: reviews.ReviewInfo(newReport(in), cl.Model),
		Versions: map[string]string{"claude": cli.Version}, Session: &prepared{run: run, in: in},
	}
}

// Review implements scheduler.Reviewer: it runs the session, hashes the run's
// files and removes the worktree, whatever ctx says.
func (d *Daemon) Review(ctx context.Context, job scheduler.Job, p scheduler.Prepared) scheduler.Outcome {
	s := p.Session.(*prepared)
	report, _ := Review(ctx, s.in) // a failure is in the report's status
	files, err := hashFiles(s.run)
	if err != nil {
		files = nil // the run is still recorded, without its files' hashes
	}
	_ = s.run.Cleanup(context.WithoutCancel(ctx))
	return scheduler.Outcome{Finished: reviews.Finished(report, files), Findings: report.Findings, Sections: report.Sections}
}

// Close implements scheduler.Reviewer.
func (d *Daemon) Close(p scheduler.Prepared) {
	if s, ok := p.Session.(*prepared); ok {
		_ = s.run.Cleanup(context.Background())
	}
}
