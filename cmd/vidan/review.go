package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/stuparm/vidan/internal/checkout"
	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/skillset"
)

// runReview reviews one pull request named by its URL, outside the queue: it
// checks everything a review needs, prepares the run (the pull request checked
// out as a worktree of the local clone, and the context snapshot), runs the
// reviewer read-only, records the run in the journal, and prints the report
// on stdout. With -dry-run it only checks and describes. What it does goes to
// stderr, so that stdout carries only the report.
//
// The first Ctrl-C stops the reviewer; the run is still recorded (abandoned),
// its worktree removed and what it got done printed. A second Ctrl-C kills
// vidan at once.
func runReview(ctx context.Context, args []string, out io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // the next signal is not caught: it kills
	}()

	flags := flag.NewFlagSet("review", flag.ContinueOnError)
	merged := flags.Bool("merged", false, "allow a merged pull request; it is reviewed as of its merge")
	asOfFlag := flags.String("as-of", "", "review as of this UTC time (RFC 3339) instead")
	dryRun := flags.Bool("dry-run", false, "check and describe the review, run nothing")
	keep := flags.Bool("keep", false, "keep the worktree after the run (it is removed by default)")
	skillsFlag := flags.String("skills", "", "review with only these of the repository's skills, comma-separated")
	output := flags.String("output", "text", "the report's form on stdout: text, markdown or json")
	quiet := flags.Bool("quiet", false, "print nothing on stderr while the review runs")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan review [flags] https://github.com/<owner>/<repo>/pull/<number>")
		flags.PrintDefaults()
	}
	url, err := parseWithURL(flags, args)
	if err != nil {
		return err
	}
	if *output != "text" && *output != "markdown" && *output != "json" {
		return fmt.Errorf("--output %q: use text, markdown or json", *output)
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
	var set skillset.Set
	names, err := pickSkills(r.Review.Skills, *skillsFlag)
	if err != nil {
		return fmt.Errorf("--skills: %w", err)
	}
	if lib, err := skillset.Load(cfg.Review.SkillsDir); err != nil {
		fail("skills: %v", err)
	} else if set, err = lib.Set(names); err != nil {
		fail("skills: %v", err)
	} else if err := oneshot.CheckSkills(set); err != nil {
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
	cliVersion, err := claude.Version(ctx, cl.Bin, env)
	if err != nil {
		fail("claude: %v", err)
	} else if config.CompareVersions(cliVersion, cl.MinVersion) < 0 || config.CompareVersions(cliVersion, cl.MaxVersion) > 0 {
		fail("claude: version %s is outside review.claude %s..%s", cliVersion, cl.MinVersion, cl.MaxVersion)
	} else {
		claudeLine += " " + cliVersion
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
	// The description goes to stdout for a dry run in text, to stderr for a
	// review (stdout is the report's), and nowhere with --quiet.
	info := io.Writer(os.Stderr)
	switch {
	case *dryRun && *output == "json":
		info = io.Discard
	case *dryRun:
		info = out
	case *quiet:
		info = io.Discard
	}
	fmt.Fprintf(info, "pull request  %s#%d  %s\n", name, number, clean(pr.Title))
	fmt.Fprintf(info, "url           %s\n", pr.HTMLURL)
	fmt.Fprintf(info, "author        %s\n", clean(pr.User.Login))
	fmt.Fprintf(info, "state         %s\n", state)
	fmt.Fprintf(info, "head          %s  base %s (%s)\n", shortSHA(pr.Head.SHA), clean(pr.Base.Ref), shortSHA(pr.Base.SHA))
	fmt.Fprintf(info, "size          %d commits, %d files, +%d -%d\n", pr.Commits, pr.ChangedFiles, pr.Additions, pr.Deletions)
	fmt.Fprintf(info, "review as of  %s\n", at)
	fmt.Fprintf(info, "skills        %s\n", setLine)
	fmt.Fprintf(info, "local clone   %s\n", localLine)
	fmt.Fprintf(info, "claude        %s\n", claudeLine)
	if *dryRun && *output == "json" {
		desc := map[string]any{
			"repo": name, "number": number, "title": pr.Title, "url": pr.HTMLURL, "author": pr.User.Login,
			"kind": target.Kind, "head_sha": pr.Head.SHA, "base_ref": pr.Base.Ref, "base_sha": pr.Base.SHA,
			"review_at": target.At, "review_at_from": target.AtFrom, "old": target.Old, "skills": names,
			"local_dir": r.LocalDir, "cli_version": cliVersion, "model": cl.Model, "problems": problems,
		}
		if set.Hash != "" {
			desc["set_hash"] = set.Hash
		}
		b, err := json.MarshalIndent(desc, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s\n", b)
	}
	if len(problems) > 0 {
		fmt.Fprintln(os.Stderr)
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "problem:", p)
		}
		return fmt.Errorf("%d problem(s): the review cannot run", len(problems))
	}
	if *dryRun {
		fmt.Fprintf(info, "next          check %s out as a worktree of the local clone, then review it\n", shortSHA(pr.Head.SHA))
		return nil
	}

	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	// The journal is opened before anything is spent, so that a run that
	// cannot be recorded does not run.
	journalPath, err := config.JournalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, journalPath)
	if err != nil {
		return fmt.Errorf("the journal: %w", err)
	}
	defer j.Close()
	started := time.Now()
	run, err := oneshot.Prepare(ctx, oneshot.Input{
		StateDir: stateDir, Repo: name, PR: pr, Target: target, LocalDir: r.LocalDir,
		Fetcher: checkout.Fetcher{URL: "https://github.com/" + name + ".git", Token: token},
		Version: version, Now: now,
	})
	if err != nil {
		return fmt.Errorf("preparing the run: %w", err)
	}
	fmt.Fprintf(info, "run           %s (prepared in %s)\n", run.Dir, time.Since(started).Round(100*time.Millisecond))
	// Whatever happens from here, the worktree goes, also when ctx ended.
	done := context.WithoutCancel(ctx)
	removeWorktree := func() {
		if err := run.Cleanup(done); err != nil {
			fmt.Fprintf(os.Stderr, "removing the worktree %s: %v\n", run.Checkout, err)
		}
	}
	if !*keep {
		defer removeWorktree() // a no-op once removed
	}
	fmt.Fprintln(info, "reviewing")
	var progress io.Writer
	if !*quiet {
		progress = os.Stderr
	}
	report, reviewErr := oneshot.Review(ctx, oneshot.ReviewInput{
		Run: run, Repo: name, PR: pr, Target: target, Set: set, Claude: *cl, CLIVersion: cliVersion, Progress: progress,
	})

	// Record, bring the review tables up to date, remove the worktree, then
	// print: the run is kept even if printing fails or vidan is killed.
	recordErr := oneshot.Record(done, j, run, report, cl.Model, map[string]string{"vidan": version, "claude": cliVersion})
	if recordErr != nil {
		fmt.Fprintf(os.Stderr, "warning: the run was not recorded in the journal: %v\n", recordErr)
	} else if err := reviews.Sync(done, j); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the review tables were not updated (vidan reviews show will retry): %v\n", err)
	}
	if *keep {
		fmt.Fprintf(info, "checkout      %s (kept; remove with: git -C %s worktree remove --force %s)\n", run.Checkout, run.LocalDir, run.Checkout)
	} else {
		removeWorktree()
	}
	fmt.Fprintln(info)
	printErr := printReport(out, *output, report)
	switch {
	case reviewErr != nil:
		return fmt.Errorf("the review did not succeed (%s, run %s): %w", report.Status, run.Dir, reviewErr)
	case recordErr != nil:
		return recordErr
	}
	return printErr
}

// printReport writes the report in the form --output names.
func printReport(out io.Writer, output string, report reviewer.Report) error {
	switch output {
	case "json":
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", b)
		return err
	case "markdown":
		return reviewer.Markdown(out, report)
	default:
		return reviewer.Text(out, report)
	}
}

// pickSkills returns the repository's skills limited to those listed in
// flag (comma-separated), in the repository's order; all of them when flag
// is empty. A name the repository does not list is an error.
func pickSkills(repoSkills []string, flag string) ([]string, error) {
	if strings.TrimSpace(flag) == "" {
		return repoSkills, nil
	}
	want := map[string]bool{}
	for _, n := range strings.Split(flag, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !slices.Contains(repoSkills, n) {
			return nil, fmt.Errorf("%q is not one of the repository's skills (%s)", n, strings.Join(repoSkills, ", "))
		}
		want[n] = true
	}
	var out []string
	for _, n := range repoSkills {
		if want[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

// parseWithURL parses flags given before or after the one URL argument.
func parseWithURL(flags *flag.FlagSet, args []string) (string, error) {
	return parseOneArg(flags, args, "vidan review", "a pull request URL")
}

// parseOneArg parses flags given before or after the one argument command
// takes, which is what.
func parseOneArg(flags *flag.FlagSet, args []string, command, what string) (string, error) {
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return "", fmt.Errorf("%s needs %s", command, what)
	}
	arg, rest := flags.Arg(0), flags.Args()[1:]
	if err := flags.Parse(rest); err != nil {
		return "", err
	}
	if flags.NArg() > 0 {
		return "", fmt.Errorf("%s takes one argument, got also %q", command, flags.Args())
	}
	return arg, nil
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
