package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/inbox"
)

// ticketLane is laneJob for a pipeline that answers on the item itself (a
// ticket): its write tool is pinned to the item's {key}, with no thread,
// and its fix publishes.
func ticketLane(t *testing.T, bin string, gh GitHubReads) (*Runner, *FixHandover) {
	t.Helper()
	r, _, h, _ := laneJob(t, bin, gh)
	key, msg := "{key}", "{message}"
	h.Job.Pipeline.Delivery.ToolArgs = map[string]guard.Args{send: {"issueId": {Value: &key, Required: true}, "body": {Value: &msg, Required: true}}}
	h.Job.Pipeline.Fix.Publish = "on"
	h.Job.Pipeline.Notify = []string{NotifyFix}
	h.Report = Delivered{Status: event.DeliveryPosted, URL: "https://tickets.example.com/T-1"} // a comment: no ref
	return r, h
}

// TestRunFixLineTicket: on a ticket the fix line is a new comment on the
// same ticket, with no thread to reply in.
func TestRunFixLineTicket(t *testing.T) {
	ctx := context.Background()
	r, h := ticketLane(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "fix(rules): raise the window")), fakeGitHub{heads: map[string]string{}})
	out := r.RunFixLine(ctx, h)
	if out.Status != FixPushed {
		t.Fatalf("outcome %+v", out)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(h.Dir.Path, "deliver-fix", "policy.json"))
	if err := json.Unmarshal(b, &pol); err != nil || *pol.MCP[send]["issueId"].Value != h.Job.Items[0].Key {
		t.Errorf("the fix line's target %s", b)
	}
	if got := strings.Join(eventTypes(t, r.Journal, h.Job.ID), " "); !strings.Contains(got, "delivery.started delivery.finished fix.finished") {
		t.Errorf("events %s", got)
	}
}

// TestFixSkipLine: a triage that gets no fix session (its confidence was
// low) still gets its fix line: no fix PR, and why; a notification says so.
func TestFixSkipLine(t *testing.T) {
	ctx := context.Background()
	r, h := ticketLane(t, laneCLI(t, "exit 9;", fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	h.Skip = SkipLowConfidence
	out := r.RunFixLine(ctx, h)
	if out.Status != FixSkipped || out.Reason != SkipLowConfidence {
		t.Fatalf("outcome %+v", out)
	}
	if got := strings.Join(eventTypes(t, r.Journal, h.Job.ID), " "); got != "fix.started delivery.started delivery.finished fix.finished" {
		t.Errorf("events %s", got)
	}
	if msg, _ := os.ReadFile(filepath.Join(h.Dir.Context, "message.md")); string(msg) != "🛠️ No fix PR: "+SkipLowConfidence {
		t.Errorf("line %q", msg)
	}
	items, _ := inbox.Load(ctx, r.Journal, false)
	if len(items) != 1 || !strings.Contains(items[0].Title, "no fix PR") || strings.Contains(items[0].Title, "shadow") {
		t.Errorf("notification %+v", items)
	}
}

// TestHandOverSkip: a fix that runs no session posts its line at once, on
// the job's own slot, even when the lane is full; it never takes the place
// of a fix that runs.
func TestHandOverSkip(t *testing.T) {
	ctx := context.Background()
	r, h := ticketLane(t, laneCLI(t, "exit 9;", fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	h.Skip = SkipLowConfidence
	w := &Worker{Pipeline: h.Job.Pipeline, Runner: r, fixes: make(chan *FixHandover, fixBacklog)}
	for range fixBacklog {
		w.fixes <- &FixHandover{}
	}
	w.handOver(ctx, h)
	if len(w.fixes) != fixBacklog {
		t.Errorf("the lane holds %d, want the %d it had", len(w.fixes), fixBacklog)
	}
	if got := strings.Join(eventTypes(t, r.Journal, h.Job.ID), " "); got != "fix.started delivery.started delivery.finished fix.finished" {
		t.Errorf("events %s", got)
	}
	if msg, _ := os.ReadFile(filepath.Join(h.Dir.Context, "message.md")); string(msg) != "🛠️ No fix PR: "+SkipLowConfidence {
		t.Errorf("line %q, want the low-confidence reason", msg)
	}
}

// TestFixTaken: an item someone else took gets neither a fix nor a line.
func TestFixTaken(t *testing.T) {
	ctx := context.Background()
	r, h := ticketLane(t, laneCLI(t, "exit 9;", fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	h.Job.Taken = func() string { return "assigned to Someone" }
	out := r.RunFixLine(ctx, h)
	if out.Status != FixSkipped || out.Reason != "the item is taken: assigned to Someone; the fix line was not posted" {
		t.Fatalf("outcome %+v", out)
	}
	if got := strings.Join(eventTypes(t, r.Journal, h.Job.ID), " "); got != "fix.started fix.finished" {
		t.Errorf("events %s", got)
	}
}

// TestWorkerDropLine: a fix the busy lane cannot take posts its line while
// the daemon runs, when the fix publishes.
func TestWorkerDropLine(t *testing.T) {
	ctx := context.Background()
	r, h := ticketLane(t, laneCLI(t, "exit 9;", fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	w := &Worker{Pipeline: h.Job.Pipeline, Runner: r, fixes: make(chan *FixHandover)}
	w.handOver(ctx, h)
	if got := strings.Join(eventTypes(t, r.Journal, h.Job.ID), " "); got != "delivery.started delivery.finished fix.finished" {
		t.Errorf("events %s", got)
	}
}
