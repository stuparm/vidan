package job

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/source"
)

const search = "mcp__chat__search"

// sourceCLI plays a session source's poll: one search call per result, each
// allowed by the guard unless refused lists its index, then answer as the
// structured output.
func sourceCLI(t *testing.T, results []string, refused map[int]bool, answer string) string {
	t.Helper()
	init := `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"small-1","claude_code_version":"9.9.9"}`
	script := "#!/bin/sh\nfor a; do case \"$prev\" in --settings) dir=$(dirname \"$a\");; esac; prev=$a; done\necho '" + init + "'\n"
	for i, text := range results {
		id := fmt.Sprintf("s%d", i)
		rec, _ := json.Marshal(guard.Record{ToolUseID: id, ToolName: search, Allow: !refused[i]})
		use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + search + `","input":{}}]}}`
		// A call the guard refused never runs: its result is the refusal.
		res, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": refused[i],
				"content": []any{map[string]any{"type": "text", "text": text}}}}}})
		script += "echo '" + string(rec) + "' >> \"$dir/guard.jsonl\"; echo '" + use + "'; echo '" + string(res) + "'\n"
	}
	out := `{"type":"result","subtype":"success","num_turns":5,"total_cost_usd":0.005,"structured_output":` + answer + `}`
	script += "echo '" + out + "'\n"
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// sourceAsker returns an asker on bin, with a skill that asks for the search
// tool, and its source.
func sourceAsker(t *testing.T, bin string, minCalls int) (*SourceAsker, config.Source) {
	t.Helper()
	skills := t.TempDir()
	sk := filepath.Join(skills, "find-asks")
	if err := os.MkdirAll(sk, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: find-asks\ndescription: finds asks\nallowed-tools: " + search + "\n---\n# Find the asks\n"
	if err := os.WriteFile(filepath.Join(sk, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	src := config.Source{Every: config.Span(3 * time.Minute), Timeout: config.Span(time.Minute), Session: &config.SourceSession{
		Stage: config.Stage{Skills: []string{"find-asks"}, Model: "small", Effort: "low", MaxBudgetUSD: 0.05,
			Tools: []string{search}, ToolArgs: map[string]guard.Args{search: {"query": {Match: ".+", Required: true}}}},
		MinCalls: minCalls, Vars: map[string]string{"EMOJI": "phone"},
	}}
	return &SourceAsker{Env: Env{Claude: config.Claude{Bin: bin}, Guard: "/usr/bin/true"}, StateDir: t.TempDir(), Name: "asks",
		SkillsDir: skills}, src
}

const sourceAnswer = `{"complete":true,"items":[` +
	`{"key":"C1:1.1","occurred_at":"2026-12-14T09:30:00+01:00","url":"https://chat.example/m/1","title":"review",` +
	`"data":{"text":"please <https://github.com/acme/api/pull/7|#7>"}},` +
	`{"key":"C1:2.2","occurred_at":"2026-12-14T09:31:00+01:00","url":"https://chat.example/m/2","title":"made up",` +
	`"data":{"text":"https://github.com/acme/api/pull/99"}}]}`

func TestSourceAsker(t *testing.T) {
	ctx := context.Background()
	req := source.Request{Op: "poll", Protocol: source.Protocol, Now: time.Date(2026, 12, 14, 9, 33, 0, 0, time.UTC)}
	results := []string{
		"1. https://chat.example/m/1 please <https://github.com/acme/api/pull/7|#7>",
		"2. https://chat.example/m/2 nothing else",
	}

	a, src := sourceAsker(t, sourceCLI(t, results, nil, sourceAnswer), 2)
	ans, _, err := a.Ask(ctx, src, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(ans.Items) != 1 || ans.Items[0].Key != "C1:1.1" || !ans.Unreadable["C1:2.2"] {
		t.Fatalf("answer = %+v, want the made-up link's item dropped", ans)
	}
	if len(ans.Problems) != 1 || !strings.Contains(ans.Problems[0].Reason, "pull/99") {
		t.Errorf("problems = %+v", ans.Problems)
	}
	// The session got the settings and could only read.
	dirs, _ := filepath.Glob(filepath.Join(a.StateDir, "sources", "asks", "*", "poll"))
	if len(dirs) != 1 {
		t.Fatalf("poll dirs = %v", dirs)
	}
	prompt, _ := os.ReadFile(filepath.Join(dirs[0], "prompt.md"))
	if !strings.Contains(string(prompt), "- EMOJI: phone") || !strings.Contains(string(prompt), "- NOW: ") {
		t.Errorf("prompt = %s", prompt)
	}

	for name, tt := range map[string]struct {
		results []string
		refused map[int]bool
		want    string
	}{
		"too few calls":        {results[:1], nil, "made 1 call(s)"},
		"no call at all":       {nil, nil, "made 0 call(s)"},
		"a refused call":       {results, map[int]bool{1: true}, "made 1 call(s)"},
		"an empty answer only": {nil, nil, "a poll needs 2"},
		"not finished":         {results, nil, "did not finish"},
	} {
		t.Run(name, func(t *testing.T) {
			answer := sourceAnswer
			switch name {
			case "an empty answer only":
				answer = `{"complete":true,"items":[]}`
			case "not finished":
				answer = `{"complete":false,"items":[]}`
			}
			a, src := sourceAsker(t, sourceCLI(t, tt.results, tt.refused, answer), 2)
			if _, _, err := a.Ask(ctx, src, req); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Ask = %v, want an error saying %q", err, tt.want)
			}
		})
	}
}

// The check of a session source's answer: each link of an item must be one
// a tool returned, whole; only a title or brief may end in one cut short.
func TestUnseenLink(t *testing.T) {
	seen := seenLinks([]string{
		"1. https://chat.example/m/1 please <https://github.com/acme/api/pull/123|#123>",
		`{"text":"see https:\/\/github.com\/acme\/web\/pull\/5\nok","link":"https://chat.example/m/2?t=1\u0026cid=C1"}`,
	})
	data := func(text string) json.RawMessage { b, _ := json.Marshal(map[string]string{"text": text}); return b }
	for _, c := range []struct {
		name string
		it   source.Item
		want string
	}{
		{"a link the data holds, then an escape", source.Item{Data: data("https://github.com/acme/api/pull/123\nthanks")}, ""},
		{"a link shortened", source.Item{Data: data("https://github.com/acme/api/pull/12")}, "https://github.com/acme/api/pull/12"},
		{"an escaped result", source.Item{URL: "https://chat.example/m/2?t=1&cid=C1", Data: data("https://github.com/acme/web/pull/5.")}, ""},
		{"a title cut in a link", source.Item{Title: "please https://github.com/acme/api/pull/12…"}, ""},
		{"a title with a short link inside", source.Item{Title: "https://github.com/acme/api/pull/12 and more"}, "https://github.com/acme/api/pull/12"},
		{"a brief ending in a made-up link", source.Item{Brief: "see https://github.com/acme/api/pull/77"}, "https://github.com/acme/api/pull/77"},
		{"a JSON result's link cut at its escape", source.Item{URL: "https://chat.example/m/2?t=1"}, "https://chat.example/m/2?t=1"},
	} {
		if got := unseenLink(c.it, seen); got != c.want {
			t.Errorf("%s: unseenLink = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestPrune keeps the newest poll directories and any whose lock is held.
func TestPrune(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"20261214T090000Z", "20261214T090300Z", "20261214T090600Z", "20261214T090900Z"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	held, err := session.TakeLock(filepath.Join(root, "20261214T090000Z"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	prune(root, 2)
	entries, _ := os.ReadDir(root)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, ",") != "20261214T090000Z,20261214T090600Z,20261214T090900Z" {
		t.Errorf("left = %v", left)
	}
}
