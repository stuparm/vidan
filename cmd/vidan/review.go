package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/skillset"
)

// runReview reviews one pull request named by its URL, outside the queue.
// So far it checks everything a review needs, prints what it would review,
// and, without -dry-run, prepares the run: the pull request checked out as a
// worktree of the local clone and the context snapshot. The reviewer itself
// comes next.
func runReview(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("review", flag.ContinueOnError)
	merged := flags.Bool("merged", false, "allow a merged pull request; it is reviewed as of its merge")
	asOfFlag := flags.String("as-of", "", "review as of this UTC time (RFC 3339) instead")
	dryRun := flags.Bool("dry-run", false, "check and describe the review, run nothing")
	keep := flags.Bool("keep", false, "keep the worktree after the run (it is removed by default)")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan review [flags] https://github.com/<owner>/<repo>/pull/<number>")
		flags.PrintDefaults()
	}
	url, err := parseWithURL(flags, args)
	if err != nil {
		return err
	}
	var asOf time.Time
	if *asOfFlag != "" {
		if asOf, err = time.Parse(time.RFC3339, *asOfFlag); err != nil {
			return fmt.Errorf("--as-of %q is not an RFC 3339 time such as 2026-10-19T12:00:00Z", *asOfFlag)
		}
	}
	repo, number, err := github.ParsePullURL(url)
	if err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	name, r, err := oneshot.FindRepo(cfg, repo)
	if err != nil {
		return fmt.Errorf("%s: %w", cfgPath, err)
	}
	cl := cfg.Review.Claude
	if cl == nil {
		return fmt.Errorf("%s: review.claude is required to run a review (see docs/reviews.md)", cfgPath)
	}

	token, err := github.Token(ctx)
	if err != nil {
		return err
	}
	gh := github.NewClient(github.DefaultAPIURL, token, "vidan/"+version)
	pr, err := gh.PullRequest(ctx, name, number)
	if err != nil {
		return fmt.Errorf("reading %s#%d: %w", name, number, err)
	}
	now := time.Now().UTC()
	target, err := oneshot.Decide(pr, *merged, now, asOf)
	if err != nil {
		return err
	}

	// The checks that do not depend on one another all run, so that one run
	// shows every problem.
	var problems []string
	fail := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	setLine := ""
	if lib, err := skillset.Load(cfg.Review.SkillsDir); err != nil {
		fail("skills: %v", err)
	} else if set, err := lib.Set(r.Review.Skills); err != nil {
		fail("skills: %v", err)
	} else {
		var names []string
		for _, s := range set.Skills {
			names = append(names, s.Name)
		}
		setLine = fmt.Sprintf("%s (set %s, %s)", strings.Join(names, ", "), set.Hash[:8], size(len(set.Text)))
	}

	localLine := r.LocalDir
	if origin, err := checkout.Origin(ctx, r.LocalDir); err != nil {
		fail("local_dir: %v", err)
	} else if !strings.EqualFold(origin, name) {
		fail("local_dir: %s has origin %s, not %s", r.LocalDir, origin, name)
	} else {
		localLine += " (origin " + origin + ")"
	}

	claudeLine := cl.Bin
	env := claude.Env(cl.ConfigDir, nil)
	if v, err := claude.Version(ctx, cl.Bin, env); err != nil {
		fail("claude: %v", err)
	} else if config.CompareVersions(v, cl.MinVersion) < 0 || config.CompareVersions(v, cl.MaxVersion) > 0 {
		fail("claude: version %s is outside review.claude %s..%s", v, cl.MinVersion, cl.MaxVersion)
	} else {
		claudeLine += " " + v
	}
	if acct, err := claude.AuthStatus(ctx, cl.Bin, env); err != nil {
		fail("claude: login in %s: %v", cl.ConfigDir, err)
	} else if acct.OrgName != cl.ExpectOrg {
		fail("claude: the login in %s belongs to %q, not review.claude.expect_org %q", cl.ConfigDir, acct.OrgName, cl.ExpectOrg)
	} else {
		claudeLine += fmt.Sprintf(", %s (%s), %s, budget $%.2f, timeout %s", clean(acct.Email), clean(acct.OrgName), cl.Model, cl.MaxBudgetUSD, cl.Timeout)
	}

	state := target.Kind
	if pr.MergedAt != nil && target.Kind == oneshot.KindMerged {
		state += " " + stamp(*pr.MergedAt)
	}
	at := stamp(target.At) + " (" + target.AtFrom + ")"
	if target.Old {
		at += fmt.Sprintf("; older than %d days: metrics, profiles and logs from then may be gone", int(oneshot.Retention.Hours()/24))
	}
	fmt.Fprintf(out, "pull request  %s#%d  %s\n", name, number, clean(pr.Title))
	fmt.Fprintf(out, "url           %s\n", pr.HTMLURL)
	fmt.Fprintf(out, "author        %s\n", clean(pr.User.Login))
	fmt.Fprintf(out, "state         %s\n", state)
	fmt.Fprintf(out, "head          %s  base %s (%s)\n", shortSHA(pr.Head.SHA), clean(pr.Base.Ref), shortSHA(pr.Base.SHA))
	fmt.Fprintf(out, "size          %d commits, %d files, +%d -%d\n", pr.Commits, pr.ChangedFiles, pr.Additions, pr.Deletions)
	fmt.Fprintf(out, "review as of  %s\n", at)
	fmt.Fprintf(out, "skills        %s\n", setLine)
	fmt.Fprintf(out, "local clone   %s\n", localLine)
	fmt.Fprintf(out, "claude        %s\n", claudeLine)
	if len(problems) > 0 {
		fmt.Fprintln(out)
		for _, p := range problems {
			fmt.Fprintln(out, "problem:", p)
		}
		return fmt.Errorf("%d problem(s): the review cannot run", len(problems))
	}
	if *dryRun {
		fmt.Fprintf(out, "next          check %s out as a worktree of the local clone, then review it\n", shortSHA(pr.Head.SHA))
		return nil
	}

	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	started := time.Now()
	run, err := oneshot.Prepare(ctx, oneshot.Input{
		StateDir: stateDir, Repo: name, PR: pr, Target: target, LocalDir: r.LocalDir,
		Fetcher: checkout.Fetcher{URL: "https://github.com/" + name + ".git", Token: token},
		Version: version, Now: now,
	})
	if err != nil {
		return fmt.Errorf("preparing the run: %w", err)
	}
	fmt.Fprintf(out, "run           %s (prepared in %s)\n", run.Dir, time.Since(started).Round(100*time.Millisecond))
	fmt.Fprintf(out, "context       %s: pr.json, pr.diff, meta.json (merge base %s)\n", run.Context, shortSHA(run.MergeBase))
	if *keep {
		fmt.Fprintf(out, "checkout      %s (kept; remove with: git -C %s worktree remove --force %s)\n", run.Checkout, run.LocalDir, run.Checkout)
	} else {
		if err := run.Cleanup(ctx); err != nil {
			return fmt.Errorf("removing the worktree: %w", err)
		}
		fmt.Fprintf(out, "checkout      %s (removed)\n", run.Checkout)
	}
	fmt.Fprintln(out, "next          the reviewer is not built yet")
	return nil
}

// parseWithURL parses flags given before or after the one URL argument.
func parseWithURL(flags *flag.FlagSet, args []string) (string, error) {
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return "", errors.New("vidan review needs a pull request URL")
	}
	url, rest := flags.Arg(0), flags.Args()[1:]
	if err := flags.Parse(rest); err != nil {
		return "", err
	}
	if flags.NArg() > 0 {
		return "", fmt.Errorf("vidan review takes one URL, got also %q", flags.Args())
	}
	return url, nil
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// shortSHA cuts a commit SHA to the 10 characters people read.
func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// clean drops control and bidirectional formatting characters from text that
// came from GitHub or elsewhere, so it cannot rewrite the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}
