package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/poller"
)

// runDaemon watches GitHub until it receives SIGINT or SIGTERM.
func runDaemon(ctx context.Context, args []string, log *slog.Logger) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	once := flags.Bool("once", false, "run one discovery pass and exit")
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

	gh := github.NewClient(github.DefaultAPIURL, token, "vidan/"+version)
	p := poller.New(gh, j, cfg.GitHub.Discover, log)
	log.Info("vidan started", "config", cfgPath, "journal", journalPath,
		"queries", len(cfg.GitHub.Discover), "discover_every", cfg.GitHub.DiscoverEvery.String())

	for {
		res, err := p.Discover(ctx)
		if ctx.Err() != nil {
			log.Info("vidan stopped")
			return nil
		}
		if *once {
			// One pass for cron or a manual check: a failed pass is the
			// command's error, and main reports it.
			if err != nil {
				return fmt.Errorf("discovery pass (found %d, new %d): %w", res.Found, res.New, err)
			}
			log.Info("discovery pass", "found", res.Found, "new", res.New)
			return nil
		}

		wait := cfg.GitHub.DiscoverEvery
		if err != nil {
			log.Error("discovery pass failed", "found", res.Found, "new", res.New, "err", err)
			if limit, ok := github.RateLimitWait(err); ok && limit > wait {
				wait = limit
			}
		} else {
			log.Info("discovery pass", "found", res.Found, "new", res.New)
		}

		select {
		case <-ctx.Done():
			log.Info("vidan stopped")
			return nil
		case <-time.After(wait):
		}
	}
}
