package pipeline

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
)

// ticket is a pipeline of work items: each group is triaged at most once,
// after a settle wait, and items already old when seen are seeded.
func ticket(name string, mods ...func(*config.Pipeline)) config.Pipeline {
	return pipe(name, append([]func(*config.Pipeline){func(p *config.Pipeline) {
		p.Once = true
		p.MaxAge, p.MaxQueueAge = config.Span(72*time.Hour), config.Span(6*time.Hour)
	}}, mods...)...)
}

func settle(d time.Duration) func(*config.Pipeline) {
	return func(p *config.Pipeline) { p.Settle = config.Span(d) }
}

func ignoreOlder(d time.Duration) func(*config.Pipeline) {
	return func(p *config.Pipeline) { p.IgnoreOlder = config.Span(d) }
}

func tags(t ...string) config.LabelRule        { return config.LabelRule{Name: "matching", Tags: t} }
func excludeTags(t ...string) config.LabelRule { return config.LabelRule{ExcludeTags: t} }

// tk is one ticket of a source answer: its own group, a version, tags, and
// the source's hands-off reason when skip is set.
func tk(key, version string, filed time.Time, skip string, tagList ...string) string {
	b, _ := json.Marshal(map[string]any{
		"key": key, "version": version, "occurred_at": filed.UTC().Format(time.RFC3339Nano),
		"tags": tagList, "skip": skip, "brief": "brief " + key,
	})
	return string(b)
}

// TestOnce: a ticket is triaged once. Edits after its triage, the end of the
// cooldown and a seeded ticket's age cause nothing; no repeat note either.
func TestOnce(t *testing.T) {
	h := newHarness(t, ticket("support"))
	old := tk("T-1", "v1", t0.Add(-time.Hour), "")
	want(t, "first poll", h.at(0).poll(old), "skip seeded T-1 T-1")
	b := tk("T-2", "v1", t0.Add(m), "")
	want(t, "a new ticket", h.at(1*m).poll(old, b), "queue triage T-2 T-2")
	triage := h.queued(event.JobTriage, "T-2")[0]
	h.at(2 * m).start(triage)
	h.finish(triage)
	b2 := tk("T-2", "v2", t0.Add(m), "")
	old2 := tk("T-1", "v2", t0.Add(-time.Hour), "")
	want(t, "both edited", h.at(3*m).poll(old2, b2), "")
	want(t, "after the cooldown", h.at(40*m).poll(old2, b2), "")
	want(t, "much later", h.at(48*time.Hour).poll(old2, b2), "")
}

// TestOnceCancelled: a triage cancelled before it started does not count,
// whether max_queue_age or a daemon's start cancelled it: the ticket is
// queued again at once. One that started and was abandoned counts as a try:
// it is tried again only after the cooldown (TestOnceRetry).
func TestOnceCancelled(t *testing.T) {
	short := func(p *config.Pipeline) { p.MaxQueueAge = config.Span(10 * m) }
	h := newHarness(t, ticket("support", short))
	h.at(0).poll()
	a := tk("T-1", "v1", t0.Add(m), "")
	want(t, "a new ticket", h.at(1*m).poll(a), "queue triage T-1 T-1")
	want(t, "queued too long", h.at(12*m).poll(a), "cancel triage T-1")
	want(t, "queued again", h.at(13*m).poll(a), "queue triage T-1 T-1")

	pol, err := Load(t.Context(), h.j, "alerts", []config.Pipeline{ticket("support", short)})
	if err != nil {
		t.Fatal(err)
	}
	drop, err := pol.DropQueue(h.at(14 * m).now)
	if err != nil || len(drop) != 1 {
		t.Fatalf("DropQueue = %d events, %v", len(drop), err)
	}
	for _, e := range drop {
		if _, err := h.j.Append(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	h.restart(ticket("support", short))
	want(t, "after a restart", h.at(15*m).poll(a), "queue triage T-1 T-1")

	q := h.queued(event.JobTriage, "T-1")
	h.at(16 * m).start(q[len(q)-1])
	if pol, err = Load(t.Context(), h.j, "alerts", []config.Pipeline{ticket("support", short)}); err != nil {
		t.Fatal(err)
	}
	abandon, err := pol.Abandon(h.at(17 * m).now)
	if err != nil || len(abandon) != 1 {
		t.Fatalf("Abandon = %d events, %v", len(abandon), err)
	}
	for _, e := range abandon {
		if _, err := h.j.Append(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	h.restart(ticket("support", short))
	want(t, "abandoned after it started", h.at(18*m).poll(a), "")
}

// TestOnceRetry: under once, a triage that failed or was abandoned before its
// delivery started is tried again after the cooldown, MaxTries times in all;
// one that reached its delivery, or ended any other way, is the ticket's
// last.
func TestOnceRetry(t *testing.T) {
	h := newHarness(t, ticket("support"))
	h.at(0).poll()
	// run starts the group's last queued triage and ends it with status,
	// after a delivery.started when delivering.
	run := func(group, status string, delivering bool) {
		t.Helper()
		qs := h.queued(event.JobTriage, group)
		q := qs[len(qs)-1]
		var p event.JobQueued
		json.Unmarshal(q.Data, &p)
		h.start(q)
		n := p.N + 2
		if delivering {
			h.worker(event.TypeDeliveryStarted, q.Subject.Job, n, event.SourceEngine, event.DeliveryStarted{N: n, Kind: event.DeliverReport})
			n++
		}
		h.worker(event.TypeJobFinished, q.Subject.Job, n, event.SourceEngine,
			event.JobFinished{N: n, Pipeline: p.Pipeline, Group: p.Group, Kind: p.Kind, Status: status})
	}

	a := tk("T-1", "v1", t0.Add(m), "")
	want(t, "a new ticket", h.at(1*m).poll(a), "queue triage T-1 T-1")
	h.at(2 * m)
	run("T-1", event.JobFailed, false)
	want(t, "failed, inside the cooldown", h.at(20*m).poll(a), "")
	want(t, "failed, after the cooldown", h.at(32*m).poll(a), "queue triage T-1 T-1")
	h.at(33 * m)
	run("T-1", event.JobAbandoned, false)
	want(t, "abandoned, after the cooldown", h.at(63*m).poll(a), "queue triage T-1 T-1")
	h.at(64 * m)
	run("T-1", event.JobFailed, false)
	want(t, "after MaxTries", h.at(200*m).poll(a), "")

	// Reached its delivery, or not delivered, or done: final.
	b := tk("T-2", "v1", t0.Add(201*m), "")
	c := tk("T-3", "v1", t0.Add(201*m), "")
	d := tk("T-4", "v1", t0.Add(201*m), "")
	e := tk("T-5", "v1", t0.Add(201*m), "")
	want(t, "four new tickets", h.at(202*m).poll(a, b, c, d, e),
		"queue triage T-2 T-2; queue triage T-3 T-3; queue triage T-4 T-4; queue triage T-5 T-5")
	h.at(203 * m)
	run("T-2", event.JobFailed, true)
	run("T-3", event.JobAbandoned, true)
	run("T-4", event.JobNotDelivered, false)
	run("T-5", event.JobDone, false)
	want(t, "final ones, after the cooldown", h.at(300*m).poll(a, b, c, d, e), "")

	// A restarted daemon folds the same.
	h.restart(ticket("support"))
	want(t, "after a restart", h.at(301*m).poll(a, b, c, d, e), "")
}

// TestSettle: nothing is decided about a ticket until it is older than
// settle; a tag added meanwhile routes it.
func TestSettle(t *testing.T) {
	h := newHarness(t,
		ticket("engine", settle(5*m), match(tags("engine:queue"))),
		ticket("support", settle(5*m), match(excludeTags("Duplicate"))))
	h.at(0).poll()
	a := tk("T-1", "v1", t0.Add(m), "")
	want(t, "just filed", h.at(1*m).poll(a), "")
	tagged := tk("T-1", "v2", t0.Add(m), "", "engine:queue")
	want(t, "tagged while it settles", h.at(3*m).poll(tagged), "")
	want(t, "settled", h.at(6*m).poll(tagged), "queue triage T-1 T-1")
	if q := h.queued(event.JobTriage, "T-1"); len(q) != 1 || !jobOf(q[0], "engine") {
		t.Errorf("the triage went to the wrong pipeline: %v", q)
	}
	dup := tk("T-2", "v1", t0.Add(7*m), "", "Duplicate")
	want(t, "excluded everywhere", h.at(7*m).poll(tagged, dup), "skip unrouted T-2 T-2")
	want(t, "excluded, settled", h.at(13*m).poll(tagged, dup), "")
}

func jobOf(e event.Event, pipeline string) bool {
	var p event.JobQueued
	return json.Unmarshal(e.Data, &p) == nil && p.Pipeline == pipeline
}

// TestIgnoreOlder: a ticket already older than ignore_older when it is seen
// (moved into the project) is seeded, also when someone holds it, and never
// triaged; a young one is.
func TestIgnoreOlder(t *testing.T) {
	h := newHarness(t, ticket("support", settle(5*m), ignoreOlder(72*time.Hour)))
	h.at(0).poll()
	moved := tk("T-1", "v1", t0.Add(-96*time.Hour), "")
	held := tk("T-2", "v1", t0.Add(-96*time.Hour), "assigned to someone")
	want(t, "old tickets seen", h.at(1*m).poll(moved, held), "skip seeded T-1 T-1; skip seeded T-2 T-2")
	freed := tk("T-2", "v2", t0.Add(-96*time.Hour), "")
	want(t, "the held one freed", h.at(2*m).poll(moved, freed), "")
	young := tk("T-3", "v1", t0.Add(-time.Hour), "")
	want(t, "a young one", h.at(3*m).poll(moved, freed, young), "queue triage T-3 T-3")
}

// TestFirstPollIgnoreOlder: a pipeline with ignore_older seeds at its first
// poll only what is older than it; a younger ticket is decided as on any
// poll: triaged, or, held by the source, recorded as hands_off and triaged
// once it is free.
func TestFirstPollIgnoreOlder(t *testing.T) {
	h := newHarness(t, ticket("support", ignoreOlder(72*time.Hour)))
	old := tk("T-1", "v1", t0.Add(-96*time.Hour), "")
	young := tk("T-2", "v1", t0.Add(-time.Hour), "")
	held := tk("T-3", "v1", t0.Add(-time.Hour), "assigned to someone")
	heldOld := tk("T-4", "v1", t0.Add(-96*time.Hour), "assigned to someone")
	want(t, "first poll", h.at(0).poll(old, young, held, heldOld), "skip seeded T-1 T-1; queue triage T-2 T-2; skip hands_off T-3 T-3; skip seeded T-4 T-4")
	want(t, "same tickets", h.at(1*m).poll(old, young, held, heldOld), "")
	freed := tk("T-3", "v2", t0.Add(-time.Hour), "")
	want(t, "the young held one freed", h.at(2*m).poll(old, young, freed, heldOld), "queue triage T-3 T-3")
}

// TestHandsOffTicket: a ticket the source holds is recorded as hands_off and
// triaged once it is free; changes while held cause nothing new.
func TestHandsOffTicket(t *testing.T) {
	h := newHarness(t, ticket("support", settle(5*m)))
	h.at(0).poll()
	held := tk("T-1", "v1", t0.Add(m), "assigned to someone")
	want(t, "held, settling", h.at(1*m).poll(held), "")
	want(t, "held, settled", h.at(6*m).poll(held), "")
	held2 := tk("T-1", "v2", t0.Add(m), "assigned to someone")
	want(t, "held, edited", h.at(7*m).poll(held2), "skip hands_off T-1 T-1")
	free := tk("T-1", "v3", t0.Add(m), "")
	want(t, "free", h.at(8*m).poll(free), "queue triage T-1 T-1")
}

// TestOnceSkipNote: in a once pipeline an out-of-scope ticket gets its skip
// note when it is seen, not again on every edit.
func TestOnceSkipNote(t *testing.T) {
	h := newHarness(t, ticket("support", only(excludeTags("Duplicate"))))
	h.at(0).poll()
	dup := tk("T-1", "v1", t0.Add(m), "", "Duplicate")
	want(t, "seen", h.at(1*m).poll(dup), "queue skip T-1 T-1")
	dup2 := tk("T-1", "v2", t0.Add(m), "", "Duplicate")
	want(t, "edited", h.at(2*m).poll(dup2), "")
}

// TestSeedHeld: a ticket someone holds at the pipeline's first poll is seeded
// like the rest: freed later, it is not triaged.
func TestSeedHeld(t *testing.T) {
	h := newHarness(t, ticket("support"))
	held := tk("T-1", "v1", t0.Add(-time.Hour), "assigned to someone")
	free := tk("T-2", "v1", t0.Add(-time.Hour), "")
	want(t, "first poll", h.at(0).poll(held, free), "skip seeded T-2 T-2; skip seeded T-1 T-1")
	freed := tk("T-1", "v2", t0.Add(-time.Hour), "")
	want(t, "freed later", h.at(1*m).poll(freed, free), "")
}

// TestAbandonAfterStage: a job killed after its investigation was recorded
// (stage.finished numbered after job.started) is abandoned with a number
// past every event of the job, so its job.finished lands and the group can
// be triaged again.
func TestAbandonAfterStage(t *testing.T) {
	short := func(p *config.Pipeline) { p.MaxQueueAge = config.Span(10 * m) }
	h := newHarness(t, ticket("support", short))
	h.at(0).poll()
	a := tk("T-1", "v1", t0.Add(m), "")
	want(t, "a new ticket", h.at(1*m).poll(a), "queue triage T-1 T-1")
	q := h.queued(event.JobTriage, "T-1")[0]
	h.at(2 * m).start(q)
	var p event.JobQueued
	json.Unmarshal(q.Data, &p)
	h.worker(event.TypeStageFinished, q.Subject.Job, p.N+2, event.SourceEngine,
		event.StageFinished{N: p.N + 2, Stage: event.StageInvestigate, Status: event.StageSucceeded})
	pol, err := Load(t.Context(), h.j, "alerts", []config.Pipeline{ticket("support", short)})
	if err != nil {
		t.Fatal(err)
	}
	abandon, err := pol.Abandon(h.at(3 * m).now)
	if err != nil || len(abandon) != 1 || abandon[0].DedupKey != event.JobKey(q.Subject.Job, p.N+3) {
		t.Fatalf("Abandon = %+v, %v", abandon, err)
	}
	ids, err := h.j.Append(t.Context(), abandon...)
	if err != nil || len(ids) != 1 {
		t.Fatalf("the abandoned job.finished did not land: %v, %v", ids, err)
	}
	if pol, _ = Load(t.Context(), h.j, "alerts", []config.Pipeline{ticket("support", short)}); len(mustAbandon(t, pol, h.at(4*m).now)) != 0 {
		t.Error("the job is still open after it was abandoned")
	}
}

func mustAbandon(t *testing.T, p *Policy, now time.Time) []event.Event {
	t.Helper()
	evs, err := p.Abandon(now)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestOnceRetryAfterClaim: a claim is a stage, not a delivery: a triage that
// claimed its ticket and then failed is tried again after the cooldown.
func TestOnceRetryAfterClaim(t *testing.T) {
	h := newHarness(t, ticket("support"))
	h.at(0).poll()
	a := tk("T-1", "v1", t0.Add(m), "")
	want(t, "a new ticket", h.at(1*m).poll(a), "queue triage T-1 T-1")
	q := h.queued(event.JobTriage, "T-1")[0]
	var p event.JobQueued
	json.Unmarshal(q.Data, &p)
	h.at(2 * m).start(q)
	h.worker(event.TypeStageFinished, q.Subject.Job, p.N+2, event.SourceEngine,
		event.StageFinished{N: p.N + 2, Stage: event.StageClaim, Status: event.StageSucceeded})
	h.worker(event.TypeJobFinished, q.Subject.Job, p.N+3, event.SourceEngine,
		event.JobFinished{N: p.N + 3, Pipeline: p.Pipeline, Group: p.Group, Kind: p.Kind, Status: event.JobFailed, Stage: event.StageInvestigate})
	want(t, "after the cooldown", h.at(32*m).poll(a), "queue triage T-1 T-1")
}
