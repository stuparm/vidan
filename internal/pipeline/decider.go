package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/source"
)

// Load folds the journal's job events into the Policy of the source's
// pipelines.
func Load(ctx context.Context, j *journal.Journal, sourceName string, pipelines []config.Pipeline) (*Policy, error) {
	p := New(sourceName, pipelines)
	if err := p.Update(ctx, j); err != nil {
		return nil, err
	}
	// A job's other events (its stages, deliveries, fix) are numbered with
	// its job events: Abandon must number past them all, or its job.finished
	// would share a stage's key, be dropped, and leave the group open.
	evs, err := j.Read(ctx, journal.Query{Types: numberedTypes})
	if err != nil {
		return nil, fmt.Errorf("pipeline policy: read the journal: %w", err)
	}
	for _, e := range evs {
		if jb := p.jobs[e.Subject.Job]; jb != nil {
			var d struct {
				N int `json:"n"`
			}
			if json.Unmarshal(e.Data, &d) == nil {
				jb.n = max(jb.n, d.N)
			}
		}
	}
	return p, nil
}

// numberedTypes are a job's events besides its job events.
var numberedTypes = []event.Type{event.TypeStageFinished, event.TypeDeliveryStarted, event.TypeDeliveryFinished,
	event.TypeFixPushed, event.TypeFixStarted, event.TypeFixFinished}

// Update folds the job events recorded since the last Update, and reads the
// cursors of the pipelines that have none yet. On an error p is behind the
// journal: read it again with Load.
func (p *Policy) Update(ctx context.Context, j *journal.Journal) error {
	evs, err := j.Read(ctx, journal.Query{AfterSeq: p.lastSeq, Types: jobTypes})
	if err != nil {
		return fmt.Errorf("pipeline policy: read the journal: %w", err)
	}
	for _, e := range evs {
		if err := p.Apply(e); err != nil {
			return err
		}
		p.lastSeq = e.Seq
	}
	for name := range p.byName {
		if p.started[name] {
			continue
		}
		_, ok, err := j.Cursor(ctx, CursorKey(name))
		if err != nil {
			return fmt.Errorf("pipeline policy: read the cursor of %s: %w", name, err)
		}
		p.started[name] = ok
	}
	return nil
}

// Decider decides for a source.Runner (its Decide and Recorded): before each
// decision it folds what the journal recorded since the last, and after the
// poll's batch is written it checks that every job it queued was inserted.
// Like the Runner, it is not safe for concurrent use.
type Decider struct {
	Source    string
	Pipelines []config.Pipeline
	Journal   *journal.Journal
	Log       *slog.Logger

	policy   *Policy // nil until loaded, and again after an error
	mustLand []string
}

// Decide is the Runner's Decide.
func (d *Decider) Decide(ctx context.Context, res source.Result) (journal.Batch, error) {
	d.mustLand = nil
	if d.policy == nil {
		d.policy = New(d.Source, d.Pipelines)
	}
	if err := d.policy.Update(ctx, d.Journal); err != nil {
		d.policy = nil
		return journal.Batch{}, err
	}
	dec, err := d.policy.Decide(res)
	if err != nil {
		return journal.Batch{}, fmt.Errorf("pipeline policy: %w", err)
	}
	d.mustLand = dec.MustLand
	return journal.Batch{Events: dec.Events, Cursors: dec.Cursors}, nil
}

// Recorded is the Runner's Recorded: it logs the decisions the batch
// inserted, and an error for a queued job the journal did not insert.
func (d *Decider) Recorded(inserted []event.Event) {
	got := make(map[string]bool, len(inserted))
	for _, e := range inserted {
		got[e.DedupKey] = true
		if e.Source != event.SourceEngine {
			continue
		}
		var p struct {
			Pipeline string `json:"pipeline"`
			Group    string `json:"group"`
			Kind     string `json:"kind"`
			Reason   string `json:"reason"`
			Chronic  bool   `json:"chronic"`
			Status   string `json:"status"`
		}
		json.Unmarshal(e.Data, &p)
		switch e.Type {
		case event.TypeJobQueued:
			d.log().Info("job queued", "pipeline", p.Pipeline, "group", p.Group, "kind", p.Kind, "chronic", p.Chronic, "job", e.Subject.Job)
		case event.TypeJobSkipped:
			d.log().Info("job skipped", "pipeline", p.Pipeline, "group", p.Group, "kind", p.Kind, "reason", p.Reason)
		case event.TypeJobFinished:
			d.log().Info("job cancelled", "pipeline", p.Pipeline, "group", p.Group, "kind", p.Kind, "job", e.Subject.Job)
		case event.TypeNotificationCreated:
			d.log().Warn("pipeline over budget", "source", d.Source)
		}
	}
	for _, key := range d.mustLand {
		if !got[key] {
			d.log().Error("a queued job was not recorded: the journal already held its key", "source", d.Source, "dedup_key", key)
		}
	}
	d.mustLand = nil
}

func (d *Decider) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.New(slog.DiscardHandler)
}
