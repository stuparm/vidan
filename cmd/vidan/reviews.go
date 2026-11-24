package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/post"
	"github.com/stuparm/vidan/internal/reviews"
)

const reviewsUsage = `usage: vidan reviews <command> [flags]

commands:
  show      print a recorded review, by run ID or pull request URL (vidan reviews show -h for flags)
  post      post a recorded review as a comment on its pull request (vidan reviews post -h for flags)
`

// runReviews reads the review knowledge base.
func runReviews(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, reviewsUsage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "show":
		return runReviewsShow(ctx, args[1:], out)
	case "post":
		return runReviewsPost(ctx, args[1:], out)
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, reviewsUsage)
		return flag.ErrHelp
	default:
		return fmt.Errorf("unknown command %q of vidan reviews", args[0])
	}
}

// runReviewsShow prints a recorded review: the run a run ID names, or the
// newest review of the pull request a URL names.
func runReviewsShow(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("reviews show", flag.ContinueOnError)
	output := flags.String("output", "text", "the report's form: text, markdown or json")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan reviews show [flags] <run ID | https://github.com/<owner>/<repo>/pull/<number>>")
		flags.PrintDefaults()
	}
	ref, err := parseOneArg(flags, args, "vidan reviews show", "a run ID or a pull request URL")
	if err != nil {
		return err
	}
	if *output != "text" && *output != "markdown" && *output != "json" {
		return fmt.Errorf("--output %q: use text, markdown or json", *output)
	}

	path, err := config.JournalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, path)
	if err != nil {
		return err
	}
	defer j.Close()
	if err := reviews.Sync(ctx, j); err != nil {
		return err
	}
	runID := ref
	if strings.Contains(ref, "://") {
		repo, number, err := github.ParsePullURL(ref)
		if err != nil {
			return err
		}
		if runID, err = reviews.Latest(ctx, j, repo, number); err != nil {
			return err
		}
	}
	report, err := reviews.Load(ctx, j, runID)
	if err != nil {
		return err
	}
	// Only the markdown form, the comment, needs the configuration (its
	// header); the others work without one.
	header := ""
	if *output == "markdown" {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		header = cfg.Review.CommentHeader
	}
	if err := printReport(out, *output, report, header); err != nil {
		return err
	}
	if *output != "text" {
		return nil
	}
	posted, err := post.Comments(ctx, j, report.Repo, report.Number, report.RunID)
	if err != nil {
		return err
	}
	for _, c := range posted {
		fmt.Fprintf(out, "\nposted %s  %s\n", c.PostedAt.UTC().Format("2006-01-02 15:04 UTC"), c.URL)
	}
	return nil
}

// loadConfig reads the configuration file.
func loadConfig() (config.Config, error) {
	path, err := config.Path()
	if err != nil {
		return config.Config{}, err
	}
	return config.Load(path)
}

// runReviewsPost posts a recorded review as a comment on its pull request:
// the run a run ID names, or the newest review of the pull request's current
// head that succeeded.
func runReviewsPost(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("reviews post", flag.ContinueOnError)
	dryRun := flags.Bool("dry-run", false, "check, and print the comment that would be posted; post nothing")
	force := flags.Bool("force", false, "post although the head has a comment already, or the pull request moved past the reviewed head")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan reviews post [flags] <run ID | https://github.com/<owner>/<repo>/pull/<number>>")
		flags.PrintDefaults()
	}
	ref, err := parseOneArg(flags, args, "vidan reviews post", "a run ID or a pull request URL")
	if err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	path, err := config.JournalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, path)
	if err != nil {
		return err
	}
	defer j.Close()
	if err := reviews.Sync(ctx, j); err != nil {
		return err
	}
	token, err := github.Token(ctx)
	if err != nil {
		return err
	}
	gh := github.NewClient(github.DefaultAPIURL, token, "vidan/"+version)

	runID := ref
	if strings.Contains(ref, "://") {
		repo, number, err := github.ParsePullURL(ref)
		if err != nil {
			return err
		}
		pr, err := gh.PullRequest(ctx, repo, number)
		if err != nil {
			return err
		}
		runID, err = reviews.LatestOfHead(ctx, j, repo, number, pr.Head.SHA)
		if err != nil && *force {
			runID, err = reviews.Latest(ctx, j, repo, number)
		}
		if err != nil {
			return err
		}
	}
	report, err := reviews.Load(ctx, j, runID)
	if err != nil {
		return err
	}
	res, err := post.Review(ctx, gh, j, post.Request{
		Report: report, Header: cfg.Review.CommentHeader, Force: *force, DryRun: *dryRun,
		StateDir: stateDir, Source: event.SourceCLI,
	})
	if err != nil {
		return err
	}
	where := fmt.Sprintf("%s#%d (run %s)", report.Repo, report.Number, report.RunID)
	switch res.Status {
	case post.WouldPost:
		// The body is printed as it would be posted: it must not go through
		// any cleaning that would undo its neutralizing.
		fmt.Fprintf(os.Stderr, "would post on %s:\n\n", where)
		_, err := io.WriteString(out, res.Body)
		return err
	case post.Posted:
		fmt.Fprintf(out, "posted on %s: %s\n", where, res.URL)
	case post.AlreadyPosted:
		fmt.Fprintf(out, "not posted on %s: %s: %s\n", where, res.Reason, res.URL)
	case post.Refused:
		return fmt.Errorf("not posted on %s: %s", where, res.Reason)
	}
	if res.Truncated {
		fmt.Fprintln(os.Stderr, "note: the review was cut to fit a comment")
	}
	return nil
}
