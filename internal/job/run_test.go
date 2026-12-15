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
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/source"
)

// jobCLI is a fake CLI for both sessions of a job: the investigation answers
// investigation; the delivery sends and gets sent.
func jobCLI(t *testing.T, investigation, sent string) string {
	t.Helper()
	return jobCLIAllowed(t, investigation, sent)
}

// jobCLIAllowed is jobCLI whose investigation's guard allowed the tool calls
// allowed (id → tool name) first.
func jobCLIAllowed(t *testing.T, investigation, sent string, allowed ...[2]string) string {
	t.Helper()
	var recs string
	for _, a := range allowed {
		r, _ := json.Marshal(guard.Record{ToolUseID: a[0], ToolName: a[1], Allow: true})
		recs += "echo '" + string(r) + "' >> \"$dir/guard.jsonl\"; "
	}
	bin := filepath.Join(t.TempDir(), "claude")
	invInit := `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"big-1","claude_code_version":"9.9.9"}`
	delInit := `{"type":"system","subtype":"init","tools":["Read","Bash","ToolSearch"],"mcp_servers":[],"permissionMode":"dontAsk","model":"small-1","claude_code_version":"9.9.9"}`
	use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"` + send + `","input":{}}]}}`
	rec, _ := json.Marshal(guard.Record{ToolUseID: "t1", ToolName: send, Allow: true, Write: true})
	res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{map[string]any{"type": "text", "text": sent}}}}}})
	script := "#!/bin/sh\nfor a; do case \"$prev\" in --settings) dir=$(dirname \"$a\");; esac; prev=$a; done\n" +
		"case \"$dir\" in\n" +
		"*/deliver) echo '" + delInit + "'; echo '" + string(rec) + "' >> \"$dir/guard.jsonl\"; echo '" + use + "'; echo '" + string(res) + "'; " +
		"echo '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":4,\"total_cost_usd\":0.06}' ;;\n" +
		"*) echo '" + invInit + "'; " + recs + "echo '" + investigation + "' ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func jobRunner(t *testing.T, bin string) (*Runner, *journal.Journal) {
	t.Helper()
	skills := filepath.Dir(skillSet(t).Skills[0].Dir)
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	cfg := config.Config{Review: config.Review{SkillsDir: skills}}
	return &Runner{Env: Env{Claude: config.Claude{Bin: bin}, Guard: "/usr/bin/true"}, Config: cfg, Journal: j,
		StateDir: t.TempDir(), Producer: inbox.Engine, Now: func() time.Time { return now }}, j
}

func jobEvents(t *testing.T, j *journal.Journal) []event.Event {
	t.Helper()
	evs, err := j.Read(context.Background(), journal.Query{Types: event.PipelineTypes})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestRun(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1796650000000100","message_context":{"message_ts":"1796650000.000100","channel_id":"D1"}}`
	r, jr := jobRunner(t, jobCLI(t, goodAnswer, sent))
	j := testJob()
	j.Pipeline = dmPipeline()
	j.Pipeline.Deliver = "on"
	out, err := r.Run(context.Background(), j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != event.DeliveryPosted || out.CostUSD != 1.31 {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	var got []string
	for _, e := range jobEvents(t, jr) {
		got = append(got, string(e.Type))
	}
	if strings.Join(got, " ") != "stage.finished delivery.started delivery.finished job.finished" {
		t.Errorf("events %v", got)
	}
	evs := jobEvents(t, jr)
	var f event.JobFinished
	json.Unmarshal(evs[3].Data, &f)
	if f.N != 6 || f.Status != event.JobDone || f.Verdict != "impact" || f.URL != "https://chat.example.com/archives/D1/p1796650000000100" ||
		evs[3].DedupKey != event.JobKey(j.ID, 6) || evs[3].Source != event.SourceEngine {
		t.Errorf("job.finished %+v", f)
	}
}

// TestRunThread: in thread mode the overview replies to the item's message
// the investigation found in its read tool's results; one it did not find
// there (made up, or not found) posts nothing and adds a failed line.
func TestRunThread(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/C1/p2","message_context":{"message_ts":"2.2","channel_id":"C1"}}`
	ref := "1796640000.000200" // goodAnswer's ref
	read := func(text string) string {
		use, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "r1", "name": "mcp__chat__read", "input": map[string]any{}}}}})
		res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "r1", "content": []any{map[string]any{"type": "text", "text": text}}}}}})
		return string(use) + "\n" + string(res) + "\n" + goodAnswer
	}
	p := dmPipeline()
	p.Deliver, p.Notify = "on", []string{NotifyAnswered, NotifyFailed, NotifyUnknown}
	pin := "{ref}"
	p.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &pin, Required: true}
	p.Delivery.Thread = true

	readCall := [2]string{"r1", "mcp__chat__read"}
	r, jr := jobRunner(t, jobCLIAllowed(t, read(`{"messages":[{"ts":"`+ref+`","text":"[FIRING:1] ApiDown"}]}`), sent, readCall))
	j := testJob()
	j.Pipeline = p
	out, err := r.Run(context.Background(), j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != event.DeliveryPosted {
		t.Fatalf("found: %+v, %v", out, err)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", j.ID, "deliver", "policy.json"))
	if err := json.Unmarshal(b, &pol); err != nil {
		t.Fatal(err)
	}
	if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != ref {
		t.Errorf("thread_ts %v, want %s", v, ref)
	}

	// The reference is in no result of the read tool: nothing is posted.
	r2, jr2 := jobRunner(t, jobCLIAllowed(t, read(`{"messages":[]}`), sent, readCall))
	out, err = r2.Run(context.Background(), j, 3)
	if err != nil || out.Status != event.JobNotDelivered {
		t.Fatalf("not found: %+v, %v", out, err)
	}
	var got []string
	for _, e := range jobEvents(t, jr2) {
		got = append(got, string(e.Type))
	}
	if strings.Join(got, " ") != "stage.finished job.finished" {
		t.Errorf("events %v: a delivery was started", got)
	}
	items, err := inbox.Load(context.Background(), jr2, false)
	if err != nil || len(items) != 1 || items[0].Kind != "core.failed" || !strings.Contains(items[0].Title, "was not posted") {
		t.Errorf("notifications %+v, %v", items, err)
	}
	if items, _ := inbox.Load(context.Background(), jr, false); len(items) != 1 || items[0].Kind != "core.answered" {
		t.Errorf("found: notifications %+v", items)
	}

	// A note in thread mode without a find stage is not posted.
	triage := j.ID
	note := j
	note.ID, note.Kind, note.Of = "note-0", event.JobRepeat, triage
	if out, err := r.RunNote(context.Background(), note, 3); err != nil || out.Status != event.JobNotDelivered {
		t.Errorf("thread-mode note without find: %+v, %v", out, err)
	}
}

// TestRunNoteThread: in thread mode a note's find session finds the new
// item's own message, and the note replies to it; a reference the read
// tool's results do not hold posts nothing.
func TestRunNoteThread(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/C1/p3","message_context":{"message_ts":"3.3","channel_id":"C1"}}`
	newRef := "1796650099.000300"
	find := func(results string) string {
		use, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "r1", "name": "mcp__chat__read", "input": map[string]any{}}}}})
		res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "r1", "content": []any{map[string]any{"type": "text", "text": results}}}}}})
		return string(use) + "\n" + string(res) + "\n" +
			`{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.04,"structured_output":{"ref":"` + newRef + `"}}`
	}
	readCall := [2]string{"r1", "mcp__chat__read"}
	p := dmPipeline()
	p.Deliver, p.Cooldown = "on", config.Span(30*time.Minute)
	pin, channel := "{ref}", "C1"
	p.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &pin, Required: true}
	p.Delivery.Thread = true
	p.Delivery.Find = &config.Stage{Skills: []string{"alert-check"}, Model: "small", Effort: "low", Timeout: config.Span(time.Minute), MaxBudgetUSD: 0.5,
		Tools: []string{"mcp__chat__read"}, ToolArgs: map[string]guard.Args{"mcp__chat__read": {"channel_id": {Value: &channel, Required: true}}}}
	p.Notes.Repeat = "↻ FIRED AGAIN\n{briefs}\n_Earlier analysis: [thread]({earlier})_"

	r, jr := jobRunner(t, jobCLIAllowed(t, find(`{"messages":[{"ts":"`+newRef+`","text":"[FIRING:1] ApiDown"}]}`), sent, readCall))
	posted, _ := Event(event.TypeDeliveryFinished, "triage-1", 5, event.DeliveryFinished{N: 5, Kind: event.DeliverReport,
		Status: event.DeliveryPosted, Ref: "2.2", URL: "https://chat.example.com/archives/C1/p22?thread_ts=1.1&cid=C1"}, inbox.Engine, now)
	if _, err := jr.Append(context.Background(), posted); err != nil {
		t.Fatal(err)
	}
	j := Job{ID: "note-1", Pipeline: p, Group: "ApiDown{}", Kind: event.JobRepeat, Of: "triage-1",
		Items: []source.Item{{Key: "b", Brief: "10:42:13 UTC   pod=x7k2q", OccurredAt: now, Labels: map[string]string{"alertname": "ApiDown"}}}}
	out, err := r.RunNote(context.Background(), j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != event.DeliveryPosted || out.CostUSD < 0.1 {
		t.Fatalf("repeat: %+v, %v", out, err)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", "note-1", "deliver", "policy.json"))
	json.Unmarshal(b, &pol)
	if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != newRef {
		t.Errorf("thread_ts %v, want the new message %s (not the earlier overview's reply)", v, newRef)
	}
	msg, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", "note-1", "context", "message.md"))
	if !strings.Contains(string(msg), "[thread](https://chat.example.com/archives/C1/p22?thread_ts=1.1&cid=C1)") {
		t.Errorf("text %q", msg)
	}
	var kinds []string
	for _, e := range jobEvents(t, jr) {
		if e.Subject.Job == "note-1" {
			kinds = append(kinds, string(e.Type))
		}
	}
	if strings.Join(kinds, " ") != "stage.finished delivery.started delivery.finished job.finished" {
		t.Errorf("events %v", kinds)
	}

	// A skip note replies to the item's message too.
	j.ID, j.Kind, j.Of, j.Reason = "skip-1", event.JobSkip, "", "deployment staging"
	if out, err := r.RunNote(context.Background(), j, 3); err != nil || out.Status != event.JobDone {
		t.Errorf("skip: %+v, %v", out, err)
	}
	b, _ = os.ReadFile(filepath.Join(r.StateDir, "runs", "skip-1", "deliver", "policy.json"))
	pol = guard.Policy{}
	json.Unmarshal(b, &pol)
	if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != newRef {
		t.Errorf("skip thread_ts %v", v)
	}

	// The reference is in no result of the read tool: nothing is posted.
	r.Env.Claude.Bin = jobCLIAllowed(t, find(`{"messages":[]}`), sent, readCall)
	j.ID, j.Kind, j.Of = "note-2", event.JobRepeat, "triage-1"
	out, err = r.RunNote(context.Background(), j, 3)
	if err != nil || out.Status != event.JobNotDelivered || !strings.Contains(out.Err.Error(), "not found") {
		t.Fatalf("not found: %+v, %v", out, err)
	}
	kinds = nil
	for _, e := range jobEvents(t, jr) {
		if e.Subject.Job == "note-2" {
			kinds = append(kinds, string(e.Type))
		}
	}
	if strings.Join(kinds, " ") != "stage.finished job.finished" {
		t.Errorf("not found: events %v", kinds)
	}
}

// TestRunInvestigationFails: a failed investigation ends the job failed,
// with no delivery.
func TestRunInvestigationFails(t *testing.T) {
	r, jr := jobRunner(t, jobCLI(t, `{"type":"result","subtype":"error_max_budget_usd","is_error":true}`, ""))
	j := testJob()
	j.Pipeline = dmPipeline()
	j.Pipeline.Deliver = "on"
	out, err := r.Run(context.Background(), j, 3)
	if err != nil || out.Status != event.JobFailed || out.Err == nil {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	evs := jobEvents(t, jr)
	if len(evs) != 2 || evs[0].Type != event.TypeStageFinished || evs[1].Type != event.TypeJobFinished {
		t.Fatalf("events %+v", evs)
	}
	var f event.JobFinished
	json.Unmarshal(evs[1].Data, &f)
	if f.Status != event.JobFailed || f.ErrorKind != event.ErrorBudget || f.Stage != event.StageInvestigate {
		t.Errorf("job.finished %+v", f)
	}
}

// TestWorker: the worker takes the oldest waiting job, records its start,
// runs it with the latest poll's data, and finishes notes as not delivered.
func TestWorker(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1","message_context":{"message_ts":"1.1","channel_id":"D1"}}`
	r, jr := jobRunner(t, jobCLI(t, goodAnswer, sent))
	p := dmPipeline()
	p.Deliver = "on"
	queue := func(id, kind string, at time.Time) {
		e, err := Event(event.TypeJobQueued, id, 1, event.JobQueued{N: 1, Pipeline: "core", Group: "ApiDown{}", Kind: kind,
			Items: []event.JobItem{{Key: "a", N: 1, OccurredAt: now}}}, inbox.Engine, at)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := jr.Append(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	queue("job-note", event.JobRepeat, now.Add(-time.Minute))
	queue("job-triage", event.JobTriage, now)
	latest := []source.Item{{Key: "a", Group: "ApiDown{}", Labels: map[string]string{"alertname": "ApiDown"}, OccurredAt: now,
		Data: json.RawMessage(`{"fresh":true}`)}}
	w := &Worker{Pipeline: p, Runner: r, Slots: make(chan struct{}, 1),
		Latest: func() ([]source.Item, time.Time, bool) { return latest, now, true }}

	for _, want := range []string{"job-note", "job-triage"} {
		ran, err := w.Next(context.Background())
		if err != nil || !ran {
			t.Fatalf("%s: ran %v, %v", want, ran, err)
		}
	}
	if ran, err := w.Next(context.Background()); ran || err != nil {
		t.Errorf("an empty queue: ran %v, %v", ran, err)
	}
	byJob := map[string][]string{}
	for _, e := range jobEvents(t, jr) {
		byJob[e.Subject.Job] = append(byJob[e.Subject.Job], string(e.Type))
	}
	if got := strings.Join(byJob["job-note"], " "); got != "job.queued job.started job.finished" {
		t.Errorf("note: %s", got)
	}
	if got := strings.Join(byJob["job-triage"], " "); got != "job.queued job.started stage.finished delivery.started delivery.finished job.finished" {
		t.Errorf("triage: %s", got)
	}
	items, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", "job-triage", "context", "items.json"))
	if !strings.Contains(string(items), `"fresh": true`) {
		t.Errorf("items.json %s: not the latest poll's data", items)
	}
	if len(w.Slots) != 0 {
		t.Error("a slot was kept")
	}
}

// TestRunDry: until the dry delivery is built, dry delivers nothing: the
// job ends after its investigation, and no delivery session runs.
func TestRunDry(t *testing.T) {
	r, jr := jobRunner(t, jobCLI(t, goodAnswer, `{"message_link":"x"}`))
	j := testJob()
	j.Pipeline = dmPipeline()
	j.Pipeline.Deliver = "dry"
	out, err := r.Run(context.Background(), j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != "" {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	var got []string
	for _, e := range jobEvents(t, jr) {
		got = append(got, string(e.Type))
	}
	if strings.Join(got, " ") != "stage.finished job.finished" {
		t.Errorf("events %v", got)
	}
}

// TestWorkerStopped: a stop while the investigation runs records the stage
// and the job's end, frees the slot and releases the job's directory, so
// the group is not left with an open job.
func TestWorkerStopped(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	init := `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"big-1","claude_code_version":"9.9.9"}`
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '"+init+"'\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, jr := jobRunner(t, bin)
	p := dmPipeline()
	p.Deliver = "on"
	e, _ := Event(event.TypeJobQueued, "job-1", 1, event.JobQueued{N: 1, Pipeline: "core", Group: "ApiDown{}", Kind: event.JobTriage,
		Items: []event.JobItem{{Key: "a", N: 1, OccurredAt: now}}}, inbox.Engine, now)
	if _, err := jr.Append(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Pipeline: p, Runner: r, Slots: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := w.Next(ctx); done <- err }()
	events := filepath.Join(r.StateDir, "runs", "job-1", "investigate", "events.jsonl")
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(events); strings.Contains(string(b), "init") {
			break
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the job did not stop")
	}
	var got []string
	var f event.JobFinished
	for _, e := range jobEvents(t, jr) {
		got = append(got, string(e.Type))
		if e.Type == event.TypeJobFinished {
			json.Unmarshal(e.Data, &f)
		}
	}
	if strings.Join(got, " ") != "job.queued job.started stage.finished job.finished" || f.Status != event.JobFailed ||
		f.ErrorKind != event.ErrorStopped {
		t.Errorf("events %v, job.finished %+v", got, f)
	}
	if len(w.Slots) != 0 || session.Live(filepath.Join(r.StateDir, "runs", "job-1")) {
		t.Error("the slot or the job's lock was kept")
	}
}

// TestRunKnowledge: the job reads its key's file (Notes into the
// instructions, playbook and history into knowledge.md); a writable file
// gets the run's playbook and a history line for the delivered overview; a
// read-only one is never written.
func TestRunKnowledge(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p9","message_context":{"message_ts":"9.9","channel_id":"D1"}}`
	file := "# ApiDown\n\n## Notes\n\nAsk the gateway team first.\n\n## Playbook\n\nold playbook\n\n## History\n\n- 2026-12-01 10:00 UTC · [summary](https://chat.example.com/p1) · rev abc1234 · s · cause: c\n"
	for _, readOnly := range []bool{false, true} {
		r, _ := jobRunner(t, jobCLI(t, goodAnswer, sent))
		dir := t.TempDir()
		path := filepath.Join(dir, "ApiDown.md")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		j := testJob()
		j.Pipeline = dmPipeline()
		j.Pipeline.Deliver = "on"
		j.Pipeline.Knowledge = &config.Knowledge{Key: "{labels.alertname}", Dir: dir, ReadOnly: &readOnly}
		j.Items[0].URL = "https://alerts.example.com/?q=ApiDown"
		if _, err := r.Run(context.Background(), j, 3); err != nil {
			t.Fatal(err)
		}
		run := filepath.Join(r.StateDir, "runs", j.ID)
		instr, _ := os.ReadFile(filepath.Join(run, "investigate", "instructions.md"))
		kmd, _ := os.ReadFile(filepath.Join(run, "context", "knowledge.md"))
		if !strings.Contains(string(instr), "Ask the gateway team first.") || !strings.Contains(string(kmd), "old playbook") ||
			strings.Contains(string(kmd), "gateway team") {
			t.Errorf("read-only %v: instructions %q, knowledge.md %q", readOnly, instr, kmd)
		}
		b, _ := os.ReadFile(path)
		if readOnly {
			if string(b) != file {
				t.Errorf("a read-only file was written: %q", b)
			}
			continue
		}
		if !strings.Contains(string(b), "## Playbook\n\np\n") || !strings.Contains(string(b), "Ask the gateway team first.") ||
			!strings.Contains(string(b), "· [summary](https://chat.example.com/archives/D1/p9) · [alert](https://alerts.example.com/?q=ApiDown) · rev - · s · cause: r") || strings.Count(string(b), "\n- ") != 2 {
			t.Errorf("written %q", b)
		}
	}
	// A key the item cannot fill: the job goes on without knowledge.
	r, _ := jobRunner(t, jobCLI(t, goodAnswer, sent))
	j := testJob()
	j.Pipeline = dmPipeline()
	j.Pipeline.Deliver = "on"
	j.Pipeline.Knowledge = &config.Knowledge{Key: "{labels.team}"}
	if out, err := r.Run(context.Background(), j, 3); err != nil || out.Status != event.JobDone {
		t.Errorf("no label: %+v, %v", out, err)
	}
}

// TestRunNote: a repeat note replies in the thread of the overview its
// group's last triage posted, with the template's text; with no posted
// overview it is not delivered.
func TestRunNote(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p3","message_context":{"message_ts":"3.3","channel_id":"D1"}}`
	r, jr := jobRunner(t, jobCLI(t, goodAnswer, sent))
	p := dmPipeline()
	p.Deliver = "on"
	p.Cooldown = config.Span(30 * time.Minute)
	ref := "{ref}"
	p.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &ref, Required: true}
	p.Notes.Repeat = "```\n↻ FIRED AGAIN · within {cooldown} · not re-triaged\n{briefs}\n```"
	posted, _ := Event(event.TypeDeliveryFinished, "triage-1", 5, event.DeliveryFinished{N: 5, Kind: event.DeliverReport,
		Status: event.DeliveryPosted, Ref: "1796650000.000100", URL: "https://chat.example.com/archives/D1/p1796650000000100"}, inbox.Engine, now)
	if _, err := jr.Append(context.Background(), posted); err != nil {
		t.Fatal(err)
	}
	j := Job{ID: "note-1", Pipeline: p, Group: "ApiDown{}", Kind: event.JobRepeat, Of: "triage-1",
		Items: []source.Item{{Key: "b", Brief: "10:42:13 UTC   pod=x7k2q   shard=3", OccurredAt: now}}}
	out, err := r.RunNote(context.Background(), j, 3)
	if err != nil || out.Status != event.JobDone || out.Delivered.Status != event.DeliveryPosted {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	msg, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", "note-1", "context", "message.md"))
	if string(msg) != "```\n↻ FIRED AGAIN · within 30 min · not re-triaged\n  10:42:13 UTC   pod=x7k2q   shard=3\n```" {
		t.Errorf("text %q", msg)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(r.StateDir, "runs", "note-1", "deliver", "policy.json"))
	json.Unmarshal(b, &pol)
	if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != "1796650000.000100" {
		t.Errorf("thread %v", v)
	}
	var kinds []string
	for _, e := range jobEvents(t, jr) {
		if e.Subject.Job == "note-1" {
			kinds = append(kinds, string(e.Type))
		}
	}
	if strings.Join(kinds, " ") != "delivery.started delivery.finished job.finished" {
		t.Errorf("events %v", kinds)
	}
	// Nothing posted to reply to.
	j.ID, j.Of = "note-2", "triage-none"
	if out, err := r.RunNote(context.Background(), j, 3); err != nil || out.Status != event.JobNotDelivered {
		t.Errorf("no overview: %+v, %v", out, err)
	}
}

// TestNotify: one answered line per alert group: a repeat with the same
// verdict adds nothing, another verdict replaces the line, a dismissed line
// lets the next answer add one; a failure adds one line per group; an
// on-demand job adds none.
func TestNotify(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1","message_context":{"message_ts":"1.1","channel_id":"D1"}}`
	answer := func(verdict string) string {
		return strings.Replace(goodAnswer, `"verdict":"impact"`, `"verdict":"`+verdict+`"`, 1)
	}
	ctx := context.Background()
	open := func(jr *journal.Journal) []inbox.Item {
		items, err := inbox.Load(ctx, jr, false)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	pipe := dmPipeline()
	pipe.Deliver, pipe.Notify = "on", []string{NotifyAnswered, NotifyFailed, NotifyUnknown}
	r, jr := jobRunner(t, jobCLI(t, answer("impact"), sent))
	run := func(id, verdict string) {
		t.Helper()
		r.Env.Claude.Bin = jobCLI(t, answer(verdict), sent)
		j := testJob()
		j.ID, j.Pipeline = id, pipe
		if _, err := r.Run(ctx, j, 3); err != nil {
			t.Fatal(err)
		}
	}
	run("j1", "impact")
	items := open(jr)
	if len(items) != 1 || items[0].Kind != "core.answered" || items[0].Group != "ApiDown{}" || !strings.Contains(items[0].Title, "answered · impact") ||
		items[0].URL != "https://chat.example.com/archives/D1/p1" {
		t.Fatalf("after the first answer: %+v", items)
	}
	if items[0].Verdict != "impact" {
		t.Errorf("the answered line lacks its verdict: %+v", items[0])
	}
	first := items[0].ID
	run("j2", "impact")
	if items := open(jr); len(items) != 1 || items[0].ID != first {
		t.Errorf("a repeat with the same verdict changed the line: %+v", items)
	}
	run("j3", "noise")
	if items := open(jr); len(items) != 1 || items[0].ID == first || !strings.Contains(items[0].Title, "answered · noise") {
		t.Errorf("another verdict did not replace the line: %+v", items)
	}
	if _, err := inbox.DismissAll(ctx, jr, inbox.User("me"), now); err != nil {
		t.Fatal(err)
	}
	run("j4", "noise")
	if items := open(jr); len(items) != 1 {
		t.Errorf("after a dismissal: %d lines", len(items))
	}
	// Failures: one line per group.
	r.Env.Claude.Bin = jobCLI(t, `{"type":"result","subtype":"error_max_budget_usd","is_error":true}`, "")
	for _, id := range []string{"f1", "f2"} {
		j := testJob()
		j.ID, j.Pipeline = id, pipe
		if _, err := r.Run(ctx, j, 3); err != nil {
			t.Fatal(err)
		}
	}
	failed := 0
	for _, it := range open(jr) {
		if it.Kind == "core.failed" {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("%d failed lines, want 1", failed)
	}
	// A verdict listed in notify adds its own line, one per group while it is
	// open, besides the answered line.
	vr, vj := jobRunner(t, jobCLI(t, answer("impact"), sent))
	vp := pipe
	vp.Notify = []string{NotifyAnswered, "impact"}
	for _, id := range []string{"v1", "v2"} {
		j := testJob()
		j.ID, j.Pipeline = id, vp
		if _, err := vr.Run(ctx, j, 3); err != nil {
			t.Fatal(err)
		}
	}
	kinds := map[string]int{}
	for _, it := range open(vj) {
		kinds[it.Kind]++
		if it.Verdict != "impact" {
			t.Errorf("%s lacks its verdict: %+v", it.Kind, it)
		}
	}
	if kinds["core.answered"] != 1 || kinds["core.impact"] != 1 || len(kinds) != 2 {
		t.Errorf("verdict lines: %v", kinds)
	}
	// On-demand: none.
	r2, jr2 := jobRunner(t, jobCLI(t, answer("impact"), sent))
	r2.Producer = inbox.User("me")
	j := testJob()
	j.Pipeline = pipe
	if _, err := r2.Run(ctx, j, 3); err != nil {
		t.Fatal(err)
	}
	if items := open(jr2); len(items) != 0 {
		t.Errorf("an on-demand job notified: %+v", items)
	}
}

// TestWorkerItemData: an item the latest poll has without data (the source
// sent its version before, and left the data out) takes the data of its last
// recorded event of that version; one of another version gets none.
func TestWorkerItemData(t *testing.T) {
	r, jr := jobRunner(t, "/usr/bin/false")
	items := t.TempDir()
	record := func(n int, version, sha, data string) {
		if err := os.WriteFile(filepath.Join(items, sha+".json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		p, _ := json.Marshal(event.Item{Source: "alerts", Key: "T-1", N: n, Version: version, Group: "T-1", OccurredAt: now, DataSHA: sha})
		typ := event.TypeItemSeen
		if n > 1 {
			typ = event.TypeItemChanged
		}
		e := event.Event{DedupKey: event.ItemKey("alerts", "T-1", n), Type: typ, SchemaVersion: event.SchemaVersion(typ),
			OccurredAt: now, Subject: event.Subject{Item: event.ItemRef("alerts", "T-1")}, Source: event.TriggerSource("alerts"),
			Actor: "vidan", Agent: event.AgentVidan, Data: p}
		if _, err := jr.Append(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	record(1, "v1", "aaa", `{"description":"first"}`)
	record(2, "v2", "bbb", `{"description":"second"}`)
	latest := []source.Item{{Key: "T-1", Version: "v2", Group: "T-1", OccurredAt: now}}
	w := &Worker{Pipeline: corePipeline(), Runner: r, ItemsDir: items,
		Latest: func() ([]source.Item, time.Time, bool) { return latest, now, true }}
	got, err := w.items(context.Background(), []event.JobItem{{Key: "T-1", Version: "v2", N: 2}})
	if err != nil || len(got) != 1 || string(got[0].Data) != `{"description":"second"}` {
		t.Fatalf("items = %+v, %v", got, err)
	}
	latest[0].Version = "v3"
	if got, err := w.items(context.Background(), []event.JobItem{{Key: "T-1", Version: "v3", N: 3}}); err != nil || got[0].Data != nil {
		t.Errorf("an unrecorded version: %+v, %v", got, err)
	}
}
