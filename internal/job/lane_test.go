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
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// TestRunHandsOver: a delivered triage that passes the gate hands its fix
// over, its directory still held; low confidence, no delivery or a runner
// without fixes do not.
func TestRunHandsOver(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1","message_context":{"message_ts":"1.1","channel_id":"D1"}}`
	pipe := dmPipeline()
	pipe.Deliver = "on"
	f := lines()
	pipe.Fix = &f
	for name, tt := range map[string]struct {
		answer string
		fixes  bool
		want   bool
	}{
		"handed over":    {goodAnswer, true, true},
		"low confidence": {strings.Replace(goodAnswer, `"confidence":"medium"`, `"confidence":"low"`, 1), true, false},
		"fixes off":      {goodAnswer, false, false},
		"not delivered":  {goodAnswer, true, false}, // thread mode, the message not found
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := jobRunner(t, jobCLI(t, tt.answer, sent))
			r.Fixes = tt.fixes
			j := testJob()
			j.Pipeline = pipe
			if name == "not delivered" {
				pin := "{ref}"
				j.Pipeline.Delivery.ToolArgs = map[string]guard.Args{send: {"channel_id": pipe.Delivery.ToolArgs[send]["channel_id"],
					"message": pipe.Delivery.ToolArgs[send]["message"], "thread_ts": {Value: &pin, Required: true}}}
				j.Pipeline.Delivery.Thread = true
			}
			out, err := r.Run(context.Background(), j, 3)
			if err != nil {
				t.Fatal(err)
			}
			if (out.Fix != nil) != tt.want {
				t.Fatalf("handover %+v, want %v (status %s, delivery %s)", out.Fix, tt.want, out.Status, out.Delivered.Status)
			}
			if out.Fix != nil {
				if out.Fix.N != 7 || out.Fix.Report.Ref != "1.1" || out.Fix.Overview == "" {
					t.Errorf("handover %+v", out.Fix)
				}
				if _, err := os.Stat(out.Fix.Dir.Path); err != nil {
					t.Errorf("the job's directory is gone: %v", err)
				}
				out.Fix.Dir.Cleanup(context.Background())
			}
		})
	}
}

// laneCLI is the fix CLI that can also post (the fix line's session).
func laneCLI(t *testing.T, fixStep, fixAnswerJSON string) string {
	t.Helper()
	bin := fixCLI(t, fixStep, fixAnswerJSON, reviewOK, "", "")
	b, _ := os.ReadFile(bin)
	sent := `{"message_link":"https://chat.example.com/archives/D1/p9?thread_ts=1.1&cid=D1","message_context":{"message_ts":"9.9","channel_id":"D1"}}`
	init := `{"type":"system","subtype":"init","tools":["Read","Bash","ToolSearch"],"mcp_servers":[],"permissionMode":"dontAsk","model":"small-1","claude_code_version":"9.9.9"}`
	use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"` + send + `","input":{}}]}}`
	rec, _ := json.Marshal(guard.Record{ToolUseID: "t1", ToolName: send, Allow: true, Write: true})
	res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{map[string]any{"type": "text", "text": sent}}}}}})
	post := "*/deliver-fix) echo '" + init + "'; echo '" + string(rec) + "' >> \"$dir/guard.jsonl\"; echo '" + use + "'; echo '" + string(res) +
		"'; echo '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":3,\"total_cost_usd\":0.05}' ;;\nesac\n"
	script := strings.Replace(string(b), "esac\n", post, 1)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// laneJob is a handover as Run gives it, for a pipeline that delivers to the
// chat with the fix line's templates and the post-it delivery skill.
func laneJob(t *testing.T, bin string, gh GitHubReads) (*Runner, *journal.Journal, *FixHandover, *string) {
	t.Helper()
	r, jr, d, j := fixJob(t, bin)
	skills := r.Config.Review.SkillsDir
	for name, tool := range map[string]string{"post-it": "mcp__chat__send", "alert-check": "mcp__chat__read"} {
		os.MkdirAll(filepath.Join(skills, name), 0o755)
		os.WriteFile(filepath.Join(skills, name, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: x\nallowed-tools: "+tool+"\n---\n# x\n"), 0o644)
	}
	dm := dmPipeline()
	pin := "{ref}"
	dm.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &pin, Required: true}
	j.Pipeline.Deliver, j.Pipeline.Delivery, j.Pipeline.LinkHosts, j.Pipeline.Notify = "on", dm.Delivery, append(dm.LinkHosts, "github.com"), []string{NotifyFix}
	j.Pipeline.Fix.Lines = lines().Lines
	r.GitHub = gh
	var learned string
	h := &FixHandover{Job: j, Dir: d, Inv: fixInv, Report: Delivered{Status: event.DeliveryPosted, Ref: "1.1", URL: "https://chat.example.com/archives/D1/p1"},
		Overview: "the overview", N: 7, learn: func(pr string) { learned = pr }}
	return r, jr, h, &learned
}

func eventTypes(t *testing.T, jr *journal.Journal, id string) []string {
	t.Helper()
	var out []string
	for _, e := range jobEvents(t, jr) {
		if e.Subject.Job == id {
			out = append(out, string(e.Type))
		}
	}
	return out
}

func TestRunFixLine(t *testing.T) {
	ctx := context.Background()
	// The shadow, in thread mode (the overview replied in the alert's own
	// thread in the team's channel): committed and kept; nothing posted
	// there, the would-be line in vidan watch.
	r, jr, h, learned := laneJob(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "fix(rules): raise the window")), fakeGitHub{})
	h.Job.Pipeline.Delivery.Thread, h.Thread = true, "9.9"
	out := r.RunFixLine(ctx, h)
	if out.Status != FixWouldPublish || *learned != FixWouldPublish {
		t.Fatalf("outcome %+v, learned %q", out, *learned)
	}
	if got := strings.Join(eventTypes(t, jr, h.Job.ID), " "); got != "fix.started stage.finished stage.finished fix.finished" {
		t.Errorf("events %s: a shadow posted", got)
	}
	evs := jobEvents(t, jr)
	var fin event.FixFinished
	json.Unmarshal(evs[len(evs)-1].Data, &fin)
	if fin.N != 10 || fin.Status != FixWouldPublish || fin.Line != "" || len(fin.Commits) != 1 || fin.Branch == "" || !strings.HasSuffix(fin.URL, "?expand=1") {
		t.Errorf("fix.finished %+v", fin)
	}
	if _, err := os.Stat(filepath.Join(h.Dir.Path, "deliver-fix")); err == nil {
		t.Error("a shadow ran a delivery session")
	}
	if _, err := os.Stat(h.Dir.Worktrees[0].Path); err == nil {
		t.Error("the worktree is still there")
	}
	items, _ := inbox.Load(ctx, jr, false)
	if len(items) != 1 || items[0].Kind != "core.fix" || !strings.Contains(items[0].Title, "fix would_publish (shadow)") ||
		!strings.Contains(items[0].Body, "Would post: 🔧 Fix ready, not pushed") {
		t.Errorf("shadow notification %+v", items)
	}
	if b, _ := os.ReadFile(filepath.Join(h.Dir.Path, "pr.md")); !strings.Contains(string(b), "Open it, filled in: https://github.com/acme/api/compare/") {
		t.Errorf("pr.md %q", b)
	}

	// Publishing, in thread mode: pushed, and the line posted in the
	// alert's own thread.
	r, jr, h, learned = laneJob(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "fix(rules): raise the window")), fakeGitHub{heads: map[string]string{}})
	h.Job.Pipeline.Fix.Publish = "on"
	h.Job.Pipeline.Delivery.Thread, h.Thread = true, "9.9"
	out = r.RunFixLine(ctx, h)
	if out.Status != FixPushed || *learned != out.URL || !strings.HasSuffix(out.URL, "?expand=1") {
		t.Fatalf("pushed: %+v, learned %q", out, *learned)
	}
	if got := strings.Join(eventTypes(t, jr, h.Job.ID), " "); got != "fix.started stage.finished stage.finished fix.pushed delivery.started delivery.finished fix.finished" {
		t.Errorf("pushed events %s", got)
	}
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(h.Dir.Path, "deliver-fix", "policy.json"))
	json.Unmarshal(b, &pol)
	if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != "9.9" {
		t.Errorf("the fix line's thread %v, want the alert's 9.9", v)
	}
	if msg, _ := os.ReadFile(filepath.Join(h.Dir.Context, "message.md")); !strings.HasPrefix(string(msg), "🛠️ Fix pushed: [open the draft PR: fix: raise the window](https://github.com/acme/api/compare/") {
		t.Errorf("fix line %q", msg)
	}
	if items, _ := inbox.Load(ctx, jr, false); len(items) != 1 || !strings.Contains(items[0].Title, "a fix is pushed") {
		t.Errorf("pushed notification %+v", items)
	}

	// The alert has a pull request: no fix session; in the shadow nothing
	// is posted either.
	open := pr(27, "", "open")
	open.Title, open.HTMLURL = "fix: x", "https://github.com/acme/api/pull/27"
	r, jr, h, learned = laneJob(t, laneCLI(t, "exit 9;", fixAnswer("fix", "code bug", "x")), fakeGitHub{open: []github.PullHead{withRef(open, "api-down-03-04-08h-59m")}})
	h.Job.Items[0].Labels["alertname"] = "ApiDown"
	out = r.RunFixLine(ctx, h)
	if out.Status != FixExists || out.Number != 27 || *learned != "https://github.com/acme/api/pull/27" {
		t.Errorf("exists: %+v, learned %q", out, *learned)
	}
	if got := strings.Join(eventTypes(t, jr, h.Job.ID), " "); got != "fix.started fix.finished" {
		t.Errorf("exists events %s", got)
	}

	// Stopped: abandoned, no fix line, no notification.
	r, jr, h, _ = laneJob(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if out := r.RunFixLine(stopped, h); out.Status != event.FixAbandoned {
		t.Errorf("stopped: %+v", out)
	}
	if got := eventTypes(t, jr, h.Job.ID); slicesContains(got, string(event.TypeDeliveryStarted)) {
		t.Errorf("a stopped fix posted its line: %v", got)
	}
	if items, _ := inbox.Load(ctx, jr, false); len(items) != 0 {
		t.Errorf("a stopped fix notified: %+v", items)
	}
}

func withRef(p github.PullHead, ref string) github.PullHead {
	p.Head.Ref = ref
	return p
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestAbandonFixes(t *testing.T) {
	ctx := context.Background()
	j, err := journal.Open(ctx, filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	add := func(id string, n int, typ event.Type, payload any) {
		e, err := Event(typ, id, n, payload, inbox.Engine, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := j.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	add("cut", 7, event.TypeFixStarted, event.FixStarted{N: 7, Pipeline: "core", Group: "g", Repo: "acme/api", Branch: "b"})
	add("cut", 8, event.TypeStageFinished, event.StageFinished{N: 8, Stage: event.StageFix, Status: event.StageFailed})
	add("done", 7, event.TypeFixStarted, event.FixStarted{N: 7, Pipeline: "core", Group: "h", Repo: "acme/api"})
	add("done", 8, event.TypeFixFinished, event.FixFinished{N: 8, Pipeline: "core", Group: "h", Status: FixSkipped})
	evs, err := AbandonFixes(ctx, j, inbox.Engine, now.Add(time.Hour))
	if err != nil || len(evs) != 1 || evs[0].Subject.Job != "cut" {
		t.Fatalf("events %+v, %v", evs, err)
	}
	var f event.FixFinished
	json.Unmarshal(evs[0].Data, &f)
	if f.N != 9 || f.Status != event.FixAbandoned || f.Branch != "b" || evs[0].DedupKey != event.JobKey("cut", 9) {
		t.Errorf("fix.finished %+v", f)
	}
	if _, err := j.Append(ctx, evs...); err != nil {
		t.Fatal(err)
	}
	if again, _ := AbandonFixes(ctx, j, inbox.Engine, now); len(again) != 0 {
		t.Errorf("abandoned twice: %d", len(again))
	}
}

// TestWorkerDropsFix: a worker without a lane, or with a full one, ends the
// handed-over fix as skipped and removes its directory.
func TestWorkerDropsFix(t *testing.T) {
	ctx := context.Background()
	r, jr, h, learned := laneJob(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	w := &Worker{Pipeline: h.Job.Pipeline, Runner: r}
	w.handOver(ctx, h)
	evs := jobEvents(t, jr)
	var f event.FixFinished
	json.Unmarshal(evs[len(evs)-1].Data, &f)
	if evs[len(evs)-1].Type != event.TypeFixFinished || f.Status != FixSkipped || *learned != "skipped" {
		t.Errorf("dropped: %s %+v, learned %q", evs[len(evs)-1].Type, f, *learned)
	}
	if _, err := os.Stat(h.Dir.Worktrees[0].Path); err == nil {
		t.Error("the dropped fix's worktree is still there")
	}
	// A full lane.
	r2, _, h2, _ := laneJob(t, laneCLI(t, raise, fixAnswer("fix", "code bug", "x")), fakeGitHub{})
	w2 := &Worker{Pipeline: h2.Job.Pipeline, Runner: r2, fixes: make(chan *FixHandover)}
	w2.handOver(ctx, h2)
	if _, err := os.Stat(h2.Dir.Worktrees[0].Path); err == nil {
		t.Error("a fix the busy lane could not take still holds its worktree")
	}
	_ = config.Pipeline{}
}
