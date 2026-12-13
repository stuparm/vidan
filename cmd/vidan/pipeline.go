package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/job"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/source"
)

const pipelineUsage = `usage: vidan pipeline <command> [flags]

commands:
  run       run one job of a pipeline now, for an item its source reports (vidan pipeline run -h)
`

// runPipeline runs the pipeline commands.
func runPipeline(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, pipelineUsage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "run":
		return runPipelineRun(ctx, args[1:], out)
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, pipelineUsage)
		return flag.ErrHelp
	default:
		return fmt.Errorf("unknown command %q of vidan pipeline", args[0])
	}
}

// runPipelineRun runs one job of a pipeline in the foreground: for the item
// --key among what the source reports now, or the item in --item's file (a
// source's answer), with the other items of its group. Without either, it
// lists the source's items. The job is on-demand: its events come from the
// command line, so the daemon's policy counts it for no cooldown, budget or
// queue.
func runPipelineRun(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("pipeline run", flag.ContinueOnError)
	key := flags.String("key", "", "the item to run the job for, by its key")
	itemFile := flags.String("item", "", "a file holding a source's answer (a past alert, say): run for its item --key, or its first item")
	fix := flags.Bool("fix", false, "after a delivered triage, run the pipeline's fix too (it publishes as the fix's publish says)")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan pipeline run [flags] <pipeline>")
		flags.PrintDefaults()
	}
	name, err := parseOneArg(flags, args, "vidan pipeline run", "the name of a pipeline")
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
	i := slices.IndexFunc(cfg.Pipelines, func(p config.Pipeline) bool { return p.Name == name })
	if i < 0 {
		return fmt.Errorf("no pipeline %q in %s", name, cfgPath)
	}
	p := cfg.Pipelines[i]
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var answer source.Answer
	if *itemFile != "" {
		b, err := os.ReadFile(*itemFile)
		if err != nil {
			return err
		}
		if answer, err = source.Parse(b); err != nil {
			return fmt.Errorf("%s: %w", *itemFile, err)
		}
	} else {
		if answer, _, err = source.Ask(ctx, cfg.Sources[p.Source], source.Request{Op: "poll", Protocol: source.Protocol, Now: time.Now().UTC()}); err != nil {
			return fmt.Errorf("source %s: %w", p.Source, err)
		}
	}
	if *key == "" && *itemFile == "" {
		return listItems(out, p.Source, answer.Items)
	}
	k := slices.IndexFunc(answer.Items, func(it source.Item) bool { return it.Key == *key || *key == "" })
	if k < 0 {
		return fmt.Errorf("source %s reports no item %q now (vidan pipeline run %s lists them)", p.Source, *key, name)
	}
	first := answer.Items[k]
	var items []source.Item
	for _, it := range answer.Items {
		if it.Group == first.Group {
			items = append(items, it)
		}
	}

	cli := oneshot.CheckCLI(ctx, *cfg.Review.Claude)
	if len(cli.Problems) > 0 {
		return errors.New(strings.Join(cli.Problems, "\n"))
	}
	if *fix && p.Fix == nil {
		return fmt.Errorf("pipeline %s has no fix", name)
	}
	return pipelineJob(ctx, out, cfg, p, items, cli.Version, *fix)
}

// pipelineJob runs the on-demand job of items, and its fix when fix is set.
func pipelineJob(ctx context.Context, out io.Writer, cfg config.Config, p config.Pipeline, items []source.Item, cliVersion string, fix bool) error {
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	guardBin, err := selfPath()
	if err != nil {
		return err
	}
	token, err := github.Token(ctx)
	if err != nil {
		return err
	}
	j, err := openJournal(ctx)
	if err != nil {
		return fmt.Errorf("the journal: %w", err)
	}
	defer j.Close()

	now := time.Now()
	jb := job.Job{ID: event.JobID(now, p.Name, items[0].Group, event.JobTriage), Pipeline: p, Group: items[0].Group, Kind: event.JobTriage, Items: items}
	user := inbox.User(login())
	var jobItems []event.JobItem
	for _, it := range items {
		jobItems = append(jobItems, event.JobItem{Key: it.Key, Version: it.Version, OccurredAt: it.OccurredAt, EndedAt: it.EndedAt})
	}
	for n, e := range []struct {
		typ     event.Type
		payload any
	}{
		{event.TypeJobQueued, event.JobQueued{N: 1, Pipeline: p.Name, Group: jb.Group, Kind: jb.Kind, Items: jobItems}},
		{event.TypeJobStarted, event.JobStarted{N: 2, Pipeline: p.Name, Group: jb.Group, Kind: jb.Kind, Attempt: 1, Versions: map[string]string{"claude": cliVersion}}},
	} {
		ev, err := job.Event(e.typ, jb.ID, n+1, e.payload, user, now)
		if err != nil {
			return err
		}
		if _, err := j.Append(ctx, ev); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "job %s: %s, %d item(s)\n", jb.ID, jb.Group, len(items))
	r := &job.Runner{
		Env:    job.Env{Claude: *cfg.Review.Claude, CLIVersion: cliVersion, Guard: guardBin, Progress: out},
		Config: cfg, Journal: j, StateDir: stateDir, Token: token, Producer: user, Log: out,
		Fixes: fix, GitHub: github.NewClient(github.DefaultAPIURL, token, "vidan/"+version),
	}
	o, err := r.Run(ctx, jb, 3)
	if o.Fix != nil {
		f := r.RunFixLine(ctx, o.Fix)
		fmt.Fprintf(out, "fix: %s", f.Status)
		if f.Reason != "" {
			fmt.Fprintf(out, " (%s)", f.Reason)
		}
		if f.URL != "" {
			fmt.Fprintf(out, " %s", f.URL)
		}
		fmt.Fprintf(out, ", $%.2f\n", f.CostUSD)
	} else if fix && err == nil {
		fmt.Fprintln(out, "fix: none (the triage was not delivered, or its confidence is low)")
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\njob %s: %s", jb.ID, o.Status)
	if o.Investigation != nil {
		fmt.Fprintf(out, ", %s (confidence %s)", o.Investigation.Verdict, o.Investigation.Confidence)
	}
	fmt.Fprintf(out, ", $%.2f\n", o.CostUSD)
	if o.Delivered.Status != "" {
		fmt.Fprintf(out, "delivery: %s %s\n", o.Delivered.Status, o.Delivered.URL)
	}
	fmt.Fprintf(out, "report: %s\n", o.Report)
	if o.Err != nil {
		return o.Err
	}
	return nil
}

// listItems prints a source's items to pick one from.
func listItems(out io.Writer, name string, items []source.Item) error {
	if len(items) == 0 {
		fmt.Fprintf(out, "source %s reports no item now\n", name)
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "KEY\tGROUP\tSTARTED\tTITLE")
	for _, it := range items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", it.Key, clip(it.Group, 48), it.OccurredAt.Local().Format(time.DateTime), clip(it.Title, 60))
	}
	return w.Flush()
}
