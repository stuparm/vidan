package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviews"
)

const reviewsUsage = `usage: vidan reviews <command> [flags]

commands:
  show      print a recorded review, by run ID or pull request URL (vidan reviews show -h for flags)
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
	return printReport(out, *output, report)
}
