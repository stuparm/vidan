package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/source"
)

const m = time.Minute

// TestSeeding: the first poll records the groups there as seeded (their
// cooldown starts; no job, no skip note: spec §10 case 6); a new item of a
// seeded group gets no repeat note, there being no report to refer to (case
// 5); a seeded group still there after its cooldown is triaged again.
func TestSeeding(t *testing.T) {
	h := newHarness(t, pipe("core", only(rule([]string{"deployment"}, "prod"))))
	a := it("a", "A", t0.Add(-time.Hour), "deployment", "prod")
	b := it("b", "B", t0.Add(-m), "deployment", "prod")
	x := it("x", "X", t0, "deployment", "dev")
	want(t, "first poll", h.at(0).poll(a, b, x), "skip seeded A a; skip seeded B b")
	if v, ok, err := h.j.Cursor(context.Background(), CursorKey("core")); err != nil || !ok || !strings.Contains(v, "started_at") {
		t.Errorf("the pipeline's cursor = %q, %v, %v", v, ok, err)
	}
	want(t, "same items", h.at(1*m).poll(a, b, x), "")
	a2 := it("a2", "A", t0.Add(2*m), "deployment", "prod")
	c := it("c", "C", t0.Add(2*m), "deployment", "prod")
	y := it("y", "X", t0.Add(2*m), "deployment", "dev")
	want(t, "new items", h.at(2*m).poll(a, a2, b, x, y, c),
		"skip no_report repeat A a2; queue triage C c; queue skip X y")
	// C's triage still waits, so C is busy; A and B are past the cooldown of
	// their seeding.
	want(t, "after the cooldown", h.at(31*m).poll(a, a2, b, x, y, c),
		"queue triage A a a2 chronic; queue triage B b chronic")
}

// TestCooldown: the cooldown counts from the triage's queuing (spec §10
// case 3); a new item inside it gets a repeat note that refers to the
// group's last triage (case 5); a group still there after it is triaged
// again with every item of it that is there (case 4, chronic).
func TestCooldown(t *testing.T) {
	h := newHarness(t, pipe("core"))
	a, b := it("a", "G", t0), it("b", "G", t0.Add(9*m))
	want(t, "first poll", h.at(0).poll(), "")
	want(t, "new group", h.at(1*m).poll(a), "queue triage G a")
	triage := h.queued(event.JobTriage, "G")[0]
	h.at(2 * m).start(triage)
	h.finish(triage)
	want(t, "fired again", h.at(10*m).poll(a, b), "queue repeat G b of")
	var note event.JobQueued
	json.Unmarshal(h.queued(event.JobRepeat, "G")[0].Data, &note)
	if note.Of != triage.Subject.Job {
		t.Errorf("the note refers to %q, want the triage %q", note.Of, triage.Subject.Job)
	}
	h.at(11 * m).start(h.queued(event.JobRepeat, "G")[0])
	h.finish(h.queued(event.JobRepeat, "G")[0])
	want(t, "inside the cooldown", h.at(30*m).poll(a, b), "")
	want(t, "after the cooldown", h.at(31*m).poll(a, b), "queue triage G a b chronic")
	// The wall clock counts, and the journal keeps it: a new daemon (spec §10
	// case 7, a stated deviation) neither seeds again nor forgets.
	h.restart(pipe("core"))
	c := it("c", "G", t0.Add(32*m))
	want(t, "after a restart", h.at(32*m).poll(a, b, c), "queue repeat G c of")
}

// TestQueueFull: a full queue does not start the cooldown (spec §10 case
// 3): the group is decided again on every poll, its refusal recorded once
// per cooldown window, and queued once there is room.
func TestQueueFull(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	var items []string
	for i := range 25 {
		items = append(items, it(fmt.Sprintf("k%02d", i), fmt.Sprintf("g%02d", i), t0))
	}
	got := h.at(1 * m).poll(items...)
	if strings.Count(got, "queue triage") != MaxQueue || strings.Count(got, "skip queue_full triage") != 5 ||
		!strings.HasSuffix(got, "skip queue_full triage g24 k24") || !strings.Contains(got, "skip queue_full triage g20 k20") {
		t.Fatalf("25 groups: %s", got)
	}
	want(t, "still full", h.at(2*m).poll(items...), "")
	for _, g := range []string{"g00", "g01", "g02", "g03", "g04"} {
		h.at(3 * m).start(h.queued(event.JobTriage, g)[0])
	}
	want(t, "room for five", h.at(4*m).poll(items...),
		"queue triage g20 k20; queue triage g21 k21; queue triage g22 k22; queue triage g23 k23; queue triage g24 k24")
}

// TestBudget: past the budget a group gets no job and no cooldown; the
// refusal is recorded once per group and cooldown window, the inbox note
// once per budget interval; on-demand jobs do not count.
func TestBudget(t *testing.T) {
	h := newHarness(t, pipe("core", func(p *config.Pipeline) { p.Budget = config.PipelineBudget{Count: 2, Interval: config.Span(time.Hour)} }))
	a, b, c := it("a", "A", t0), it("b", "B", t0), it("c", "C", t0)
	h.at(0).poll()
	want(t, "over budget", h.at(1*m).poll(a, b, c),
		"queue triage A a; queue triage B b; note pipelines.over_budget; skip over_budget triage C c")
	for _, g := range []string{"A", "B"} {
		h.at(2 * m).start(h.queued(event.JobTriage, g)[0])
		h.finish(h.queued(event.JobTriage, g)[0])
	}
	want(t, "the same window", h.at(3*m).poll(a, b, c), "")
	want(t, "the next cooldown window", h.at(31*m).poll(a, b, c),
		"skip over_budget triage A a; skip over_budget triage B b; skip over_budget triage C c")
	want(t, "the same windows", h.at(50*m).poll(a, b, c), "")
	// A's and B's jobs are older than the budget's hour now.
	want(t, "the next interval", h.at(62*m).poll(a, b, c),
		"queue triage A a chronic; queue triage B b chronic; note pipelines.over_budget; skip over_budget triage C c")
}

// TestNotesBudget: a note past the notes budget is lost, and recorded.
func TestNotesBudget(t *testing.T) {
	h := newHarness(t, pipe("core", func(p *config.Pipeline) { p.Notes.Count = 1 }))
	h.at(0).poll()
	a, b, c := it("a", "G", t0), it("b", "G", t0), it("c", "G", t0)
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	want(t, "note", h.at(2*m).poll(a, b), "queue repeat G b of")
	want(t, "no more notes", h.at(3*m).poll(a, b, c), "note pipelines.over_budget; skip over_budget repeat G c")
}

// TestMaxQueueAge: a job queued longer than max_queue_age is cancelled; the
// group's next triage comes on the next poll, once the cancel is read back.
// DropQueue cancels what waits.
func TestMaxQueueAge(t *testing.T) {
	h := newHarness(t, pipe("core"))
	a := it("a", "G", t0)
	h.at(0).poll()
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	want(t, "not yet", h.at(31*m).poll(a), "")
	want(t, "too old", h.at(32*m).poll(a), "cancel triage G")
	want(t, "the next poll", h.at(33*m).poll(a), "queue triage G a chronic")
	q := h.queued(event.JobTriage, "G")
	if len(q) != 2 || q[0].Subject.Job == q[1].Subject.Job {
		t.Fatalf("queued %d jobs", len(q))
	}
	p, err := Load(context.Background(), h.j, "alerts", []config.Pipeline{pipe("core")})
	if err != nil {
		t.Fatal(err)
	}
	evs, err := p.DropQueue(t0.Add(33 * m))
	if err != nil || len(evs) != 1 || evs[0].Subject.Job != q[1].Subject.Job || describe(evs[0]) != "cancel triage G" {
		t.Errorf("DropQueue = %d events, %v", len(evs), err)
	}
}

// TestCancelLoses: a worker starts the job between the decision and the
// write, so the journal drops the cancel; the job runs, and the group gets
// no second triage, in that batch or the next.
func TestCancelLoses(t *testing.T) {
	h := newHarness(t, pipe("core"))
	a := it("a", "G", t0)
	h.at(0).poll()
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	triage := h.queued(event.JobTriage, "G")[0]
	decide := h.r.Decide
	h.r.Decide = func(ctx context.Context, res source.Result) (journal.Batch, error) {
		b, err := decide(ctx, res)
		h.start(triage)
		return b, err
	}
	want(t, "the cancel loses", h.at(32*m).poll(a), "job.started")
	h.r.Decide = decide
	want(t, "the job runs", h.at(33*m).poll(a), "")
	if n := len(h.queued(event.JobTriage, "G")); n != 1 {
		t.Errorf("%d triage jobs, want 1", n)
	}
}

// TestRecordedMissing: a queued job the journal did not insert is logged.
func TestRecordedMissing(t *testing.T) {
	var buf strings.Builder
	d := &Decider{Source: "alerts", Log: slog.New(slog.NewTextHandler(&buf, nil))}
	d.mustLand = []string{"seq:landed", "seq:lost"}
	d.Recorded([]event.Event{{DedupKey: "seq:landed"}})
	if !strings.Contains(buf.String(), "a queued job was not recorded") || !strings.Contains(buf.String(), "seq:lost") ||
		strings.Contains(buf.String(), "seq:landed") {
		t.Errorf("log %q", buf.String())
	}
	if d.mustLand != nil {
		t.Error("the keys were kept")
	}
}

// TestOpenTriage: a group whose triage still runs gets no second one, even
// past its cooldown; a new item gets a repeat note.
func TestOpenTriage(t *testing.T) {
	h := newHarness(t, pipe("core"))
	a, b := it("a", "G", t0), it("b", "G", t0)
	h.at(0).poll()
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	h.at(2 * m).start(h.queued(event.JobTriage, "G")[0])
	want(t, "still running", h.at(31*m).poll(a), "")
	want(t, "fired again", h.at(32*m).poll(a, b), "queue repeat G b of")
	h.at(33 * m).finish(h.queued(event.JobTriage, "G")[0])
	want(t, "finished", h.at(34*m).poll(a, b), "queue triage G a b chronic")
}

// TestOnDemand: a job started from the command line counts for no
// cooldown, budget or queue, also once the daemon wrote one of its events.
func TestOnDemand(t *testing.T) {
	h := newHarness(t, pipe("core", func(p *config.Pipeline) { p.Budget.Count = 1 }))
	h.at(0).poll()
	cli := event.JobID(t0, "core", "G", event.JobTriage)
	h.worker(event.TypeJobQueued, cli, 1, event.SourceCLI, event.JobQueued{N: 1, Pipeline: "core", Group: "G", Kind: event.JobTriage})
	h.worker(event.TypeJobStarted, cli, 2, event.SourceCLI, event.JobStarted{N: 2, Pipeline: "core", Group: "G", Kind: event.JobTriage, Attempt: 1})
	h.worker(event.TypeJobFinished, cli, 3, event.SourceEngine, event.JobFinished{N: 3, Pipeline: "core", Group: "G", Kind: event.JobTriage, Status: event.JobAbandoned})
	a, b := it("a", "G", t0), it("b", "G", t0)
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	want(t, "note", h.at(2*m).poll(a, b), "queue repeat G b of")
	var note event.JobQueued
	json.Unmarshal(h.queued(event.JobRepeat, "G")[0].Data, &note)
	if note.Of == cli {
		t.Error("the note refers to the on-demand job")
	}
}

// TestGap: while polling is continuous an item new to the set is fresh
// whatever its start time (an alert back after a silence); after a gap
// longer than max_age an old item causes nothing, and a group with nothing
// new is seeded, chronic ones included.
func TestGap(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	a := it("a", "A", t0.Add(-2*time.Hour))
	want(t, "old but new to the set", h.at(1*m).poll(a), "queue triage A a")
	h.at(2 * m).start(h.queued(event.JobTriage, "A")[0])
	h.finish(h.queued(event.JobTriage, "A")[0])
	gap := 2*time.Hour + m
	b := it("b", "B", t0.Add(gap-time.Hour))
	c := it("c", "C", t0.Add(gap-5*m))
	want(t, "after a gap", h.at(gap).poll(a, b, c), "queue triage C c; skip seeded A a; skip seeded B b")
	h.at(gap + m).start(h.queued(event.JobTriage, "C")[0])
	h.finish(h.queued(event.JobTriage, "C")[0])
	want(t, "continuous again", h.at(gap+m).poll(a, b, c), "")
	want(t, "after the cooldowns", h.at(gap+30*m+m).poll(a, b, c),
		"queue triage A a chronic; queue triage B b chronic; queue triage C c chronic")
}

// TestGoneAndBack: an item gone and back is new again: inside the
// cooldown a repeat note, after it (longer than max_age later, polling
// continuously) a triage, not a seeding.
func TestGoneAndBack(t *testing.T) {
	h := newHarness(t, pipe("core"))
	a := it("a", "G", t0)
	h.at(0).poll()
	want(t, "triage", h.at(1*m).poll(a), "queue triage G a")
	h.at(2 * m).start(h.queued(event.JobTriage, "G")[0])
	h.finish(h.queued(event.JobTriage, "G")[0])
	want(t, "missed once", h.at(2*m).poll(), "")
	want(t, "gone", h.at(3*m).poll(), "")
	want(t, "back inside the cooldown", h.at(5*m).poll(a), "queue repeat G a of")
	h.start(h.queued(event.JobRepeat, "G")[0])
	h.finish(h.queued(event.JobRepeat, "G")[0])
	h.at(6 * m).poll()
	h.at(7 * m).poll()
	for _, at := range []time.Duration{20 * m, 40 * m, 60 * m} {
		want(t, "quiet", h.at(at).poll(), "")
	}
	want(t, "back after max_age", h.at(61*m).poll(a), "queue triage G a")
}

// TestVersions: a new version is new: A, B, A, B each count; an empty
// poll changes nothing, and the same version after it is not new.
func TestVersions(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	want(t, "A", h.at(1*m).poll(itv("a", "A", "G", t0)), "queue triage G a")
	want(t, "B", h.at(2*m).poll(itv("a", "B", "G", t0)), "queue repeat G a of")
	want(t, "A again", h.at(3*m).poll(itv("a", "A", "G", t0)), "queue repeat G a of")
	want(t, "B again", h.at(4*m).poll(itv("a", "B", "G", t0)), "queue repeat G a of")
	want(t, "empty", h.at(5*m).poll(), "")
	want(t, "B after the empty poll", h.at(6*m).poll(itv("a", "B", "G", t0)), "")
}

// TestRouting: an item goes to the first pipeline whose match rules pass;
// one that no pipeline takes is recorded as unrouted once per item event.
func TestRouting(t *testing.T) {
	h := newHarness(t,
		pipe("core", match(rule([]string{"team"}, "core"))),
		pipe("rest", match(rule([]string{"team"}, "core", "web"))))
	c, w, o := it("c", "C", t0, "team", "core"), it("w", "W", t0, "team", "web"), it("o", "O", t0, "team", "ops")
	want(t, "first poll", h.at(0).poll(c, w, o), "skip unrouted O o; skip seeded C c; skip seeded W w")
	want(t, "again", h.at(1*m).poll(c, w, o), "")
	o2, c2 := it("o2", "O", t0, "team", "ops"), it("c2", "C2", t0, "team", "core")
	want(t, "new items", h.at(2*m).poll(c, w, o, o2, c2), "skip unrouted O o2; queue triage C2 c2")
	var q event.JobQueued
	json.Unmarshal(h.queued(event.JobTriage, "C2")[0].Data, &q)
	if q.Pipeline != "core" {
		t.Errorf("C2 went to %s", q.Pipeline)
	}
}

// TestOutOfScope: an item that fails the only rules gets a skip note with
// its reason, one per group and poll, with no cooldown; a group
// can get a triage and a skip note in one poll; the source's own skip is
// recorded as hands_off.
func TestOutOfScope(t *testing.T) {
	h := newHarness(t, pipe("core", only(
		rule([]string{"deployment", "label_deployment"}, "prod"),
		config.LabelRule{Name: "cluster", Labels: []string{"cluster_name"}, Values: []string{"eu"}})))
	h.at(0).poll()
	a := it("a", "G", t0, "deployment", "prod", "cluster_name", "eu")
	x := it("x", "G", t0, "label_deployment", "dev", "cluster_name", "eu")
	y := it("y", "G", t0, "cluster_name", "eu")
	want(t, "in and out of scope", h.at(1*m).poll(a, x, y), "queue triage G a; queue skip G x y")
	skip, triage := h.queued(event.JobSkip, "G")[0], h.queued(event.JobTriage, "G")[0]
	var p event.JobQueued
	json.Unmarshal(skip.Data, &p)
	if p.Reason != "deployment `dev` is out of scope" || skip.Subject.Job == triage.Subject.Job {
		t.Errorf("skip note: reason %q, job %s (triage %s)", p.Reason, skip.Subject.Job, triage.Subject.Job)
	}
	z := it("z", "G", t0, "deployment", "prod", "cluster_name", "us")
	want(t, "another, no cooldown", h.at(2*m).poll(a, x, y, z), "queue skip G z")
	json.Unmarshal(h.queued(event.JobSkip, "G")[1].Data, &p)
	if p.Reason != "cluster `us` is out of scope" {
		t.Errorf("reason %q", p.Reason)
	}
	none := it("n", "N", t0, "cluster_name", "eu")
	want(t, "no label", h.at(3*m).poll(a, x, y, z, none), "queue skip N n")
	json.Unmarshal(h.queued(event.JobSkip, "N")[0].Data, &p)
	if p.Reason != "no deployment label" {
		t.Errorf("reason %q", p.Reason)
	}
	held := `{"key":"h","group":"G","occurred_at":"2026-12-07T10:00:00Z","skip":"assigned to someone",` +
		`"labels":{"deployment":"prod","cluster_name":"eu"}}`
	want(t, "hands off", h.at(4*m).poll(a, x, y, z, none, held), "skip hands_off G h")
}

// TestNewPipeline: a pipeline added later records the groups there as
// seeded, like a first poll, instead of triaging all of them at once.
func TestNewPipeline(t *testing.T) {
	core := pipe("core", match(rule([]string{"team"}, "core")))
	h := newHarness(t, core)
	c, w := it("c", "C", t0, "team", "core"), it("w", "W", t0, "team", "web")
	want(t, "first poll", h.at(0).poll(c, w), "skip unrouted W w; skip seeded C c")
	h.restart(core, pipe("web", match(rule([]string{"team"}, "web"))))
	want(t, "the new pipeline's first poll", h.at(1*m).poll(c, w), "skip seeded W w")
	want(t, "then", h.at(2*m).poll(c, w), "")
}

// TestCollision: an item event another writer recorded first is dropped,
// while the rest of the batch, the decisions included, lands; the next
// poll reads both back and decides nothing twice.
func TestCollision(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	data, _ := json.Marshal(event.Item{Source: "alerts", Key: "b", N: 1, Group: "G2", Title: "b", OccurredAt: t0})
	if _, err := h.j.Append(context.Background(), event.Event{
		DedupKey: event.ItemKey("alerts", "b", 1), Type: event.TypeItemSeen, SchemaVersion: 1, OccurredAt: t0,
		Subject: event.Subject{Item: event.ItemRef("alerts", "b")}, Source: event.TriggerSource("alerts"),
		Actor: "vidan", Agent: event.AgentVidan, Data: data,
	}); err != nil {
		t.Fatal(err)
	}
	a, b := it("a", "G1", t0), it("b", "G2", t0)
	got, err := h.at(1*m).pollErr(a, b)
	if err == nil || !strings.Contains(err.Error(), "already in the journal") {
		t.Fatalf("err %v", err)
	}
	want(t, "the colliding poll", got, "queue triage G1 a; queue triage G2 b")
	want(t, "the next poll", h.at(2*m).poll(a, b), "")
	if len(h.queued(event.JobTriage, "G1")) != 1 || len(h.queued(event.JobTriage, "G2")) != 1 {
		t.Error("a group was triaged twice")
	}
}

// TestPolicyErrors: job events of a pipeline no longer configured are
// ignored; a job event that cannot be read fails the poll, named as the
// policy's, and keeps failing it.
func TestPolicyErrors(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	old := event.JobID(t0, "old", "G", event.JobTriage)
	h.worker(event.TypeJobQueued, old, 1, event.SourceEngine, event.JobQueued{N: 1, Pipeline: "old", Group: "G", Kind: event.JobTriage})
	want(t, "a removed pipeline's job", h.at(1*m).poll(it("a", "G", t0)), "queue triage G a")
	h.worker(event.TypeJobQueued, "broken", 1, event.SourceEngine, map[string]any{"n": "one"})
	for i := range 2 {
		if _, err := h.at(time.Duration(2+i)*m).pollErr(it("a", "G", t0), it("b", "G", t0)); err == nil ||
			!strings.Contains(err.Error(), "pipeline policy: read job.queued") {
			t.Errorf("poll %d: err %v", i, err)
		}
	}
}

// TestDecideIsPure: Decide changes nothing and gives the same events for
// the same input; a skip's key does not depend on the items' order.
func TestDecideIsPure(t *testing.T) {
	p := New("alerts", []config.Pipeline{pipe("core")})
	res := func(keys ...string) source.Result {
		r := source.Result{PolledAt: t0, N: map[string]int{}}
		for _, k := range keys {
			r.Answer.Items = append(r.Answer.Items, source.Item{Key: k, Group: "G", OccurredAt: t0})
			r.N[k] = 1
		}
		return r
	}
	d1, err1 := p.Decide(res("a", "b"))
	d2, err2 := p.Decide(res("a", "b"))
	d3, err3 := p.Decide(res("b", "a"))
	if err1 != nil || err2 != nil || err3 != nil || len(d1.Events) != 1 || len(d2.Events) != 1 || len(d3.Events) != 1 {
		t.Fatalf("%v %v %v: %d %d %d events", err1, err2, err3, len(d1.Events), len(d2.Events), len(d3.Events))
	}
	if string(d1.Events[0].Data) != string(d2.Events[0].Data) || d1.Events[0].DedupKey != d2.Events[0].DedupKey {
		t.Error("the same input gave other events")
	}
	if d1.Events[0].DedupKey != d3.Events[0].DedupKey || d1.Events[0].Subject.Item != d3.Events[0].Subject.Item {
		t.Error("the items' order changed the seeding's key or subject")
	}
	if len(d1.Cursors) != 1 || p.started["core"] || len(p.groups) != 0 {
		t.Error("Decide changed the Policy, or gave no cursor")
	}
}

// TestGapSkipNote: after a gap, an old out-of-scope item gets no skip note,
// and the note of the young ones gives the reason of its own first item.
func TestGapSkipNote(t *testing.T) {
	h := newHarness(t, pipe("core", only(rule([]string{"deployment"}, "prod"))))
	h.at(0).poll()
	gap := time.Hour
	x := it("x", "G", t0, "deployment", "dev")
	y := it("y", "G", t0.Add(gap-m))
	want(t, "after a gap", h.at(gap).poll(x, y), "queue skip G y")
	var p event.JobQueued
	json.Unmarshal(h.queued(event.JobSkip, "G")[0].Data, &p)
	if p.Reason != "no deployment label" {
		t.Errorf("reason %q, want y's", p.Reason)
	}
}

// TestWaitingAndAbandon: a worker sees its pipeline's waiting jobs, oldest
// first, with their items; at a daemon's start, a job started and never
// finished is abandoned, and one waiting is dropped.
func TestWaitingAndAbandon(t *testing.T) {
	h := newHarness(t, pipe("core"))
	h.at(0).poll()
	h.at(1 * m).poll(it("a", "A", t0))
	h.at(2*m).poll(it("a", "A", t0), it("b", "B", t0))
	p, err := Load(context.Background(), h.j, "alerts", []config.Pipeline{pipe("core")})
	if err != nil {
		t.Fatal(err)
	}
	w := p.Waiting("core")
	if len(w) != 2 || w[0].Group != "A" || w[1].Group != "B" || w[0].N != 1 || len(w[0].Items) != 1 || w[0].Items[0].Key != "a" {
		t.Fatalf("waiting %+v", w)
	}
	h.start(h.queued(event.JobTriage, "A")[0])
	if err := p.Update(context.Background(), h.j); err != nil {
		t.Fatal(err)
	}
	if w := p.Waiting("core"); len(w) != 1 || w[0].Group != "B" {
		t.Errorf("after A started: %+v", w)
	}
	ab, err := p.Abandon(t0.Add(3 * m))
	if err != nil || len(ab) != 1 || describe(ab[0]) != "cancel triage A" {
		t.Fatalf("abandon %d, %v", len(ab), err)
	}
	var f event.JobFinished
	json.Unmarshal(ab[0].Data, &f)
	if f.Status != event.JobAbandoned || f.N != 3 || ab[0].DedupKey != event.JobKey(h.queued(event.JobTriage, "A")[0].Subject.Job, 3) {
		t.Errorf("abandoned %+v", f)
	}
	if drop, err := p.DropQueue(t0.Add(3 * m)); err != nil || len(drop) != 1 || describe(drop[0]) != "cancel triage B" {
		t.Errorf("drop %d, %v", len(drop), err)
	}
}
