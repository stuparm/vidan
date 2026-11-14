package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/poller"
	"github.com/stuparm/vidan/internal/scheduler"
)

// runDaemon watches GitHub until it receives SIGINT or SIGTERM. Discovery
// (search) and tracking (GraphQL) run on their own schedules and spend
// separate rate-limit budgets, so a rate limit delays only its own activity.
func runDaemon(ctx context.Context, args []string, log *slog.Logger) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	once := flags.Bool("once", false, "run one discovery pass, one tracking pass and one review tick, then exit")
	if err := flags.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	// Every reviewed repository's skills must load before anything else runs.
	// For now they are only checked: the no-op reviewer reads no skills.
	sets, err := skillSets(cfg)
	if err != nil {
		return err
	}
	token, err := github.Token(ctx)
	if err != nil {
		return err
	}
	journalPath, err := config.JournalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, journalPath)
	if err != nil {
		return err
	}
	defer j.Close()

	var repos []poller.Repo
	for _, name := range cfg.GitHub.RepoNames() {
		repos = append(repos, poller.Repo{Name: name, Queries: cfg.GitHub.Repos[name].Discover})
	}
	gh := github.NewClient(github.DefaultAPIURL, token, "vidan/"+version)
	p := poller.New(gh, j, repos, log)
	log.Info("vidan started", "config", cfgPath, "journal", journalPath,
		"repos", len(repos), "queries", cfg.GitHub.Queries(),
		"discover_every", cfg.GitHub.DiscoverEvery.String(), "track_every", cfg.GitHub.TrackEvery.String())
	if !cfg.GitHub.Reviewed() {
		log.Warn("no repository has a review section: the review queue stays empty")
	}
	for _, name := range cfg.GitHub.RepoNames() {
		if set, ok := sets[name]; ok {
			log.Info("review skills", "repo", name, "skills", strings.Join(cfg.GitHub.Repos[name].Review.Skills, ","),
				"skills_dir", cfg.Review.SkillsDir, "set", set.Hash[:12])
		}
	}

	// The account the token belongs to is kept in the journal, so that the
	// review queue knows who "@me" is. Until it is read, discovery retries.
	var me string
	recordViewer := func() error {
		if me != "" {
			return nil
		}
		v, err := p.RecordViewer(ctx)
		if err != nil {
			return err
		}
		me = v.Login
		log.Info("watching GitHub as", "login", me)
		return nil
	}

	// The scheduler reviews waiting pull requests within the review budget.
	// It runs after a tracking pass, so that it decides on fresh events.
	var sched *scheduler.Scheduler
	if cfg.GitHub.Reviewed() && cfg.Review.ReviewCount != nil {
		count := *cfg.Review.ReviewCount
		if count == config.Unlimited {
			count = scheduler.Unlimited
		}
		sched = scheduler.New(j, scheduler.Noop{}, scheduler.Settings{
			Budget: scheduler.Budget{Count: count, Interval: time.Duration(cfg.Review.ReviewInterval)},
			Quiet:  time.Duration(cfg.Review.Quiet),
			Start:  gh.Now(),
		}, map[string]string{"vidan": version}, gh.Now, log)
		if err := scheduler.SaveSettings(ctx, j, sched.Settings()); err != nil {
			return err
		}
		s := sched.Settings()
		log.Info("reviews scheduled", "reviewer", s.Reviewer, "review_count", s.Budget.Count,
			"review_interval", cfg.Review.ReviewInterval.String(), "quiet", cfg.Review.Quiet.String())
	}
	// tick runs the scheduler once, unless what it would decide on is stale
	// or incomplete.
	tick := func(tracked error) error {
		switch {
		case sched == nil:
			return nil
		case tracked != nil:
			log.Warn("review tick skipped: the tracking pass failed")
			return nil
		case me == "":
			log.Warn("review tick skipped: the GitHub account is not known yet")
			return nil
		}
		res, err := sched.Tick(ctx, queueRules(cfg, me), me)
		if res.Abandoned > 0 {
			log.Warn("open review runs finished as abandoned", "runs", res.Abandoned)
		}
		if r := res.Run; r != nil {
			log.Info("review run", "pr", fmt.Sprintf("%s#%d", r.Repo, r.PR), "head", r.Head, "reviewer", r.Reviewer,
				"status", res.Status, "runs_in_interval", res.Plan.RunsInInterval+1, "review_count", sched.Settings().Budget.Count)
		}
		return err
	}

	if *once {
		// One pass each, for cron or a manual check: a failed pass is the
		// command's error, and main reports it.
		var errs []error
		if err := recordViewer(); err != nil {
			errs = append(errs, err)
		}
		discovered, err := p.Discover(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("discovery pass (found %d, new %d): %w", discovered.Found, discovered.New, err))
		} else {
			log.Info("discovery pass", "found", discovered.Found, "new", discovered.New)
		}
		tracked, trackErr := p.Track(ctx)
		if trackErr != nil {
			errs = append(errs, fmt.Errorf("tracking pass (tracked %d, events %d): %w", tracked.Tracked, tracked.Events, trackErr))
		} else {
			logTracking(log, tracked)
		}
		if err := tick(trackErr); err != nil {
			errs = append(errs, fmt.Errorf("review tick: %w", err))
		}
		return errors.Join(errs...)
	}

	stopped := func() error {
		log.Info("vidan stopped")
		return nil
	}
	// Discovery runs first, so that the first tracking pass already reads
	// the pull requests it finds.
	nextDiscover, nextTrack := time.Now(), time.Now()
	for {
		if !time.Now().Before(nextDiscover) {
			if err := recordViewer(); err != nil && ctx.Err() == nil {
				log.Warn("reading the GitHub account failed; retrying with the next discovery pass", "err", err)
			}
			res, err := p.Discover(ctx)
			if ctx.Err() != nil {
				return stopped()
			}
			if err != nil {
				log.Error("discovery pass failed", "found", res.Found, "new", res.New, "err", err)
			} else {
				log.Info("discovery pass", "found", res.Found, "new", res.New)
			}
			nextDiscover = time.Now().Add(delay(cfg.GitHub.DiscoverEvery, err))
		}
		if !time.Now().Before(nextTrack) {
			res, err := p.Track(ctx)
			if ctx.Err() != nil {
				return stopped()
			}
			if err != nil {
				log.Error("tracking pass failed", "tracked", res.Tracked, "events", res.Events, "err", err)
			} else {
				logTracking(log, res)
			}
			nextTrack = time.Now().Add(delay(cfg.GitHub.TrackEvery, err))
			if tickErr := tick(err); tickErr != nil {
				if ctx.Err() != nil {
					return stopped()
				}
				log.Error("review tick failed", "err", tickErr)
			}
		}

		next := nextDiscover
		if nextTrack.Before(next) {
			next = nextTrack
		}
		select {
		case <-ctx.Done():
			return stopped()
		case <-time.After(time.Until(next)):
		}
	}
}

// delay is how long to wait before the next pass: the configured interval,
// or longer if GitHub asked to wait for a rate limit.
func delay(every time.Duration, err error) time.Duration {
	if wait, limited := github.RateLimitWait(err); limited && wait > every {
		return wait
	}
	return every
}

func logTracking(log *slog.Logger, res poller.TrackResult) {
	log.Info("tracking pass", "tracked", res.Tracked, "events", res.Events, "closed", res.Closed,
		"unwatched", res.Unwatched, "graphql_cost", res.Cost, "graphql_remaining", res.Remaining)
}
