// Package pipeline decides what vidan does with the items a source reports:
// which pipeline takes an item, and whether its group gets a job now (an
// investigation, or a short note), waits for its cooldown, or is left alone.
//
// The decisions are a pure function of the journal's job events (the
// Policy, a fold over them) and one poll's answer (Decide). They are written
// in the poll's own batch, so an item is never recorded without the decision
// it caused. Decide changes nothing in the Policy: what a batch wrote is read
// back from the journal before the next decision (Update), so a decision the
// journal dropped is never assumed to have been made.
package pipeline

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/source"
)

// MaxQueue is how many jobs, notes included, may wait in a pipeline's queue.
const MaxQueue = 20

// KindOverBudget is the inbox kind of the note that a pipeline's budget is
// spent: at most one per pipeline and budget interval.
const KindOverBudget = inbox.KindPipelinesOverBudget

// CursorKey is the journal cursor a pipeline's first decision sets. A
// pipeline without it (one just added, or the first poll ever) records the
// items there are as already seen.
func CursorKey(name string) string { return "pipeline:" + name }

// jobTypes are the event types the Policy folds: the job events, and
// delivery.started, after which a job may have written outside.
var jobTypes = []event.Type{event.TypeJobQueued, event.TypeJobSkipped, event.TypeJobStarted, event.TypeJobFinished,
	event.TypeDeliveryStarted}

// MaxTries is how many triages a group of a once pipeline gets at most: its
// first, and retries of one that failed or was abandoned before its
// delivery started.
const MaxTries = 3

// Policy is what the journal says about the jobs of one source's pipelines.
// Jobs started from the command line (on-demand) are left out: they count
// for no cooldown, budget or queue.
type Policy struct {
	source    string
	pipelines []config.Pipeline
	byName    map[string]*config.Pipeline

	lastSeq int64
	jobs    map[string]*job
	cli     map[string]bool // on-demand jobs, by ID
	groups  map[groupKey]*group
	started map[string]bool // pipelines whose cursor is set
}

type groupKey struct{ pipeline, group string }

type job struct {
	id, pipeline, group, kind string
	n                         int // the number of its last event
	firstQueued, lastQueued   time.Time
	waiting                   bool // its last event is job.queued
	started, finished         bool
	delivering                bool            // a delivery of it started: it may have written outside
	queued                    event.JobQueued // its last job.queued
}

type group struct {
	cooledAt   time.Time // when its last triage was queued or it was seeded
	lastTriage string    // its last triage job
	seeded     bool      // it was seeded
	tries      int       // how many triages of it started
	final      bool      // a triage of it ended in a way that is not tried again
}

// New is the Policy of the source's pipelines (in configuration order: an
// item goes to the first that matches it) before any event.
func New(sourceName string, pipelines []config.Pipeline) *Policy {
	p := &Policy{
		source: sourceName, byName: map[string]*config.Pipeline{},
		jobs: map[string]*job{}, cli: map[string]bool{}, groups: map[groupKey]*group{}, started: map[string]bool{},
	}
	for _, pl := range pipelines {
		if pl.Source == sourceName {
			p.pipelines = append(p.pipelines, pl)
		}
	}
	for i := range p.pipelines {
		p.byName[p.pipelines[i].Name] = &p.pipelines[i]
	}
	return p
}

// Apply folds one event into p. Events of other types, and of pipelines p
// does not have (one removed or renamed), are ignored.
func (p *Policy) Apply(e event.Event) error {
	if !slices.Contains(jobTypes, e.Type) {
		return nil
	}
	var d struct {
		N        int    `json:"n"`
		Pipeline string `json:"pipeline"`
		Group    string `json:"group"`
		Kind     string `json:"kind"`
		Reason   string `json:"reason"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return fmt.Errorf("pipeline policy: read %s (seq %d): %w", e.Type, e.Seq, err)
	}
	if e.Type == event.TypeDeliveryStarted {
		// It names no pipeline: it belongs to a job already folded, if any.
		if j := p.jobs[e.Subject.Job]; j != nil {
			j.n, j.delivering = max(j.n, d.N), true
		}
		return nil
	}
	if p.byName[d.Pipeline] == nil {
		return nil
	}
	gk := groupKey{d.Pipeline, d.Group}
	if e.Type == event.TypeJobSkipped {
		if d.Reason == event.SkipSeeded {
			p.cool(gk, e.OccurredAt)
			p.group(gk).seeded = true
		}
		return nil
	}
	id := e.Subject.Job
	if id == "" || p.cli[id] {
		return nil
	}
	j := p.jobs[id]
	if j == nil {
		// A job is on-demand when its first event came from the command
		// line; a later event the daemon writes (abandoned) does not change
		// that.
		if e.Source == event.SourceCLI {
			p.cli[id] = true
			return nil
		}
		j = &job{id: id, pipeline: d.Pipeline, group: d.Group, kind: d.Kind}
		p.jobs[id] = j
	}
	j.n = max(j.n, d.N)
	switch e.Type {
	case event.TypeJobQueued:
		if err := json.Unmarshal(e.Data, &j.queued); err != nil {
			return fmt.Errorf("pipeline policy: read %s (seq %d): %w", e.Type, e.Seq, err)
		}
		if j.firstQueued.IsZero() {
			j.firstQueued = e.OccurredAt
			if j.kind == event.JobTriage {
				p.cool(gk, e.OccurredAt)
				p.group(gk).lastTriage = id
			}
		}
		j.lastQueued, j.waiting = e.OccurredAt, !j.finished
	case event.TypeJobStarted:
		j.started, j.waiting = true, false
		if j.kind == event.JobTriage {
			p.group(groupKey{j.pipeline, j.group}).tries++
		}
	case event.TypeJobFinished:
		j.finished, j.waiting = true, false
		// Only a triage that failed or was abandoned before its delivery
		// started is tried again (once pipelines): any other may have
		// posted, or answered.
		retry := (d.Status == event.JobFailed || d.Status == event.JobAbandoned) && !j.delivering
		if j.kind == event.JobTriage && j.started && !retry {
			p.group(groupKey{j.pipeline, j.group}).final = true
		}
	}
	return nil
}

func (p *Policy) group(gk groupKey) *group {
	g := p.groups[gk]
	if g == nil {
		g = &group{}
		p.groups[gk] = g
	}
	return g
}

func (p *Policy) cool(gk groupKey, at time.Time) {
	if g := p.group(gk); at.After(g.cooledAt) {
		g.cooledAt = at
	}
}

// Decision is what Decide adds to a poll's batch.
type Decision struct {
	Events  []event.Event
	Cursors []journal.Cursor
	// MustLand are the dedup keys of the queued jobs: the journal must
	// insert each, or a decision was lost. Skips deduplicated on purpose and
	// cancellations a worker may beat are not listed.
	MustLand []string
}

// count is one pipeline's jobs as Decide counts them.
type count struct {
	waiting int // jobs in the queue
	jobs    int // triage jobs queued within the budget's interval and not cancelled before they started
	notes   int // notes queued within the notes' interval and not cancelled before they started
}

// Decide returns what the poll res decides, at res.PolledAt:
//
//   - a job queued longer than its pipeline's max_queue_age is cancelled;
//     the cancel counts from the next poll on (a worker may start the job
//     first), so the group's next triage is decided then;
//   - an item goes to the first pipeline whose match rules pass; one with no
//     pipeline is recorded as unrouted, one the source says to leave alone
//     as hands_off, and one that fails the pipeline's only rules gets a skip
//     note (one per group and poll);
//   - an item younger than its pipeline's settle is left out of the poll:
//     nothing about it is decided until it is older;
//   - a pipeline without its cursor records every group that is there as
//     seeded, items the source holds included: its cooldown starts, no
//     job, no note; one with ignore_older seeds only the items older than
//     it, and decides the rest as on any other poll;
//   - an item seen when already older than its pipeline's ignore_older is
//     recorded as seeded, and takes no part in its group's decision;
//   - after a gap in polling longer than max_age, an item older than max_age
//     is old: it causes nothing, and a group with nothing new is seeded;
//   - otherwise a group with no open triage job and past its cooldown is
//     triaged with every item of it that is there (chronic when none is
//     new); one inside its cooldown with a new item gets a repeat note that
//     refers to its last triage (none: no_report);
//   - a pipeline with once triages a group at most once: one that was
//     seeded, or whose triage reached its delivery or ended other than
//     failed or abandoned, gets nothing more, no repeat note either, and
//     an out-of-scope item gets its skip note only when seen. A triage that
//     failed or was abandoned before its delivery started is tried again
//     after the cooldown, MaxTries triages in all;
//   - a triage past the budget, or past a full queue, is not queued and the
//     group's cooldown does not start: it is decided again on the next poll,
//     and the refusal is recorded at most once per group per cooldown; notes
//     past the notes budget or a full queue are lost.
//
// Groups with a new item are decided before those without, so that chronic
// groups do not take the last places in the queue or the budget.
func (p *Policy) Decide(res source.Result) (Decision, error) {
	now := res.PolledAt
	d := &decider{p: p, res: res, now: now, notes: map[string]bool{}}
	counts := p.counts(now)
	open := map[groupKey]bool{}
	for _, id := range p.sortedJobs() {
		j := p.jobs[id]
		pl := p.byName[j.pipeline]
		if j.waiting && now.Sub(j.lastQueued) > time.Duration(pl.MaxQueueAge) {
			// A worker may start the job meanwhile, and then the journal
			// drops this cancel (the same key): the job stays open, in the
			// queue and in the budget until the next poll reads back which
			// of the two landed.
			if err := d.cancel(j, fmt.Sprintf("queued for longer than max_queue_age (%s)", pl.MaxQueueAge)); err != nil {
				return Decision{}, err
			}
		}
		if j.kind == event.JobTriage && !j.finished {
			open[groupKey{j.pipeline, j.group}] = true
		}
	}

	fresh, seenNow := map[string]bool{}, map[string]bool{}
	for _, e := range res.Events {
		if e.Type == event.TypeItemSeen || e.Type == event.TypeItemChanged {
			fresh[strings.TrimPrefix(e.Subject.Item, p.source+"/")] = true
		}
		if e.Type == event.TypeItemSeen {
			seenNow[strings.TrimPrefix(e.Subject.Item, p.source+"/")] = true
		}
	}
	groups := map[groupKey]*items{}
	unrouted := map[string][]source.Item{}
	for _, it := range res.Answer.Items {
		pl := p.route(it)
		if pl == nil {
			if fresh[it.Key] {
				unrouted[it.Group] = append(unrouted[it.Group], it)
			}
			continue
		}
		if pl.Settle > 0 && it.OccurredAt.After(now.Add(-time.Duration(pl.Settle))) {
			continue // settling: decided once it is older
		}
		gk := groupKey{pl.Name, it.Group}
		g := groups[gk]
		if g == nil {
			g = &items{}
			groups[gk] = g
		}
		switch reason := outOfScope(pl.Only, it); {
		case it.Skip != "":
			g.held = append(g.held, it)
			if fresh[it.Key] {
				g.handsOff = append(g.handsOff, it)
			}
		case reason != "":
			if fresh[it.Key] {
				g.out = append(g.out, it)
				g.reasons = append(g.reasons, reason)
			}
		default:
			g.present = append(g.present, it)
			if fresh[it.Key] {
				g.fresh = append(g.fresh, it)
			}
		}
	}
	for _, name := range sortedKeys(unrouted) {
		if err := d.skip("", name, "", event.SkipUnrouted, "no pipeline matches", unrouted[name], false); err != nil {
			return Decision{}, err
		}
	}

	for i := range p.pipelines {
		pl := &p.pipelines[i]
		c := counts[pl.Name]
		seedAll := !p.started[pl.Name] || res.Previous.IsZero()
		catchUp := !seedAll && now.Sub(res.Previous) > time.Duration(pl.MaxAge)
		if !p.started[pl.Name] {
			v, err := json.Marshal(struct {
				StartedAt time.Time `json:"started_at"`
			}{now})
			if err != nil {
				return Decision{}, err
			}
			d.out.Cursors = append(d.out.Cursors, journal.Cursor{Key: CursorKey(pl.Name), Value: string(v)})
		}
		if !seedAll && pl.IgnoreOlder > 0 {
			if err := d.ignoreOlder(pl, groups, seenNow); err != nil {
				return Decision{}, err
			}
		}
		oldest := now.Add(-time.Duration(pl.MaxAge))
		young := func(its []source.Item) []source.Item {
			if !catchUp {
				return its
			}
			return slices.DeleteFunc(slices.Clone(its), func(it source.Item) bool { return it.OccurredAt.Before(oldest) })
		}
		for _, name := range p.order(pl.Name, groups, young) {
			gk := groupKey{pl.Name, name}
			g := groups[gk]
			if seedAll {
				// What the source holds is there too: freed later, it is no
				// newer than the rest. With ignore_older only what is older
				// than it is seeded, and the rest is decided below.
				seed, why := append(slices.Clone(g.present), g.held...), "there at the pipeline's first poll"
				if pl.IgnoreOlder > 0 {
					seed, why = d.firstOld(pl, g), fmt.Sprintf("there at the pipeline's first poll, older than ignore_older (%s)", pl.IgnoreOlder)
				}
				if len(seed) > 0 {
					if err := d.skip(pl.Name, name, "", event.SkipSeeded, why, seed, false); err != nil {
						return Decision{}, err
					}
				}
				if pl.IgnoreOlder <= 0 {
					continue
				}
			}
			if len(g.handsOff) > 0 {
				if err := d.skip(pl.Name, name, "", event.SkipHandsOff, g.handsOff[0].Skip, g.handsOff, false); err != nil {
					return Decision{}, err
				}
			}
			if err := d.group(pl, c, gk, g, young(g.fresh), catchUp, open[gk]); err != nil {
				return Decision{}, err
			}
			out := young(g.out)
			if pl.Once {
				// One skip note per item, when it is seen: not one per edit.
				out = slices.DeleteFunc(slices.Clone(out), func(it source.Item) bool { return !seenNow[it.Key] })
			}
			if len(out) > 0 {
				// The note gives the reason of its first item.
				reason := g.reasons[slices.IndexFunc(g.out, func(it source.Item) bool { return it.Key == out[0].Key })]
				if err := d.note(pl, c, gk, event.JobSkip, out, "", reason); err != nil {
					return Decision{}, err
				}
			}
		}
	}
	return d.out, nil
}

// items are one group's items in one poll, in the answer's order.
type items struct {
	present  []source.Item // in scope
	fresh    []source.Item // in scope and seen or changed in this poll
	out      []source.Item // out of scope, seen or changed in this poll
	reasons  []string      // why each of out is out of scope
	handsOff []source.Item // the source's skip, seen or changed in this poll
	held     []source.Item // the source's skip, whether new or not
}

// ignoreOlder records the items of the pipeline's groups that the poll saw
// and that were already older than its ignore_older as seeded, also those
// the source holds or the only rules leave out, and takes them out of their
// groups for this poll: the group is decided on the rest.
func (d *decider) ignoreOlder(pl *config.Pipeline, groups map[groupKey]*items, seenNow map[string]bool) error {
	oldest := d.now.Add(-time.Duration(pl.IgnoreOlder))
	old := func(it source.Item) bool { return seenNow[it.Key] && it.OccurredAt.Before(oldest) }
	for _, name := range sortedGroups(pl.Name, groups) {
		g := groups[groupKey{pl.Name, name}]
		var stale []source.Item
		for _, its := range [][]source.Item{g.fresh, g.handsOff, g.out} {
			for _, it := range its {
				if old(it) {
					stale = append(stale, it)
				}
			}
		}
		if len(stale) == 0 {
			continue
		}
		if err := d.skip(pl.Name, name, "", event.SkipSeeded,
			fmt.Sprintf("already older than ignore_older (%s) when seen", pl.IgnoreOlder), stale, false); err != nil {
			return err
		}
		g.present = slices.DeleteFunc(g.present, old)
		g.fresh = slices.DeleteFunc(g.fresh, old)
		g.handsOff = slices.DeleteFunc(g.handsOff, old)
		var out []source.Item
		var reasons []string
		for i, it := range g.out {
			if !old(it) {
				out, reasons = append(out, it), append(reasons, g.reasons[i])
			}
		}
		g.out, g.reasons = out, reasons
	}
	return nil
}

// firstOld returns the items of a group, held ones included, that are older
// than the pipeline's ignore_older at its first poll, and takes them out of
// the group: it is decided on the rest, as on any poll.
func (d *decider) firstOld(pl *config.Pipeline, g *items) []source.Item {
	oldest := d.now.Add(-time.Duration(pl.IgnoreOlder))
	old := func(it source.Item) bool { return it.OccurredAt.Before(oldest) }
	var stale []source.Item
	for _, it := range append(slices.Clone(g.present), g.held...) {
		if old(it) {
			stale = append(stale, it)
		}
	}
	g.present = slices.DeleteFunc(g.present, old)
	g.fresh = slices.DeleteFunc(g.fresh, old)
	g.held = slices.DeleteFunc(g.held, old)
	g.handsOff = slices.DeleteFunc(g.handsOff, old)
	var out []source.Item
	var reasons []string
	for i, it := range g.out {
		if !old(it) {
			out, reasons = append(out, it), append(reasons, g.reasons[i])
		}
	}
	g.out, g.reasons = out, reasons
	return stale
}

// sortedGroups returns the names of a pipeline's groups, sorted.
func sortedGroups(pipeline string, groups map[groupKey]*items) []string {
	var names []string
	for gk := range groups {
		if gk.pipeline == pipeline {
			names = append(names, gk.group)
		}
	}
	slices.Sort(names)
	return names
}

// order returns a pipeline's groups: those with a new item in scope first,
// then the others, each by name.
func (p *Policy) order(pipeline string, groups map[groupKey]*items, young func([]source.Item) []source.Item) []string {
	var withNew, others []string
	for gk, g := range groups {
		if gk.pipeline != pipeline {
			continue
		}
		if len(young(g.fresh)) > 0 {
			withNew = append(withNew, gk.group)
		} else {
			others = append(others, gk.group)
		}
	}
	slices.Sort(withNew)
	slices.Sort(others)
	return append(withNew, others...)
}

// route returns the first pipeline whose match rules all pass for it.
func (p *Policy) route(it source.Item) *config.Pipeline {
	for i := range p.pipelines {
		if outOfScope(p.pipelines[i].Match, it) == "" {
			return &p.pipelines[i]
		}
	}
	return nil
}

// outOfScope says why an item fails rules, in a skip note's words; empty
// when every rule passes.
func outOfScope(rules []config.LabelRule, it source.Item) string {
	for _, r := range rules {
		switch {
		case len(r.Tags) > 0:
			if !slices.ContainsFunc(it.Tags, func(t string) bool { return slices.Contains(r.Tags, t) }) {
				return "no " + r.Name + " tag"
			}
			continue
		case len(r.ExcludeTags) > 0:
			if i := slices.IndexFunc(it.Tags, func(t string) bool { return slices.Contains(r.ExcludeTags, t) }); i >= 0 {
				return "tag `" + it.Tags[i] + "` is excluded"
			}
			continue
		}
		var present []string
		for _, l := range r.Labels {
			if v, ok := it.Labels[l]; ok {
				present = append(present, v)
			}
		}
		if len(present) == 0 {
			return "no " + r.Name + " label"
		}
		if !slices.ContainsFunc(present, func(v string) bool { return slices.Contains(r.Values, v) }) {
			return r.Name + " `" + present[0] + "` is out of scope"
		}
	}
	return ""
}

// counts counts each pipeline's queue and budgets as of now.
func (p *Policy) counts(now time.Time) map[string]*count {
	counts := map[string]*count{}
	for _, pl := range p.pipelines {
		counts[pl.Name] = &count{}
	}
	for _, j := range p.jobs {
		c, pl := counts[j.pipeline], p.byName[j.pipeline]
		if j.waiting {
			c.waiting++
		}
		if j.finished && !j.started {
			continue // cancelled before it started: it cost nothing
		}
		switch {
		case j.kind == event.JobTriage && now.Sub(j.firstQueued) < time.Duration(pl.Budget.Interval):
			c.jobs++
		case j.kind != event.JobTriage && now.Sub(j.firstQueued) < time.Duration(pl.Notes.Interval):
			c.notes++
		}
	}
	return counts
}

func (p *Policy) sortedJobs() []string { return sortedKeys(p.jobs) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// decider builds one Decision.
type decider struct {
	p     *Policy
	res   source.Result
	now   time.Time
	out   Decision
	notes map[string]bool // the over-budget notes already added, by key
}

// group decides an in-scope group: triage, a repeat note, seeding, or
// nothing. fresh are its new items that count (after a gap, the young ones).
func (d *decider) group(pl *config.Pipeline, c *count, gk groupKey, g *items, fresh []source.Item, catchUp, open bool) error {
	if len(g.present) == 0 {
		return nil
	}
	gr := d.p.groups[gk]
	busy := open || gr != nil && d.now.Sub(gr.cooledAt) < time.Duration(pl.Cooldown)
	if pl.Once {
		busy = open || gr != nil && (gr.seeded || gr.final || gr.tries >= MaxTries ||
			gr.tries > 0 && d.now.Sub(gr.cooledAt) < time.Duration(pl.Cooldown))
	}
	switch {
	case catchUp && len(fresh) == 0:
		if busy {
			return nil
		}
		return d.skip(pl.Name, gk.group, "", event.SkipSeeded,
			fmt.Sprintf("there after a gap in polling longer than max_age (%s)", pl.MaxAge), g.present, false)
	case !busy:
		if c.jobs >= pl.Budget.Count {
			if err := d.overBudget(pl, "jobs", fmt.Sprintf("%d jobs per %s", pl.Budget.Count, pl.Budget.Interval)); err != nil {
				return err
			}
			return d.skip(pl.Name, gk.group, event.JobTriage, event.SkipOverBudget,
				fmt.Sprintf("%d jobs per %s", pl.Budget.Count, pl.Budget.Interval), g.present, true)
		}
		if c.waiting >= MaxQueue {
			return d.skip(pl.Name, gk.group, event.JobTriage, event.SkipQueueFull,
				fmt.Sprintf("%d jobs already queued", MaxQueue), g.present, true)
		}
		c.jobs++
		c.waiting++
		// Chronic: still there after the cooldown of a triage or a seeding,
		// with nothing new. A group never cooled (its triage found the queue
		// full or the budget spent) is not.
		chronic := !pl.Once && len(fresh) == 0 && gr != nil && !gr.cooledAt.IsZero()
		return d.queue(pl.Name, gk.group, event.JobTriage, g.present, chronic, "", "")
	case len(fresh) > 0 && !pl.Once:
		if gr == nil || gr.lastTriage == "" {
			return d.skip(pl.Name, gk.group, event.JobRepeat, event.SkipNoReport,
				"the group was never triaged: its cooldown comes from seeding", fresh, false)
		}
		return d.note(pl, c, gk, event.JobRepeat, fresh, gr.lastTriage, "")
	}
	return nil
}

// note queues a repeat or skip note, unless the notes budget is spent or
// the queue is full: then the note is lost, and recorded as skipped.
func (d *decider) note(pl *config.Pipeline, c *count, gk groupKey, kind string, its []source.Item, of, reason string) error {
	if c.notes >= pl.Notes.Count {
		if err := d.overBudget(pl, "notes", fmt.Sprintf("%d notes per %s", pl.Notes.Count, pl.Notes.Interval)); err != nil {
			return err
		}
		return d.skip(pl.Name, gk.group, kind, event.SkipOverBudget,
			fmt.Sprintf("%d notes per %s", pl.Notes.Count, pl.Notes.Interval), its, false)
	}
	if c.waiting >= MaxQueue {
		return d.skip(pl.Name, gk.group, kind, event.SkipQueueFull, fmt.Sprintf("%d jobs already queued", MaxQueue), its, false)
	}
	c.notes++
	c.waiting++
	return d.queue(pl.Name, gk.group, kind, its, false, of, reason)
}

func (d *decider) jobItems(its []source.Item) []event.JobItem {
	out := make([]event.JobItem, len(its))
	for i, it := range its {
		out[i] = event.JobItem{Key: it.Key, Version: it.Version, N: d.res.N[it.Key], OccurredAt: it.OccurredAt, EndedAt: it.EndedAt}
	}
	return out
}

// queue adds a job.queued of a new job.
func (d *decider) queue(pipeline, group, kind string, its []source.Item, chronic bool, of, reason string) error {
	id := event.JobID(d.now, pipeline, group, kind)
	e, err := d.event(event.TypeJobQueued, event.JobKey(id, 1), event.Subject{Job: id}, event.JobQueued{
		N: 1, Pipeline: pipeline, Group: group, Kind: kind, Items: d.jobItems(its), Chronic: chronic, Of: of, Reason: reason,
	})
	if err != nil {
		return err
	}
	d.out.Events = append(d.out.Events, e)
	d.out.MustLand = append(d.out.MustLand, e.DedupKey)
	return nil
}

// cancel adds the job.finished that cancels a queued job.
func (d *decider) cancel(j *job, why string) error {
	n := j.n + 1
	e, err := d.event(event.TypeJobFinished, event.JobKey(j.id, n), event.Subject{Job: j.id}, event.JobFinished{
		N: n, Pipeline: j.pipeline, Group: j.group, Kind: j.kind, Status: event.JobCancelled, Error: why,
	})
	if err != nil {
		return err
	}
	d.out.Events = append(d.out.Events, e)
	return nil
}

// skip adds a job.skipped. Its subject is the item with the smallest key, so
// the same decision gets the same event whatever the items' order. A
// repeating decision (over budget or a full queue, decided again every poll
// while it lasts) is keyed by the cooldown's window, without the item, so
// the journal keeps one per group per window; any other by the poll.
func (d *decider) skip(pipeline, group, kind, reason, detail string, its []source.Item, repeating bool) error {
	first := slices.MinFunc(its, func(a, b source.Item) int { return cmp.Compare(a.Key, b.Key) })
	stamp := d.now.UTC().Format(time.RFC3339Nano)
	if repeating {
		w := time.Duration(d.p.byName[pipeline].Cooldown)
		stamp = "window " + w.String() + " " + strconv.FormatInt(d.now.UnixNano()/int64(w), 10)
	}
	key := event.DerivedKey(event.TypeJobSkipped, event.Subject{}, d.p.source, pipeline, group, kind, reason, stamp)
	e, err := d.event(event.TypeJobSkipped, key, event.Subject{Item: event.ItemRef(d.p.source, first.Key)}, event.JobSkipped{
		Pipeline: pipeline, Group: group, Kind: kind, Reason: reason, Detail: detail, Items: d.jobItems(its),
	})
	if err != nil {
		return err
	}
	d.out.Events = append(d.out.Events, e)
	return nil
}

// overBudget adds the inbox note that a pipeline's budget of what (jobs or
// notes) is spent, keyed by the budget interval's window: the journal keeps
// at most one per window.
func (d *decider) overBudget(pl *config.Pipeline, what, limit string) error {
	w := pl.Budget.Interval
	if what == "notes" {
		w = pl.Notes.Interval
	}
	key := "pipelines.over_budget:" + pl.Name + ":" + what + ":" + w.String() + ":" + strconv.FormatInt(d.now.UnixNano()/int64(w), 10)
	if d.notes[key] {
		return nil
	}
	d.notes[key] = true
	body := fmt.Sprintf("Groups that fire now get no job until the oldest of the last %s is older than %s; "+
		"each refusal is recorded as a skipped job.", limit, w)
	if what == "notes" {
		body = fmt.Sprintf("Repeat and skip notes are dropped until the oldest of the last %s is older than %s.", limit, w)
	}
	e, _, err := inbox.NewEvent(inbox.Notification{
		Kind: KindOverBudget, Title: fmt.Sprintf("pipeline %s: its budget of %s is spent", pl.Name, limit),
		Body: body, Key: key,
	}, inbox.Engine, d.now)
	if err != nil {
		return err
	}
	d.out.Events = append(d.out.Events, e)
	return nil
}

func (d *decider) event(typ event.Type, key string, subject event.Subject, payload any) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		DedupKey: key, Type: typ, SchemaVersion: event.SchemaVersion(typ), OccurredAt: d.now, Subject: subject,
		Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan, Data: data,
	}, nil
}

// Waiting is a job waiting in its pipeline's queue.
type Waiting struct {
	ID string
	// N is the number of its last event: the worker's job.started is N+1.
	N        int
	QueuedAt time.Time
	event.JobQueued
}

// Waiting returns the jobs waiting in the pipeline's queue, the longest
// waiting first.
func (p *Policy) Waiting(pipeline string) []Waiting {
	var out []Waiting
	for _, id := range p.sortedJobs() {
		if j := p.jobs[id]; j.waiting && j.pipeline == pipeline {
			out = append(out, Waiting{ID: id, N: j.n, QueuedAt: j.lastQueued, JobQueued: j.queued})
		}
	}
	slices.SortStableFunc(out, func(a, b Waiting) int { return a.QueuedAt.Compare(b.QueuedAt) })
	return out
}

// Abandon returns the events that end, as abandoned, every job a daemon
// started and never finished: at the daemon's start nothing runs them (its
// lock says so), and an open triage would keep its group from ever being
// triaged again. On-demand jobs are not the daemon's.
func (p *Policy) Abandon(now time.Time) ([]event.Event, error) {
	d := &decider{p: p, now: now}
	for _, id := range p.sortedJobs() {
		j := p.jobs[id]
		if !j.started || j.finished || j.waiting {
			continue
		}
		n := j.n + 1
		e, err := d.event(event.TypeJobFinished, event.JobKey(j.id, n), event.Subject{Job: j.id}, event.JobFinished{
			N: n, Pipeline: j.pipeline, Group: j.group, Kind: j.kind, Status: event.JobAbandoned,
			Error: "the daemon stopped while the job ran",
		})
		if err != nil {
			return nil, err
		}
		d.out.Events = append(d.out.Events, e)
	}
	return d.out.Events, nil
}

// DropQueue returns the events that cancel every job waiting in a queue, for
// the daemon's start: a complete source's items are decided again from what
// is there now.
func (p *Policy) DropQueue(now time.Time) ([]event.Event, error) {
	d := &decider{p: p, now: now}
	for _, id := range p.sortedJobs() {
		if j := p.jobs[id]; j.waiting {
			if err := d.cancel(j, "the queue is dropped when the daemon starts"); err != nil {
				return nil, err
			}
		}
	}
	return d.out.Events, nil
}
