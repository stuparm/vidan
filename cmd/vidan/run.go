package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/asks"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/oneshot"
	"github.com/stuparm/vidan/internal/poller"
	"github.com/stuparm/vidan/internal/post"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/scheduler"
)

// runDaemon watches GitHub until it receives SIGINT or SIGTERM. Discovery
// (search) and tracking (GraphQL) run on their own schedules and spend
// separate rate-limit budgets, so a rate limit delays only its own activity.
// Reviews run within the tick that follows a tracking pass, one at a time,
// and the passes wait for them. After each tick, the reviews it ran of a
// repository with review.post are posted as comments (package post).
//
// The first signal stops a review in progress (it is recorded as abandoned
// and its worktree removed) and then vidan; a second one kills it at once.
func runDaemon(ctx context.Context, args []string, log *slog.Logger) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	once := flags.Bool("once", false, "run one discovery pass, one tracking pass and one review tick, poll each source once (no pipeline job), then exit")
	if err := flags.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // the next signal is not caught: it kills
	}()

	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	// Every reviewed repository's skills must load before anything else runs.
	sets, err := skillSets(cfg)
	if err != nil {
		return err
	}
	// Only one daemon schedules: a second one would abandon the run the
	// first is reviewing and review its head again.
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	unlock, err := lockDaemon(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	if cfg.Review.Reviewer == config.ReviewerClaude {
		if err := preflight(ctx, cfg); err != nil {
			return err
		}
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
	// From here on, every error the daemon logs is also a vidan.error
	// notification: something in vidan itself went wrong.
	log = slog.New(inbox.NewErrorHandler(log.Handler(), j))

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

	// me is the token's account, read by recordViewer below.
	var me string

	// Posting: each repository's cursor is set before any review runs.
	var poster *post.Daemon
	if err := post.StartCursors(ctx, j, cfg.GitHub.RepoNames(), cfg.GitHub.Posting()); err != nil {
		return err
	}
	if posting := cfg.GitHub.Posting(); len(posting) > 0 {
		poster = &post.Daemon{GitHub: gh, Journal: j, Repos: posting, Reviewer: config.ReviewerClaude,
			Header: cfg.Review.CommentHeader, StateDir: stateDir, Log: log}
		log.Info("reviews are posted as comments", "repos", strings.Join(posting, ","))
	}
	// Notifications: the notifier turns the facts recorded since its last
	// pass (runs that ended, reviews posted) into notifications in the inbox.
	// A first start begins at the journal's end, so the past never notifies.
	if err := inbox.StartCursor(ctx, j); err != nil {
		return err
	}
	if _, err := inbox.ClearDaemonNotes(ctx, j, time.Now()); err != nil {
		return err
	}
	notifier := &inbox.Notifier{Journal: j, Log: log}
	// notify adds what the daemon itself must tell; key, when set, makes it
	// once per daemon run.
	started := time.Now().UTC().Format(time.RFC3339Nano)
	notify := func(n inbox.Notification, key string) {
		if key != "" {
			n.Key = "daemon:" + started + ":" + key
		}
		if _, _, err := inbox.Add(context.WithoutCancel(ctx), j, n, inbox.Engine, time.Now()); err != nil {
			log.Error("a notification could not be added to the inbox", "kind", n.Kind, "err", err)
		}
	}
	newerTold := false
	// postPass posts the reviews due; it runs after every tick, also after
	// a halt and when tracking failed, since it reads each pull request itself.
	// The notifier runs after it, so that it sees the comments just posted.
	postPass := func() {
		if poster != nil && ctx.Err() == nil {
			if err := poster.Pass(ctx, me); err != nil && ctx.Err() == nil {
				log.Error("posting pass failed", "err", err)
				// A newer vidan (such as a newer vidan watch) rebuilt the
				// review tables: posting stops until this daemon restarts.
				if errors.Is(err, reviews.ErrNewer) && !newerTold {
					newerTold = true
					notify(inbox.Notification{Kind: inbox.KindVidan, Title: "restart vidan run: a newer vidan rebuilt the review tables",
						Body: err.Error() + "\n\nReviews are not posted until vidan run restarts on the newer version."}, "")
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if n, err := notifier.Pass(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Error("notification pass failed", "err", err)
		} else if n > 0 {
			log.Info("notifications added", "count", n)
		}
	}

	// The account the token belongs to is kept in the journal, so that the
	// review queue knows who "@me" is. Until it is read, discovery retries.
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
		var reviewer scheduler.Reviewer = scheduler.Noop{}
		if cfg.Review.Reviewer == config.ReviewerClaude {
			guardBin, err := selfPath()
			if err != nil {
				return err
			}
			reviewer = &oneshot.Daemon{Config: cfg, GitHub: gh, Token: token, StateDir: stateDir, Version: version, Sets: sets, Guard: guardBin}
		}
		newID := func(repo string, pr int, head string, at time.Time) string { return oneshot.RunID(at, repo, pr, head) }
		sched = scheduler.New(j, reviewer, scheduler.Settings{
			Budget: scheduler.Budget{Count: count, Interval: time.Duration(cfg.Review.ReviewInterval)},
			Quiet:  time.Duration(cfg.Review.Quiet),
		}, map[string]string{"vidan": version}, gh.Now, newID, log)
		if err := scheduler.SaveSettings(ctx, j, sched.Settings()); err != nil {
			return err
		}
		s := sched.Settings()
		attrs := []any{"reviewer", s.Reviewer, "review_count", s.Budget.Count,
			"review_interval", cfg.Review.ReviewInterval.String(), "quiet", cfg.Review.Quiet.String()}
		if cfg.Review.Reviewer == config.ReviewerClaude && count > 0 {
			perReview := cfg.Review.Claude.MaxBudgetUSD
			if bp := cfg.Review.BugPass; bp != nil {
				perReview += bp.MaxBudgetUSD // the bug pass has its own budget
			}
			attrs = append(attrs, "worst_case", fmt.Sprintf("at most %d reviews per %s, up to $%.2f",
				count, cfg.Review.ReviewInterval, float64(count)*perReview))
		}
		log.Info("reviews scheduled", attrs...)
	}
	// Review asks: the asks a source's items made are accepted in this loop,
	// before tracking, since accepting one may start tracking its pull
	// request (docs/asks.md).
	var asker *asks.Consumer
	if cfg.Review.Asks != nil {
		if sched == nil {
			log.Warn("review.asks is set but no reviews are scheduled (review.review_count): asks are not accepted")
		} else {
			repos := map[string]string{}
			for name, r := range cfg.GitHub.Repos {
				if r.Review != nil {
					repos[strings.ToLower(name)] = name
				}
			}
			asker = &asks.Consumer{Journal: j, Poller: p, Repos: repos, Reviewer: sched.Settings().Reviewer, Now: gh.Now, Log: log}
			log.Info("review asks accepted from a source", "source", cfg.Review.Asks.Source)
		}
	}
	askPass := func() {
		if asker == nil || ctx.Err() != nil {
			return
		}
		n, err := asker.Pass(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn("review asks pass stopped; the next pass goes on from there", "accepted", n, "err", err)
		case n > 0:
			log.Info("review asks accepted", "count", n)
		}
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
		if res.Blocked != nil {
			// Once per reason and daemon run: it is checked again every tick.
			sum := sha256.Sum256([]byte(res.Blocked.Error()))
			notify(inbox.Notification{Kind: inbox.KindReviewsBlocked, Title: "reviews blocked: " + res.Blocked.Error(),
				Body: res.Blocked.Error() + "\n\nNo review starts until this is fixed; vidan checks again every tick."},
				"blocked:"+hex.EncodeToString(sum[:8]))
		}
		if err == nil && sched.Halted() != nil {
			err = sched.Halted() // the tick that halts returns no error
		}
		if res.Abandoned > 0 {
			log.Warn("open review runs finished as abandoned", "runs", res.Abandoned)
		}
		if r := res.Run; r != nil {
			attrs := []any{"pr", fmt.Sprintf("%s#%d", r.Repo, r.PR), "head", r.Head, "reviewer", r.Reviewer, "run", r.ID,
				"status", res.Status, "runs_in_window", res.Plan.RunsInWindow + 1, "review_count", sched.Settings().Budget.Count}
			if o := res.Outcome; o != nil {
				f := o.Finished
				attrs = append(attrs, "error_kind", f.ErrorKind, "error", f.Error, "findings", len(o.Findings),
					"turns", f.Turns, "cost_usd", f.CostUSD, "duration", (time.Duration(f.DurationMS) * time.Millisecond).Round(time.Second).String())
			}
			log.Info("review run", attrs...)
		}
		if errors.Is(err, scheduler.ErrHalted) {
			log.Error("reviews halted: no review starts until vidan restarts; discovery and tracking go on", "err", err)
			sched = nil
			reason := strings.TrimPrefix(err.Error(), scheduler.ErrHalted.Error()+": ")
			notify(inbox.Notification{Kind: inbox.KindReviewsHalted, Title: "reviews halted: " + reason,
				Body: err.Error() + "\n\nNo review starts until vidan restarts; discovery and tracking go on."}, "halted")
			return nil
		}
		return err
	}

	// The pipeline lane starts after the last setup that can fail, and is
	// waited for before the journal closes (defers run last first).
	waitPipelines, err := startPipelines(ctx, cfg, j, stateDir, token, log, *once)
	if err != nil && !*once {
		return err
	}
	defer waitPipelines()

	if *once {
		// One pass each, for cron or a manual check: a failed pass is the
		// command's error, and main reports it.
		var errs []error
		if err != nil {
			errs = append(errs, err) // a source poll
		}
		if err := recordViewer(); err != nil {
			errs = append(errs, err)
		}
		discovered, err := p.Discover(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("discovery pass (found %d, new %d): %w", discovered.Found, discovered.New, err))
		} else {
			log.Info("discovery pass", "found", discovered.Found, "new", discovered.New)
		}
		askPass()
		tracked, trackErr := p.Track(ctx)
		if trackErr != nil {
			errs = append(errs, fmt.Errorf("tracking pass (tracked %d, events %d): %w", tracked.Tracked, tracked.Events, trackErr))
		} else {
			logTracking(log, tracked)
		}
		if err := tick(trackErr); err != nil {
			errs = append(errs, fmt.Errorf("review tick: %w", err))
		}
		postPass()
		return errors.Join(errs...)
	}

	stopped := func() error {
		log.Info("vidan stopped")
		return nil
	}
	// A pass that got no answer from GitHub is a warning, not vidan's error:
	// a laptop asleep wakes now and then without a network. Only an outage
	// of the machine awake is told, and cleared when GitHub answers.
	outage := &poller.Outage{Journal: j, Log: log,
		Gap: min(time.Duration(cfg.GitHub.DiscoverEvery), time.Duration(cfg.GitHub.TrackEvery)) + 4*time.Minute}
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
				logFailedPass(log, outage.Pass(ctx, poller.DiscoveryPass, err, time.Now()), "discovery pass failed", "found", res.Found, "new", res.New, "err", err)
			} else {
				outage.Pass(ctx, poller.DiscoveryPass, nil, time.Now())
				log.Info("discovery pass", "found", res.Found, "new", res.New)
			}
			nextDiscover = time.Now().Add(delay(cfg.GitHub.DiscoverEvery, err))
		}
		if !time.Now().Before(nextTrack) {
			askPass()
			res, err := p.Track(ctx)
			if ctx.Err() != nil {
				return stopped()
			}
			if err != nil {
				logFailedPass(log, outage.Pass(ctx, poller.TrackingPass, err, time.Now()), "tracking pass failed", "tracked", res.Tracked, "events", res.Events, "err", err)
			} else {
				outage.Pass(ctx, poller.TrackingPass, nil, time.Now())
				logTracking(log, res)
			}
			nextTrack = time.Now().Add(delay(cfg.GitHub.TrackEvery, err))
			if tickErr := tick(err); tickErr != nil {
				if ctx.Err() != nil {
					return stopped()
				}
				log.Error("review tick failed", "err", tickErr)
			}
			postPass()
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

// logFailedPass logs a discovery or tracking pass that failed: a warning
// when GitHub did not answer (noAnswer, from poller.Outage.Pass), an error
// otherwise, which is also a vidan.error notification.
func logFailedPass(log *slog.Logger, noAnswer bool, msg string, attrs ...any) {
	if noAnswer {
		log.Warn(msg+": GitHub did not answer", attrs...)
		return
	}
	log.Error(msg, attrs...)
}

func logTracking(log *slog.Logger, res poller.TrackResult) {
	log.Info("tracking pass", "tracked", res.Tracked, "events", res.Events, "closed", res.Closed,
		"unwatched", res.Unwatched, "graphql_cost", res.Cost, "graphql_remaining", res.Remaining)
}

// preflight checks, before the daemon reviews with Claude, what every
// reviewed repository's review needs and the CLI; any problem refuses the
// start, so that a broken environment cannot fail every review.
func preflight(ctx context.Context, cfg config.Config) error {
	var problems []string
	for _, name := range cfg.GitHub.RepoNames() {
		r := cfg.GitHub.Repos[name]
		if r.Review == nil {
			continue
		}
		for _, p := range oneshot.CheckRepo(ctx, cfg, name, r, r.Review.Skills).Problems {
			problems = append(problems, name+": "+p)
		}
	}
	problems = append(problems, oneshot.CheckCLI(ctx, *cfg.Review.Claude).Problems...)
	if stateDir, err := config.StateDir(); err != nil {
		problems = append(problems, err.Error())
	} else {
		problems = append(problems, oneshot.CheckHost(stateDir)...)
	}
	if len(problems) > 0 {
		return fmt.Errorf("vidan cannot review with claude:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

// lockDaemon takes the daemon's lock in the state directory, without
// waiting, and returns its release. The kernel releases the lock when the
// process dies.
func lockDaemon(stateDir string) (func(), error) {
	path := filepath.Join(stateDir, "run.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another vidan run is running (it holds %s)", path)
		}
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}
