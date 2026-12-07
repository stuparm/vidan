package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceConfig writes a configuration with one source, the script body, and
// the least pipeline that uses it, and points VIDAN_CONFIG at it.
func sourceConfig(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alerts.sh"), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	text := `github:
  repos:
    acme/api:
      discover: ["q"]
review:
  review_count: 0
  skills_dir: ` + dir + `
  claude:
    bin: /usr/local/bin/claude
    min_version: 2.1.0
    max_version: 2.1.999
    expect_org: Acme
    model: big
    max_budget_usd: 5
    timeout: 20m
sources:
  alerts:
    exec: [./alerts.sh]
pipelines:
  - name: core-alerts
    source: alerts
    deliver: off
    budget: {count: 60, interval: 24h}
    verdicts: {impact: "R"}
    investigate: {skills: [alert-investigate], model: big, timeout: 10m, max_budget_usd: 5}
    delivery:
      skills: [alert-post]
      model: small
      timeout: 3m
      max_budget_usd: 1
      tools: [mcp__chat__send_message]
      tool_args:
        mcp__chat__send_message:
          channel_id: {value: "C123", required: true}
          message: {value: "{message}", required: true}
      write_tool: mcp__chat__send_message
`
	path := filepath.Join(dir, "vidan.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VIDAN_CONFIG", path)
	// The command must not touch the journal or the state directory.
	t.Setenv("VIDAN_STATE_DIR", filepath.Join(dir, "state"))
}

func TestSourceTest(t *testing.T) {
	sourceConfig(t, `echo 'slow server' >&2
echo '{"complete":true,"cursor":"c9","items":[
 {"key":"fp1","group":"ApiDown","title":"API down","occurred_at":"2026-12-07T10:00:00Z","data":{"a":1}},
 {"key":"fp2","occurred_at":"later"}
]}'`)
	var out bytes.Buffer
	if err := run(context.Background(), []string{"source", "test", "alerts"}, &out, nil); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"source alerts: 1 items, complete", `cursor: "c9"`, "problems: 1 dropped, 0 cut, 0 removed",
		`item 1 "fp2": dropped occurred_at: occurred_at is not an RFC 3339 time`, "fp1", "ApiDown", "7 B", "API down",
		"stderr (the first 4096 bytes):\n  slow server"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	if _, err := os.Stat(os.Getenv("VIDAN_STATE_DIR")); !os.IsNotExist(err) {
		t.Errorf("the state directory was created: %v", err)
	}

	out.Reset()
	if err := run(context.Background(), []string{"source", "test", "--json", "alerts"}, &out, nil); err != nil {
		t.Fatal(err)
	}
	var j struct {
		Source string `json:"source"`
		Answer struct {
			Items []struct {
				Key  string          `json:"key"`
				Data json.RawMessage `json:"data"`
			} `json:"items"`
			Problems []struct{ Action string } `json:"problems"`
		} `json:"answer"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal(out.Bytes(), &j); err != nil {
		t.Fatal(err, out.String())
	}
	var data bytes.Buffer
	if len(j.Answer.Items) == 1 {
		json.Compact(&data, j.Answer.Items[0].Data)
	}
	if j.Source != "alerts" || len(j.Answer.Items) != 1 || data.String() != `{"a":1}` ||
		len(j.Answer.Problems) != 1 || strings.TrimSpace(j.Stderr) != "slow server" {
		t.Errorf("json %+v", j)
	}
}

func TestSourceTestFails(t *testing.T) {
	sourceConfig(t, "echo 'no route to host' >&2; exit 2")
	var out bytes.Buffer
	err := run(context.Background(), []string{"source", "test", "alerts"}, &out, nil)
	if err == nil || !strings.Contains(err.Error(), "source alerts: the source failed: exit status 2: no route to host") {
		t.Errorf("err %v", err)
	}
	if !strings.Contains(out.String(), "no route to host") {
		t.Errorf("output %q, want the stderr", out.String())
	}
	if err := run(context.Background(), []string{"source", "test", "tickets"}, &out, nil); err == nil ||
		!strings.Contains(err.Error(), `no source "tickets"`) || !strings.Contains(err.Error(), "its sources: alerts") {
		t.Errorf("err %v", err)
	}
	if err := run(context.Background(), []string{"source", "test"}, &out, nil); err == nil {
		t.Error("no name: no error")
	}
}
