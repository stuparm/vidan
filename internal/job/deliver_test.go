package job

import (
	"bytes"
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
	"github.com/stuparm/vidan/internal/skillset"
)

const send = "mcp__chat__send"

func dmPipeline() config.Pipeline {
	p := corePipeline()
	dm, msg := "D1", "{message}"
	p.LinkHosts = []string{"chat.example.com", "alerts.example.com"}
	p.Forbidden = []string{"projectx"}
	p.Delivery = config.Delivery{
		Stage: config.Stage{Skills: []string{"post-it"}, Model: "small", Effort: "low", Timeout: config.Span(time.Minute), MaxBudgetUSD: 1,
			Tools: []string{send}, ToolArgs: map[string]guard.Args{send: {
				"channel_id": {Value: &dm, Required: true}, "message": {Value: &msg, Required: true}}}},
		WriteTool: send, MessageCap: 4000,
		Title:        ":rotating_light: **{labels.alertname}** · {labels.severity} · [alert]({link})",
		TitleMissing: ":rotating_light: **{labels.alertname}** · {labels.severity} · [alert]({url}) (message not found)",
		Link:         &config.DeliveryLink{Tool: "mcp__chat__read", URL: "https://chat.example.com/archives/C1/p{ref_digits}"},
	}
	return p
}

// eventsWith writes a session's events.jsonl in which tool returned text.
func eventsWith(t *testing.T, tool, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	use, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_use", "id": "t1", "name": tool, "input": map[string]any{}}}}})
	res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{map[string]any{"type": "text", "text": text}}}}}})
	if err := os.WriteFile(path, append(append(use, '\n'), append(res, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMessage(t *testing.T) {
	p := dmPipeline()
	j := testJob()
	j.Items[0].URL = "https://alerts.example.com/?q=alertname%3DApiDown"
	inv := &Investigation{Summary: "| 🔴 **API down** | `eu` · ongoing |\n|---|---|\n\n_Confidence: medium_", Ref: "1796640000.000200"}

	found := eventsWith(t, "mcp__chat__read", `{"messages":[{"ts":"1796640000.000200","text":"[FIRING:1] ApiDown"}]}`)
	text, w, err := Message(p, j, inv, found)
	want := ":rotating_light: **ApiDown** · unknown · [alert](https://chat.example.com/archives/C1/p1796640000000200)\n\n" + inv.Summary
	if err != nil || w != "" || text != want {
		t.Errorf("found:\n got  %q\n want %q (%q, %v)", text, want, w, err)
	}

	// The reference counts only from the read tool's results.
	for name, events := range map[string]string{
		"another tool's result": eventsWith(t, "mcp__other__tool", `"ts":"1796640000.000200"`),
		"not in the results":    eventsWith(t, "mcp__chat__read", `{"messages":[]}`),
		"no events":             filepath.Join(t.TempDir(), "none.jsonl"),
	} {
		text, _, err := Message(p, j, inv, events)
		if err != nil || !strings.HasPrefix(text, ":rotating_light: **ApiDown** · unknown · [alert](https://alerts.example.com/?q=alertname%3DApiDown) (message not found)\n\n") {
			t.Errorf("%s: %q, %v", name, text, err)
		}
	}

	// A forbidden word anywhere withholds the summary.
	bad := *inv
	bad.Summary = "the ProjectX tool says so"
	text, w, err = Message(p, j, &bad, found)
	if err != nil || w != "projectx" || !strings.HasSuffix(text, "\n\n"+Withheld) || strings.Contains(strings.ToLower(text), "projectx") {
		t.Errorf("withheld: %q, %q, %v", text, w, err)
	}
	// The pipeline's redact expressions apply to the whole text.
	secret := *inv
	secret.Summary = "curl -H 'X-Api-Key: abc123def' failed"
	rp := p
	rp.Redact = []string{`(?i)x-api-key: *[A-Za-z0-9_-]+`}
	if text, _, _ := Message(rp, j, &secret, found); strings.Contains(text, "abc123def") || !strings.Contains(text, "curl -H '"+Redacted+"' failed") {
		t.Errorf("redact: %q", text)
	}
	// The title line of a withheld overview is posted too: it is redacted.
	rp.Redact = []string{`ApiDown`}
	if text, w, _ := Message(rp, j, &bad, found); w != "projectx" || strings.Contains(text, "ApiDown") || !strings.Contains(text, Redacted) {
		t.Errorf("withheld, redacted: %q, %q", text, w)
	}
	// The summary's links are made safe.
	leak := *inv
	leak.Summary = "see https://evil.example/x and <!here>"
	if text, _, _ := Message(p, j, &leak, found); !strings.HasSuffix(text, "see `https://evil.example/x` and `@here`") {
		t.Errorf("leak: %q", text)
	}
}

// deliveryCLI writes a fake CLI that plays a delivery session: it records
// the guard's decision on its send call where the policy logs, then sends
// and gets result (no result line when result is empty: stopped mid-call).
func deliveryCLI(t *testing.T, allow bool, result string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	init := `{"type":"system","subtype":"init","tools":["Read","Bash","ToolSearch"],"mcp_servers":[],"permissionMode":"dontAsk","model":"small-1","claude_code_version":"9.9.9"}`
	use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"` + send + `","input":{}}]}}`
	rec, _ := json.Marshal(guard.Record{ToolUseID: "t1", ToolName: send, Allow: allow, Write: true})
	script := "#!/bin/sh\nfor a; do case \"$prev\" in --settings) dir=$(dirname \"$a\");; esac; prev=$a; done\n" +
		"echo '" + init + "'\necho '" + string(rec) + "' >> \"$dir/guard.jsonl\"\necho '" + use + "'\n"
	if result != "" {
		res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{map[string]any{"type": "text", "text": result}}}}}})
		script += "echo '" + string(res) + "'\necho '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":4,\"total_cost_usd\":0.06}'\n"
	} else {
		script += "exit 1\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func newDir(t *testing.T) *Dir {
	t.Helper()
	d := &Dir{Path: t.TempDir()}
	d.Context, d.Tmp, d.Zdot = filepath.Join(d.Path, "context"), filepath.Join(d.Path, "tmp"), filepath.Join(d.Path, "zdot")
	for _, dir := range []string{d.Context, d.Tmp, d.Zdot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestDeliver(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/D1/p1796650000000100","message_context":{"message_ts":"1796650000.000100","channel_id":"D1"}}`
	for name, tt := range map[string]struct {
		allow         bool
		result        string
		status, ref   string
		allowedWrites int
	}{
		"posted":           {true, sent, event.DeliveryPosted, "1796650000.000100", 1},
		"refused":          {false, `{"error":"refused"}`, event.DeliveryFailed, "", 0},
		"stopped mid-call": {true, "", event.DeliveryUnknown, "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDir(t)
			env := Env{Claude: config.Claude{Bin: deliveryCLI(t, tt.allow, tt.result)}, Guard: "/usr/bin/true"}
			stage, out, err := Deliver(context.Background(), env, d, dmPipeline(), skillset.Set{}, "the text\n", Target{})
			if err != nil {
				t.Fatal(err)
			}
			if out.Status != tt.status || out.Ref != tt.ref || out.AllowedWrites != tt.allowedWrites || out.TextSHA == "" {
				t.Errorf("delivered %+v (stage %+v)", out, stage)
			}
			if b, _ := os.ReadFile(filepath.Join(d.Context, "message.md")); string(b) != "the text\n" {
				t.Errorf("message.md %q", b)
			}
			var p guard.Policy
			b, _ := os.ReadFile(filepath.Join(stage.Dir, "policy.json"))
			if err := json.Unmarshal(b, &p); err != nil || p.WriteTool != send || *p.MCP[send]["message"].Value != "the text\n" ||
				p.MaxCalls[guard.Bash] != waitCalls || len(p.Roots) != 1 || p.Forbidden[0] != "projectx" {
				t.Errorf("policy %s", b)
			}
		})
	}
}

// TestDeliverThread: an argument pinned to {ref} gets the thread to reply
// in, and is dropped when there is none (a new message).
func TestDeliverThread(t *testing.T) {
	p := dmPipeline()
	ref := "{ref}"
	p.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &ref, Required: true}
	sent := `{"message_link":"https://chat.example.com/archives/D1/p2","message_context":{"message_ts":"2.2","channel_id":"D1"}}`
	for _, thread := range []string{"1796650000.000100", ""} {
		d := newDir(t)
		env := Env{Claude: config.Claude{Bin: deliveryCLI(t, true, sent)}, Guard: "/usr/bin/true"}
		stage, out, err := Deliver(context.Background(), env, d, p, skillset.Set{}, "note\n", Target{Ref: thread})
		if err != nil || out.Status != event.DeliveryPosted {
			t.Fatalf("thread %q: %+v, %v", thread, out, err)
		}
		var pol guard.Policy
		b, _ := os.ReadFile(filepath.Join(stage.Dir, "policy.json"))
		if err := json.Unmarshal(b, &pol); err != nil {
			t.Fatal(err)
		}
		arg, ok := pol.MCP[send]["thread_ts"]
		switch {
		case thread != "" && (!ok || *arg.Value != thread):
			t.Errorf("thread_ts %+v, want %s", arg, thread)
		case thread == "" && ok:
			t.Errorf("thread_ts kept for a new message: %+v", arg)
		}
		prompt, _ := os.ReadFile(filepath.Join(stage.Dir, "prompt.md"))
		if thread != "" && !strings.Contains(string(prompt), "thread_ts `"+thread+"`") {
			t.Errorf("prompt %q", prompt)
		}
	}
	// Thread mode keeps the thread: without one no session runs, nothing is
	// written, and the pin is never dropped.
	p.Delivery.Thread = true
	d := newDir(t)
	marker := filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := Env{Claude: config.Claude{Bin: bin}, Guard: "/usr/bin/true"}
	stage, out, err := Deliver(context.Background(), env, d, p, skillset.Set{}, "note\n", Target{})
	if err != nil || out.Status != event.DeliveryFailed || out.Reason != NoThread || out.AllowedWrites != 0 {
		t.Fatalf("thread mode without a thread: %+v, %v", out, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("thread mode without a thread ran a session")
	}
	if _, err := os.Stat(filepath.Join(stage.Dir, "policy.json")); err == nil {
		t.Error("thread mode without a thread wrote a policy")
	}
}

// TestDeliverNoLink: a chat write whose result names no link has no link:
// the item's own page is not where the message went.
func TestDeliverNoLink(t *testing.T) {
	env := Env{Claude: config.Claude{Bin: deliveryCLI(t, true, `{"ok":true}`)}, Guard: "/usr/bin/true"}
	_, out, err := Deliver(context.Background(), env, newDir(t), dmPipeline(), skillset.Set{}, "note\n",
		Target{Key: "a1", URL: "https://alerts.example.com/a1"})
	if err != nil || out.Status != event.DeliveryPosted || out.URL != "" {
		t.Fatalf("delivered %+v, %v", out, err)
	}
}

// TestDeliverKey: an argument pinned to {key} gets the item's key (a
// ticket's comment tool writes to that ticket); a posted write whose result
// names no link takes the item's own page as its link.
func TestDeliverKey(t *testing.T) {
	p := dmPipeline()
	const tool = "mcp__tracker__comment"
	key, msg := "{key}", "{message}"
	p.Delivery.Tools, p.Delivery.WriteTool = []string{tool}, tool
	p.Delivery.ToolArgs = map[string]guard.Args{tool: {"issueId": {Value: &key, Required: true}, "body": {Value: &msg, Required: true}}}
	d := newDir(t)
	bin := deliveryCLI(t, true, `{"id":"c-1","body":"note"}`)
	b, _ := os.ReadFile(bin)
	if err := os.WriteFile(bin, bytes.ReplaceAll(b, []byte(send), []byte(tool)), 0o755); err != nil {
		t.Fatal(err)
	}
	env := Env{Claude: config.Claude{Bin: bin}, Guard: "/usr/bin/true"}
	stage, out, err := Deliver(context.Background(), env, d, p, skillset.Set{}, "note\n", Target{Key: "T-7", URL: "https://tickets.example.com/T-7"})
	if err != nil || out.Status != event.DeliveryPosted || out.URL != "https://tickets.example.com/T-7" {
		t.Fatalf("delivered %+v, %v", out, err)
	}
	var pol guard.Policy
	pb, _ := os.ReadFile(filepath.Join(stage.Dir, "policy.json"))
	if err := json.Unmarshal(pb, &pol); err != nil || *pol.MCP[tool]["issueId"].Value != "T-7" || *pol.MCP[tool]["body"].Value != "note\n" {
		t.Errorf("policy %s", pb)
	}
}
