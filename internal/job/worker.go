package job

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/pipeline"
	"github.com/stuparm/vidan/internal/source"
)

// Worker runs one pipeline's queued jobs, the longest waiting first, one at
// a time. It reads the queue with a Policy of its own (the source runner's
// stays on that runner's goroutine).
type Worker struct {
	Pipeline config.Pipeline
	Runner   *Runner // with the engine as its producer
	// Latest is the source runner's last poll: a job takes the data of its
	// items still there from it, so a job queued a while ago, or a chronic
	// one, reads the alerts as they are now.
	Latest func() ([]source.Item, time.Time, bool)
	// Gone says whether an item the latest poll does not have is gone
	// (source.Runner.Gone): one it could not read this time is not. Nil:
	// every item it does not have is.
	Gone     func(key string) bool
	ItemsDir string
	// Slots caps the jobs running at once across workers
	// (max_concurrent_runs): a worker holds one while its job runs.
	Slots chan struct{}
	// FixSlots, shared by every worker, lets one fix run at a time; nil:
	// no limit besides Slots.
	FixSlots chan struct{}
	Every    time.Duration // how often to look at the queue
	Log      *slog.Logger

	policy *pipeline.Policy
	fixes  chan *FixHandover // the fix lane's backlog; nil: fixes do not run
}

// fixBacklog bounds the delivered triages waiting for their fix: one more
// is recorded as skipped rather than waiting longer.
const fixBacklog = 2

// Run runs jobs until ctx ends. A job in progress when it ends is stopped
// and recorded (Runner.Run).
func (w *Worker) Run(ctx context.Context) {
	every := w.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	if w.Pipeline.Fix != nil && w.Runner.Fixes {
		// The fix lane: a delivered triage's fix runs there, so the next
		// triage never waits behind it. Run returns once it recorded its end.
		w.fixes = make(chan *FixHandover, fixBacklog)
		done := make(chan struct{})
		go w.fixLane(ctx, done)
		defer func() { <-done }()
	}
	for ctx.Err() == nil {
		ran, err := w.Next(ctx)
		if err != nil && ctx.Err() == nil {
			w.log().Error("pipeline worker", "pipeline", w.Pipeline.Name, "err", err)
		}
		if ran && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

// Next runs the longest waiting job of the pipeline, if there is one, and
// reports whether it took one.
func (w *Worker) Next(ctx context.Context) (ran bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			w.policy = nil
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	if w.policy == nil {
		w.policy = pipeline.New(w.Pipeline.Source, []config.Pipeline{w.Pipeline})
	}
	if err := w.policy.Update(ctx, w.Runner.Journal); err != nil {
		w.policy = nil
		return false, err
	}
	waiting := w.policy.Waiting(w.Pipeline.Name)
	if len(waiting) == 0 {
		return false, nil
	}
	q := waiting[0]
	select {
	case w.Slots <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-w.Slots }()

	n := q.N + 1
	inserted, err := w.Runner.writeInserted(ctx, event.TypeJobStarted, q.ID, n, event.JobStarted{
		N: n, Pipeline: q.Pipeline, Group: q.Group, Kind: q.Kind, Attempt: 1,
		Versions: map[string]string{"claude": w.Runner.Env.CLIVersion},
	})
	if err != nil {
		return true, err
	}
	if !inserted {
		w.log().Warn("a job's start was recorded by another writer: not running it", "job", q.ID)
		return true, nil
	}
	n++
	items, err := w.items(ctx, q.Items)
	if err != nil {
		_ = w.Runner.write(context.WithoutCancel(ctx), event.TypeJobFinished, q.ID, n, event.JobFinished{
			N: n, Pipeline: q.Pipeline, Group: q.Group, Kind: q.Kind, Status: event.JobFailed,
			ErrorKind: event.ErrorVidan, ErrorClass: event.ClassEngine, Error: err.Error(),
		})
		return true, err
	}
	w.log().Info("job started", "pipeline", q.Pipeline, "group", q.Group, "job", q.ID, "kind", q.Kind, "chronic", q.Chronic)
	jb := Job{ID: q.ID, Pipeline: w.Pipeline, Group: q.Group, Kind: q.Kind, Chronic: q.Chronic, Items: items, Of: q.Of, Reason: q.Reason}
	if len(items) > 0 {
		jb.Taken = w.taken(items[0].Key)
	}
	run := w.Runner.Run
	if q.Kind != event.JobTriage {
		run = w.Runner.RunNote
	}
	out, err := run(ctx, jb, n)
	if out.Fix != nil {
		w.handOver(ctx, out.Fix)
	}
	if err != nil {
		return true, err
	}
	attrs := []any{"pipeline", q.Pipeline, "group", q.Group, "job", q.ID, "status", out.Status, "cost_usd", out.CostUSD,
		"delivery", out.Delivered.Status, "url", out.Delivered.URL, "report", out.Report}
	if out.Investigation != nil {
		attrs = append(attrs, "verdict", out.Investigation.Verdict, "confidence", out.Investigation.Confidence)
	}
	if out.Err != nil {
		attrs = append(attrs, "err", out.Err)
	}
	w.log().Info("job finished", attrs...)
	if out.Status == event.JobFailed && out.ErrorClass == event.ClassEngine {
		// vidan's own failure, not the model's or the network's.
		w.log().Error("vidan failed a pipeline job", "pipeline", q.Pipeline, "group", q.Group, "job", q.ID, "err", out.Err)
	}
	return true, nil
}

// taken is a job's re-check for a pipeline that claims its items (nil for
// one that does not): the item named key is taken when the latest poll has
// the source holding it for someone else, or says it is gone (closed). An
// item the poll could not read is not. Before any poll nothing is known.
func (w *Worker) taken(key string) func() string {
	if w.Pipeline.Claim == nil || w.Latest == nil {
		return nil
	}
	return func() string {
		items, _, ok := w.Latest()
		if !ok {
			return ""
		}
		i := slices.IndexFunc(items, func(it source.Item) bool { return it.Key == key })
		switch {
		case i < 0 && w.Gone != nil && !w.Gone(key):
			return ""
		case i < 0:
			return "the source no longer reports it"
		case items[i].Skip != "":
			return items[i].Skip
		}
		return ""
	}
}

// items are a job's items with their data: as the latest poll has them for
// those still there; for the others, as their recorded event has them, ended
// when the item went. A source may leave out the data of an item whose
// version it sent before (vidan writes nothing for it): such an item takes
// the data of its last recorded event of that version.
func (w *Worker) items(ctx context.Context, jobItems []event.JobItem) ([]source.Item, error) {
	latest := map[string]source.Item{}
	if w.Latest != nil {
		if items, _, ok := w.Latest(); ok {
			for _, it := range items {
				latest[it.Key] = it
			}
		}
	}
	var missing []event.JobItem
	var out []source.Item
	var noData []int // the latest items in out without data
	for _, ji := range jobItems {
		if it, ok := latest[ji.Key]; ok {
			if it.Data == nil {
				noData = append(noData, len(out))
			}
			out = append(out, it)
			continue
		}
		missing = append(missing, ji)
	}
	if len(missing) == 0 && len(noData) == 0 {
		return out, nil
	}
	evs, err := w.Runner.Journal.Read(ctx, journal.Query{Types: []event.Type{event.TypeItemSeen, event.TypeItemChanged, event.TypeItemGone}})
	if err != nil {
		return nil, err
	}
	src := event.TriggerSource(w.Pipeline.Source)
	for _, i := range noData {
		ref := event.ItemRef(w.Pipeline.Source, out[i].Key)
		for _, e := range evs {
			if e.Source != src || e.Subject.Item != ref || e.Type == event.TypeItemGone {
				continue
			}
			var p event.Item
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return nil, err
			}
			if p.Version != out[i].Version || p.DataSHA == "" {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(w.ItemsDir, p.DataSHA+".json")); err == nil {
				out[i].Data = b // the last event of the version wins
			}
		}
	}
	for _, ji := range missing {
		ref := event.ItemRef(w.Pipeline.Source, ji.Key)
		var it *source.Item
		var gone *time.Time
		for _, e := range evs {
			if e.Source != src || e.Subject.Item != ref {
				continue
			}
			var p event.Item
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return nil, err
			}
			switch {
			case e.Type == event.TypeItemGone && it != nil:
				at := e.OccurredAt
				gone = &at
			case e.Type != event.TypeItemGone && p.N <= ji.N:
				it = &source.Item{Key: p.Key, Version: p.Version, Group: p.Group, Title: p.Title, URL: p.URL, OccurredAt: p.OccurredAt,
					EndedAt: p.EndedAt, Labels: p.Labels, Tags: p.Tags, Brief: p.Brief, Skip: p.Skip, HeldBy: p.HeldBy}
				gone = nil
				if p.DataSHA != "" {
					if b, err := os.ReadFile(filepath.Join(w.ItemsDir, p.DataSHA+".json")); err == nil {
						it.Data = b
					}
				}
			}
		}
		if it == nil {
			// Never recorded (an on-demand item): what the job recorded.
			it = &source.Item{Key: ji.Key, Version: ji.Version, OccurredAt: ji.OccurredAt, EndedAt: ji.EndedAt}
		}
		if it.EndedAt == nil && gone != nil {
			it.EndedAt = gone
		}
		out = append(out, *it)
	}
	return out, nil
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.New(slog.DiscardHandler)
}

// handOver queues a delivered triage's fix in the lane; a full lane, or
// none, ends the fix as skipped. A fix that runs no session (h.Skip) only
// posts its line: that runs here, on the job's run slot, so it never takes
// the lane's place or its fix slot from a fix that runs.
func (w *Worker) handOver(ctx context.Context, h *FixHandover) {
	if w.fixes == nil {
		w.Runner.DropFix(ctx, h, "fixes do not run here", false)
		return
	}
	if h.Skip != "" {
		out := w.Runner.RunFixLine(ctx, h)
		w.log().Info("fix skipped", "pipeline", w.Pipeline.Name, "group", h.Job.Group, "job", h.Job.ID, "reason", out.Reason)
		return
	}
	select {
	case w.fixes <- h:
	default:
		w.Runner.DropFix(ctx, h, "the fix lane was busy", true)
		w.log().Info("fix skipped: the lane is busy", "pipeline", w.Pipeline.Name, "job", h.Job.ID)
	}
}

// fixLane runs the handed-over fixes one at a time until ctx ends, then
// ends those still waiting, and closes done.
func (w *Worker) fixLane(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case h := <-w.fixes:
					w.Runner.DropFix(ctx, h, "the daemon stopped before the fix started", false)
				default:
					return
				}
			}
		case h := <-w.fixes:
			w.runFix(ctx, h)
		}
	}
}

// runFix runs one fix with a fix slot and a run slot.
func (w *Worker) runFix(ctx context.Context, h *FixHandover) {
	defer func() {
		if p := recover(); p != nil {
			w.log().Error("a fix panicked", "pipeline", w.Pipeline.Name, "job", h.Job.ID, "panic", p)
		}
	}()
	for _, slots := range []chan struct{}{w.FixSlots, w.Slots} {
		if slots == nil {
			continue
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			w.Runner.DropFix(ctx, h, "the daemon stopped before the fix started", false)
			return
		}
	}
	w.log().Info("fix started", "pipeline", w.Pipeline.Name, "group", h.Job.Group, "job", h.Job.ID)
	out := w.Runner.RunFixLine(ctx, h)
	w.log().Info("fix finished", "pipeline", w.Pipeline.Name, "group", h.Job.Group, "job", h.Job.ID, "status", out.Status,
		"reason", out.Reason, "branch", out.Branch, "url", out.URL, "cost_usd", out.CostUSD)
}
