package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/source"
)

var t0 = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

// pipe is a pipeline of the source "alerts" with the defaults config.Load
// gives, changed by mods.
func pipe(name string, mods ...func(*config.Pipeline)) config.Pipeline {
	p := config.Pipeline{
		Name: name, Source: "alerts", Deliver: "dry",
		Cooldown: config.Span(30 * time.Minute), MaxAge: config.Span(30 * time.Minute), MaxQueueAge: config.Span(30 * time.Minute),
		Budget: config.PipelineBudget{Count: 60, Interval: config.Span(24 * time.Hour)},
		Notes:  config.Notes{Count: 20, Interval: config.Span(24 * time.Hour)},
	}
	for _, m := range mods {
		m(&p)
	}
	return p
}

// rule is a label rule named like config.Load names it: by its first label.
func rule(labels []string, values ...string) config.LabelRule {
	return config.LabelRule{Name: labels[0], Labels: labels, Values: values}
}

func match(r ...config.LabelRule) func(*config.Pipeline) {
	return func(p *config.Pipeline) { p.Match = r }
}

func only(r ...config.LabelRule) func(*config.Pipeline) {
	return func(p *config.Pipeline) { p.Only = r }
}

// it is one item of a source answer, as JSON: labels are name, value pairs.
func it(key, group string, started time.Time, labels ...string) string {
	return itv(key, "", group, started, labels...)
}

func itv(key, version, group string, started time.Time, labels ...string) string {
	l := map[string]string{}
	for i := 0; i+1 < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	b, _ := json.Marshal(map[string]any{
		"key": key, "version": version, "group": group, "occurred_at": started.UTC().Format(time.RFC3339Nano),
		"labels": l, "brief": "brief " + key,
	})
	return string(b)
}

// harness runs a source.Runner with a Decider on a scratch journal; the
// source answers what the test last set, and the clock is the test's.
type harness struct {
	t   *testing.T
	j   *journal.Journal
	r   *source.Runner
	d   *Decider
	out string
	now time.Time
	all []event.Event // every decision inserted so far
}

func newHarness(t *testing.T, pipelines ...config.Pipeline) *harness {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat \"$OUT/answer\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(context.Background(), filepath.Join(dir, "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	h := &harness{t: t, j: j, out: dir, now: t0}
	src := config.Source{Exec: []string{path}, Every: config.Span(time.Minute), Timeout: config.Span(5 * time.Second),
		Env: map[string]string{"OUT": dir}}
	h.d = &Decider{Source: "alerts", Pipelines: pipelines, Journal: j}
	h.r = &source.Runner{Name: "alerts", Source: src, Journal: j, ItemsDir: filepath.Join(dir, "items"),
		Now: func() time.Time { return h.now }, Decide: h.d.Decide, Recorded: h.d.Recorded}
	return h
}

// restart replaces the runner's Decider and item state, as a new daemon
// would have them.
func (h *harness) restart(pipelines ...config.Pipeline) {
	h.d = &Decider{Source: "alerts", Pipelines: pipelines, Journal: h.j}
	r := &source.Runner{Name: "alerts", Source: h.r.Source, Journal: h.j, ItemsDir: h.r.ItemsDir,
		Now: func() time.Time { return h.now }, Decide: h.d.Decide, Recorded: h.d.Recorded}
	h.r = r
}

// at sets the clock to t0 + d.
func (h *harness) at(d time.Duration) *harness {
	h.now = t0.Add(d)
	return h
}

// poll polls once with the items as the answer and returns the decisions
// the batch inserted, described by describe, joined by "; ".
func (h *harness) poll(items ...string) string {
	h.t.Helper()
	got, err := h.pollErr(items...)
	if err != nil {
		h.t.Fatalf("poll at %s: %v", h.now.Sub(t0), err)
	}
	return got
}

func (h *harness) pollErr(items ...string) (string, error) {
	h.t.Helper()
	body := `{"complete":true,"cursor":"c","items":[` + strings.Join(items, ",") + `]}`
	if err := os.WriteFile(filepath.Join(h.out, "answer"), []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
	before := h.lastSeq()
	_, err := h.r.Poll(context.Background())
	evs, rerr := h.j.Read(context.Background(), journal.Query{AfterSeq: before,
		Types: append(slices.Clone(jobTypes), event.TypeNotificationCreated)})
	if rerr != nil {
		h.t.Fatal(rerr)
	}
	h.all = append(h.all, evs...)
	var s []string
	for _, e := range evs {
		s = append(s, describe(e))
	}
	return strings.Join(s, "; "), err
}

func (h *harness) lastSeq() int64 {
	evs, err := h.j.Read(context.Background(), journal.Query{})
	if err != nil || len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

// describe says what a decision is in a few words: "queue triage G a b
// [chronic] [of]", "skip seeded [kind] G a b", "cancel triage G", "note
// <kind>".
func describe(e event.Event) string {
	var p struct {
		Group   string          `json:"group"`
		Kind    string          `json:"kind"`
		Reason  string          `json:"reason"`
		Chronic bool            `json:"chronic"`
		Of      string          `json:"of"`
		Items   []event.JobItem `json:"items"`
	}
	json.Unmarshal(e.Data, &p)
	var keys []string
	for _, it := range p.Items {
		keys = append(keys, it.Key)
	}
	switch e.Type {
	case event.TypeJobQueued:
		s := "queue " + p.Kind + " " + p.Group + " " + strings.Join(keys, " ")
		if p.Chronic {
			s += " chronic"
		}
		if p.Of != "" {
			s += " of"
		}
		return s
	case event.TypeJobSkipped:
		s := "skip " + p.Reason + " "
		if p.Kind != "" {
			s += p.Kind + " "
		}
		return s + p.Group + " " + strings.Join(keys, " ")
	case event.TypeJobFinished:
		return "cancel " + p.Kind + " " + p.Group
	case event.TypeNotificationCreated:
		var n event.NotificationCreated
		json.Unmarshal(e.Data, &n)
		return "note " + n.Kind
	}
	return string(e.Type)
}

// queued returns the jobs queued so far of kind and group, oldest first.
func (h *harness) queued(kind, group string) []event.Event {
	var out []event.Event
	for _, e := range h.all {
		var p event.JobQueued
		if e.Type == event.TypeJobQueued && json.Unmarshal(e.Data, &p) == nil && p.Kind == kind && p.Group == group {
			out = append(out, e)
		}
	}
	return out
}

// worker writes a job event as a worker or the command line would.
func (h *harness) worker(typ event.Type, job string, n int, src event.Source, payload any) {
	h.t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		h.t.Fatal(err)
	}
	e := event.Event{DedupKey: event.JobKey(job, n), Type: typ, SchemaVersion: event.SchemaVersion(typ), OccurredAt: h.now,
		Subject: event.Subject{Job: job}, Source: src, Actor: "vidan", Agent: event.AgentVidan, Data: data}
	if src == event.SourceCLI {
		e.Actor, e.Agent = "me", event.AgentHuman
	}
	if _, err := h.j.Append(context.Background(), e); err != nil {
		h.t.Fatal(err)
	}
}

// start and finish run a queued job as the worker would.
func (h *harness) start(q event.Event) {
	var p event.JobQueued
	json.Unmarshal(q.Data, &p)
	h.worker(event.TypeJobStarted, q.Subject.Job, p.N+1, event.SourceEngine,
		event.JobStarted{N: p.N + 1, Pipeline: p.Pipeline, Group: p.Group, Kind: p.Kind, Attempt: 1})
}

func (h *harness) finish(q event.Event) {
	var p event.JobQueued
	json.Unmarshal(q.Data, &p)
	h.worker(event.TypeJobFinished, q.Subject.Job, p.N+2, event.SourceEngine,
		event.JobFinished{N: p.N + 2, Pipeline: p.Pipeline, Group: p.Group, Kind: p.Kind, Status: event.JobDone})
}

func want(t *testing.T, step, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got  %q\n want %q", step, got, want)
	}
}
