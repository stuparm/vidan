package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/job"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/pipeline"
	"github.com/stuparm/vidan/internal/source"
)

// startPipelines starts the pipeline lane next to the review lane: one
// source runner per source a pipeline uses (each polls on its own goroutine
// and records the policy's decisions with its items), and one worker per
// pipeline that runs its queued jobs. It returns the function that waits
// until all of them stopped, which the daemon calls before it closes the
// journal. With once it polls each source once, synchronously, and starts
// nothing.
func startPipelines(ctx context.Context, cfg config.Config, j *journal.Journal, stateDir, token string, log *slog.Logger, once bool) (func(), error) {
	noop := func() {}
	if len(cfg.Pipelines) == 0 {
		return noop, nil
	}
	used := map[string]bool{}
	for _, p := range cfg.Pipelines {
		used[p.Source] = true
	}
	itemsDir := filepath.Join(stateDir, "items")
	runners := map[string]*source.Runner{}
	for _, name := range slices.Sorted(maps.Keys(used)) {
		d := &pipeline.Decider{Source: name, Pipelines: cfg.Pipelines, Journal: j, Log: log}
		runners[name] = &source.Runner{Name: name, Source: cfg.Sources[name], Journal: j, ItemsDir: itemsDir, Log: log,
			Decide: d.Decide, Recorded: d.Recorded}
	}
	if once {
		var errs []error
		for _, name := range slices.Sorted(maps.Keys(runners)) {
			if _, err := runners[name].Poll(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return noop, errors.Join(errs...)
	}

	// The lane's own preflight: with no review configured, the daemon's
	// checks the CLI and finds the guard for no one.
	cli := oneshot.CheckCLI(ctx, *cfg.Review.Claude)
	if len(cli.Problems) > 0 {
		return noop, errors.New("pipelines: " + strings.Join(cli.Problems, "\n"))
	}
	guardBin, err := selfPath()
	if err != nil {
		return noop, err
	}
	// Nothing runs a job at the daemon's start (its lock says so): one
	// started is abandoned, and the queue is dropped (its items are decided
	// again from what the sources report now).
	now := time.Now()
	for _, name := range slices.Sorted(maps.Keys(runners)) {
		p, err := pipeline.Load(ctx, j, name, cfg.Pipelines)
		if err != nil {
			return noop, err
		}
		abandoned, err := p.Abandon(now)
		if err != nil {
			return noop, err
		}
		dropped, err := p.DropQueue(now)
		if err != nil {
			return noop, err
		}
		if _, err := j.Append(ctx, append(abandoned, dropped...)...); err != nil {
			return noop, err
		}
		if len(abandoned)+len(dropped) > 0 {
			log.Info("pipeline jobs left by an earlier daemon", "source", name, "abandoned", len(abandoned), "dropped", len(dropped))
		}
	}
	// A fix runs on after its job finished: one started and never finished
	// is abandoned the same way.
	fixes, err := job.AbandonFixes(ctx, j, inbox.Engine, now)
	if err != nil {
		return noop, err
	}
	if len(fixes) > 0 {
		if _, err := j.Append(ctx, fixes...); err != nil {
			return noop, err
		}
		log.Info("pipeline fixes left by an earlier daemon", "abandoned", len(fixes))
	}

	var wg sync.WaitGroup
	goSafe := func(what string, f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					log.Error("a pipeline goroutine panicked and stopped", "what", what, "panic", p)
				}
			}()
			f()
		}()
	}
	for _, name := range slices.Sorted(maps.Keys(runners)) {
		r := runners[name]
		goSafe("source "+name, func() { r.Run(ctx) })
	}
	runner := &job.Runner{
		Env:    job.Env{Claude: *cfg.Review.Claude, CLIVersion: cli.Version, Guard: guardBin},
		Config: cfg, Journal: j, StateDir: stateDir, Token: token, Producer: inbox.Engine,
		Fixes: true, GitHub: github.NewClient(github.DefaultAPIURL, token, "vidan/"+version),
	}
	slots := make(chan struct{}, cfg.MaxConcurrentRuns)
	fixSlots := make(chan struct{}, 1) // one fix at a time, across pipelines
	for _, p := range cfg.Pipelines {
		w := &job.Worker{Pipeline: p, Runner: runner, Latest: runners[p.Source].Latest, ItemsDir: itemsDir, Slots: slots,
			FixSlots: fixSlots, Log: log}
		goSafe("pipeline "+p.Name, func() { w.Run(ctx) })
	}
	names := make([]string, len(cfg.Pipelines))
	for i, p := range cfg.Pipelines {
		names[i] = p.Name + " (" + p.Deliver + ")"
	}
	log.Info("pipelines started", "pipelines", strings.Join(names, ", "), "sources", strings.Join(slices.Sorted(maps.Keys(runners)), ","),
		"max_concurrent_runs", cfg.MaxConcurrentRuns)
	return wg.Wait, nil
}
