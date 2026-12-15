package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/poller"
	"github.com/stuparm/vidan/internal/queue"
	"github.com/stuparm/vidan/internal/scheduler"
)

// runQueue prints which pull requests wait for a review. It reads only the
// configuration and the journal; the account "@me" stands for is the one the
// daemon recorded.
func runQueue(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("queue", flag.ContinueOnError)
	all := flags.Bool("all", false, "also list closed pull requests")
	if err := flags.Parse(args); err != nil {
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
	path, err := config.JournalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, path)
	if err != nil {
		return err
	}
	defer j.Close()

	viewer, ok, err := poller.LoadViewer(ctx, j)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the journal does not yet say which GitHub account vidan watches as: run `vidan run` first")
	}
	evs, err := j.Read(ctx, journal.Query{ExcludeTypes: event.ReviewLaneSkips})
	if err != nil {
		return err
	}
	now := time.Now()
	// What the daemon schedules with, if it schedules reviews: its reviewer's
	// runs are the ones that answer asks.
	var plan *scheduler.Plan
	settings, scheduled, err := scheduler.LoadSettings(ctx, j)
	if err != nil {
		return err
	}
	rules := queueRules(cfg, viewer.Login)
	rules.Reviewer = settings.Reviewer
	q, err := queue.Build(evs, rules, viewer.Login, now)
	if err != nil {
		return err
	}
	if scheduled {
		p, err := scheduler.Compute(q, evs, settings, now)
		if err != nil {
			return err
		}
		plan = &p
	}
	if !cfg.GitHub.Reviewed() {
		fmt.Fprintln(out, "No repository has a review section in the configuration, so nothing waits.")
	}
	return printQueue(out, q, plan, settings, viewer.Login, cfg.Review.Window, now, *all)
}

// queueRules maps the configuration to the queue's rules, with config.Me
// replaced by me, the login of the account vidan watches GitHub as.
func queueRules(cfg config.Config, me string) queue.Rules {
	r := queue.Rules{
		Repos:       make(map[string]*queue.RepoRules, len(cfg.GitHub.Repos)),
		Window:      time.Duration(cfg.Review.Window),
		OwnPRs:      cfg.Review.OwnPRs,
		SkipAuthors: cfg.Review.SkipAuthors,
	}
	for _, login := range cfg.Review.Authors {
		if login == config.Me {
			login = me
		}
		r.Authors = append(r.Authors, login)
	}
	for name, repo := range cfg.GitHub.Repos {
		if repo.Review == nil {
			r.Repos[name] = nil
			continue
		}
		rules := &queue.RepoRules{}
		for _, entry := range repo.Review.UntilReviewedBy {
			if entry == config.Me {
				entry = me
			}
			rules.UntilReviewedBy = append(rules.UntilReviewedBy, entry)
		}
		r.Repos[name] = rules
	}
	return r
}

// printQueue prints the queue and, with a plan, where each waiting pull
// request stands for vidan's reviews.
func printQueue(out io.Writer, q queue.Queue, plan *scheduler.Plan, s scheduler.Settings, me string, window config.Span, now time.Time, all bool) error {
	fmt.Fprintf(out, "Waiting for review: %d  (as %s, idle limit %s)\n", len(q.Waiting), me, window)
	fmt.Fprintln(out, budgetLine(plan, s))
	if len(q.Waiting) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "\n  #\tPULL REQUEST\tIDLE\tVIDAN\tAUTHOR\tTITLE")
		for i, e := range q.Waiting {
			vidan := "-"
			if plan != nil {
				vidan = stateText(plan.Items[i], now)
			}
			if !e.Asked.IsZero() {
				vidan = "asked " + age(now.Sub(e.Asked)) + " ago, " + vidan
			}
			fmt.Fprintf(w, "  %d\t%s#%d\t%s\t%s\t%s\t%s\n", i+1, e.Repo, e.PR, age(now.Sub(e.LastActivity)), vidan, e.Author, short(e.Title, 50))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	fmt.Fprintf(out, "\nNot waiting: %d\n", len(q.Others))
	if len(q.Others) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "\n  PULL REQUEST\tWHY\tAUTHOR\tTITLE")
		for _, e := range q.Others {
			fmt.Fprintf(w, "  %s#%d\t%s\t%s\t%s\n", e.Repo, e.PR, why(e, now), e.Author, short(e.Title, 50))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	if !all {
		if len(q.Closed) > 0 {
			fmt.Fprintf(out, "\n%d closed (vidan queue -all lists them)\n", len(q.Closed))
		}
		return nil
	}
	fmt.Fprintf(out, "\nClosed: %d\n", len(q.Closed))
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, e := range q.Closed {
		fmt.Fprintf(w, "  %s#%d\t%s\t%s\n", e.Repo, e.PR, e.Author, short(e.Title, 60))
	}
	return w.Flush()
}

// budgetLine says how many reviews vidan may still start.
func budgetLine(plan *scheduler.Plan, s scheduler.Settings) string {
	switch {
	case plan == nil:
		return "vidan reviews: not scheduled (no daemon has run with review_count yet)"
	case s.Budget.Count == scheduler.Unlimited:
		return fmt.Sprintf("vidan reviews: no limit (reviewer %s)", s.Reviewer)
	case s.Budget.Count == 0:
		return "vidan reviews: off (review_count 0)"
	}
	line := fmt.Sprintf("vidan reviews in the last %s: %d/%d (reviewer %s)", age(s.Budget.Interval), plan.RunsInWindow, s.Budget.Count, s.Reviewer)
	if !plan.NextSlot.IsZero() {
		line += ", next at " + plan.NextSlot.Local().Format("Jan 2 15:04")
	}
	return line
}

// stateText says where a waiting pull request stands for vidan's reviews.
func stateText(it scheduler.Item, now time.Time) string {
	switch it.State {
	case scheduler.Reviewed:
		return "reviewed this head " + age(now.Sub(it.ReviewedAt)) + " ago"
	case scheduler.QuietPeriod:
		return "quiet until " + it.QuietUntil.Local().Format("15:04")
	case scheduler.Failed:
		return fmt.Sprintf("failed (%d runs), waits for a push", it.Attempts)
	}
	return string(it.State)
}

// why says why a pull request does not wait.
func why(e queue.Entry, now time.Time) string {
	switch e.Reason {
	case queue.Reviewed:
		verb := "approved"
		if e.Verdict.State == "CHANGES_REQUESTED" {
			verb = "changes requested"
		}
		by := "by " + e.Verdict.Author
		if !strings.EqualFold(e.Verdict.For, e.Verdict.Author) {
			by += " for " + e.Verdict.For
		}
		return fmt.Sprintf("%s %s, %s ago", verb, by, age(now.Sub(e.Verdict.At)))
	case queue.Idle:
		return "idle " + age(now.Sub(e.LastActivity))
	}
	return string(e.Reason)
}

// age writes a duration the way people say it: 12m, 5h, 3d.
func age(d time.Duration) string {
	switch {
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + "d"
}

// short cuts s to n characters.
func short(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
