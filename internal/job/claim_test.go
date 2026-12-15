package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/source"
)

const assign = "mcp__tracker__assign"

// claimPipeline is dmPipeline that delivers and claims its items with the
// assign tool, pinned to the item's key.
func claimPipeline() config.Pipeline {
	p := dmPipeline()
	p.Deliver = "on"
	key, me := "{key}", "me"
	p.Claim = &config.Claim{
		Stage: config.Stage{Skills: []string{"claim-it"}, Model: "small", Effort: "low", Timeout: config.Span(time.Minute), MaxBudgetUSD: 0.5,
			Tools: []string{assign}, ToolArgs: map[string]guard.Args{assign: {
				"id": {Value: &key, Required: true}, "assignee": {Value: &me, Required: true}}}},
		WriteTool: assign,
	}
	return p
}

// claimCLI is jobCLI that also plays a claim session, in which the guard
// allows the assign call when allow is set.
func claimCLI(t *testing.T, allow bool, investigation, sent string) string {
	t.Helper()
	bin := jobCLI(t, investigation, sent)
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	init := `{"type":"system","subtype":"init","tools":["Read","Bash","ToolSearch"],"mcp_servers":[],"permissionMode":"dontAsk","model":"small-1","claude_code_version":"9.9.9"}`
	use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c1","name":"` + assign + `","input":{}}]}}`
	rec, _ := json.Marshal(guard.Record{ToolUseID: "c1", ToolName: assign, Allow: allow, Write: true})
	res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": []any{map[string]any{"type": "text", "text": `{"id":"a"}`}}}}}})
	claim := "*/claim) echo '" + init + "'; echo '" + string(rec) + "' >> \"$dir/guard.jsonl\"; echo '" + use + "'; echo '" + string(res) + "'; " +
		"echo '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":3,\"total_cost_usd\":0.02}' ;;\n"
	script := strings.Replace(string(b), "case \"$dir\" in\n", "case \"$dir\" in\n"+claim, 1)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func types(t *testing.T, evs []event.Event) string {
	t.Helper()
	var s []string
	for _, e := range evs {
		s = append(s, string(e.Type))
	}
	return strings.Join(s, " ")
}

// TestRunClaim: an item nobody holds is claimed right before its
// investigation, the write pinned to its key; a held one is not; a claim
// the guard refused fails the job before any investigation.
func TestRunClaim(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1","message_context":{"message_ts":"1.1","channel_id":"D1"}}`
	ctx := context.Background()

	r, jr := jobRunner(t, claimCLI(t, true, goodAnswer, sent))
	j := testJob()
	j.Pipeline = claimPipeline()
	out, err := r.Run(ctx, j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != event.DeliveryPosted {
		t.Fatalf("claimed: %+v, %v", out, err)
	}
	evs := jobEvents(t, jr)
	if got := types(t, evs); got != "stage.finished stage.finished delivery.started delivery.finished job.finished" {
		t.Fatalf("events %s", got)
	}
	var st event.StageFinished
	json.Unmarshal(evs[0].Data, &st)
	if st.Stage != event.StageClaim || st.Status != event.StageSucceeded || st.N != 3 {
		t.Errorf("claim stage %+v", st)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", j.ID, "claim", "policy.json"))
	if err := json.Unmarshal(b, &pol); err != nil || pol.WriteTool != assign || *pol.MCP[assign]["id"].Value != "a" {
		t.Errorf("claim policy %s (%v)", b, err)
	}

	// Held by someone already: no claim.
	r2, jr2 := jobRunner(t, claimCLI(t, true, goodAnswer, sent))
	j2 := testJob()
	j2.Pipeline = claimPipeline()
	j2.Items[0].HeldBy = "Me"
	if out, err := r2.Run(ctx, j2, 3); err != nil || out.Status != event.JobDone {
		t.Fatalf("held: %+v, %v", out, err)
	}
	if got := types(t, jobEvents(t, jr2)); got != "stage.finished delivery.started delivery.finished job.finished" {
		t.Errorf("held: events %s", got)
	}

	// Refused: the job fails before the investigation, and may be tried again.
	r3, jr3 := jobRunner(t, claimCLI(t, false, goodAnswer, sent))
	j3 := testJob()
	j3.Pipeline = claimPipeline()
	out, err = r3.Run(ctx, j3, 3)
	if err != nil || out.Status != event.JobFailed {
		t.Fatalf("refused: %+v, %v", out, err)
	}
	evs = jobEvents(t, jr3)
	var f event.JobFinished
	json.Unmarshal(evs[len(evs)-1].Data, &f)
	if got := types(t, evs); got != "stage.finished job.finished" || f.Stage != event.StageClaim || f.Status != event.JobFailed {
		t.Errorf("refused: events %s, finished %+v", got, f)
	}

	// Not delivering: never claims.
	r4, jr4 := jobRunner(t, claimCLI(t, true, goodAnswer, sent))
	j4 := testJob()
	j4.Pipeline = claimPipeline()
	j4.Pipeline.Deliver = "off"
	if out, err := r4.Run(ctx, j4, 3); err != nil || out.Status != event.JobDone {
		t.Fatalf("off: %+v, %v", out, err)
	}
	if got := types(t, jobEvents(t, jr4)); got != "stage.finished job.finished" {
		t.Errorf("off: events %s", got)
	}
}

// TestRunTaken: a job whose item someone else took is not run, and one
// taken during its investigation posts nothing.
func TestRunTaken(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1","message_context":{"message_ts":"1.1","channel_id":"D1"}}`
	ctx := context.Background()

	r, jr := jobRunner(t, claimCLI(t, true, goodAnswer, sent))
	j := testJob()
	j.Pipeline = claimPipeline()
	j.Taken = func() string { return "assigned to Someone" }
	out, err := r.Run(ctx, j, 3)
	if err != nil || out.Status != event.JobNotDelivered || !strings.Contains(out.Err.Error(), "assigned to Someone") {
		t.Fatalf("taken at start: %+v, %v", out, err)
	}
	if got := types(t, jobEvents(t, jr)); got != "job.finished" {
		t.Errorf("taken at start: events %s", got)
	}

	// Free at the start, taken by the time the answer is ready.
	r2, jr2 := jobRunner(t, claimCLI(t, true, goodAnswer, sent))
	j2 := testJob()
	j2.Pipeline = claimPipeline()
	calls := 0
	j2.Taken = func() string {
		calls++
		if calls > 1 {
			return "assigned to Someone"
		}
		return ""
	}
	out, err = r2.Run(ctx, j2, 3)
	if err != nil || out.Status != event.JobNotDelivered || out.Delivered.Status != "" {
		t.Fatalf("taken before delivery: %+v, %v", out, err)
	}
	if got := types(t, jobEvents(t, jr2)); got != "stage.finished stage.finished job.finished" {
		t.Errorf("taken before delivery: events %s", got)
	}
}

// TestWorkerTaken: for a pipeline that claims, a job's item is taken when
// the latest poll has the source holding it for someone else, or says it is
// gone (not only unreadable); before any poll nothing is known, and a
// pipeline that does not claim never asks.
func TestWorkerTaken(t *testing.T) {
	var latest []source.Item
	polled := true
	w := &Worker{Pipeline: claimPipeline(), Latest: func() ([]source.Item, time.Time, bool) { return latest, now, polled }}
	taken := w.taken("T-1")
	latest = []source.Item{{Key: "T-1"}, {Key: "T-2", Skip: "assigned to Someone"}}
	if why := taken(); why != "" {
		t.Errorf("free: %q", why)
	}
	latest[0].HeldBy = "Me"
	if why := taken(); why != "" {
		t.Errorf("held without a skip (ours): %q", why)
	}
	latest[0].Skip = "assigned to Someone"
	if why := taken(); why != "assigned to Someone" {
		t.Errorf("held by someone else: %q", why)
	}
	latest = latest[1:]
	if why := taken(); !strings.Contains(why, "no longer") {
		t.Errorf("gone: %q", why)
	}
	// Missing, but the poll could not read it: not gone, so not taken.
	gone := false
	w.Gone = func(string) bool { return gone }
	if why := taken(); why != "" {
		t.Errorf("unreadable this poll: %q", why)
	}
	gone = true
	if why := taken(); !strings.Contains(why, "no longer") {
		t.Errorf("gone, by the runner: %q", why)
	}
	polled = false
	if why := taken(); why != "" {
		t.Errorf("before any poll: %q", why)
	}
	w.Pipeline.Claim = nil
	if w.taken("T-1") != nil {
		t.Error("a pipeline that does not claim re-checks")
	}
}
