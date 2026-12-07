package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/outbound"
)

// pipelineConfig is a valid configuration with one source and one pipeline;
// each test case changes one part of it.
const pipelineConfig = `
github:
  repos:
    acme/api:
      discover: ["is:pr is:open review-requested:@me"]
      local_dir: /tmp/acme-api
      base: main
review:
  skills_dir: /tmp/skills
  claude:
    bin: /usr/local/bin/claude
    min_version: 2.1.0
    max_version: 2.1.999
    expect_org: Acme
    model: big
    max_budget_usd: 5
    timeout: 20m
    allowed_tools: [mcp__tracker__get_ticket]
    tool_args:
      mcp__tracker__get_ticket:
        id: {match: "T-[0-9]+", required: true}
sources:
  alerts:
    exec: [sources/alerts.py, --team, core]
    env: {ALERTS_URL: "https://alerts.example.com"}
pipelines:
  - name: core-alerts
    source: alerts
    match: [{labels: [team], values: [core]}]
    only: [{labels: [deployment], values: [prod]}]
    deliver: dry
    budget: {count: 60, interval: 24h}
    verdicts: {impact: "R", degraded: "O", noise: "Y", recovered: "G"}
    notify: [failed, unknown, impact]
    knowledge: {key: "{labels.alertname}"}
    vars: {dashboard: "https://dash.example.com"}
    redact: ["x-access-key: (\\S+)"]
    link_hosts: [chat.example.com, github.com]
    forbidden: [projectx]
    repos: [acme/api]
    investigate:
      skills: [alert-investigate]
      model: big
      effort: xhigh
      timeout: 10m
      max_budget_usd: 5
      env: {DATA_ACCOUNT: me}
    delivery:
      skills: [alert-post]
      model: small
      effort: low
      timeout: 3m
      max_budget_usd: 1
      tools: [mcp__chat__read_channel, mcp__chat__send_message]
      tool_args:
        mcp__chat__read_channel:
          channel_id: {value: "C123", required: true}
          oldest: {match: "[0-9.]+"}
          limit: {type: number}
        mcp__chat__send_message:
          channel_id: {value: "C123", required: true}
          thread_ts: {match: "[0-9]+\\.[0-9]+", required: true}
          message: {value: "{message}", required: true}
      write_tool: mcp__chat__send_message
`

func TestLoadPipelines(t *testing.T) {
	path := writeConfig(t, pipelineConfig)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := c.Sources["alerts"]
	if s.Exec[0] != filepath.Join(filepath.Dir(path), "sources", "alerts.py") || s.Exec[1] != "--team" {
		t.Errorf("exec = %q: the executable is not resolved against the configuration's directory", s.Exec)
	}
	if s.Every != defaultSourceEvery || s.Timeout != defaultSourceTimeout {
		t.Errorf("source defaults = %s, %s", s.Every, s.Timeout)
	}
	if c.MaxConcurrentRuns != DefaultMaxConcurrent {
		t.Errorf("max_concurrent_runs = %d", c.MaxConcurrentRuns)
	}
	p := c.Pipelines[0]
	if p.Cooldown != Span(30*time.Minute) || p.MaxAge != p.Cooldown || p.MaxQueueAge != p.Cooldown {
		t.Errorf("cooldown defaults = %s %s %s", p.Cooldown, p.MaxAge, p.MaxQueueAge)
	}
	if p.Notes.Count != defaultNotesCount || p.Notes.Repeat != DefaultRepeatNote || p.Notes.Skip != DefaultSkipNote {
		t.Errorf("notes defaults = %+v", p.Notes)
	}
	if *p.ShadowMaxUtilization != 0.8 || p.Delivery.MessageCap != 4000 {
		t.Errorf("shadow %v, cap %d", *p.ShadowMaxUtilization, p.Delivery.MessageCap)
	}
	if c.GitHub.Repos["acme/api"].Base != "main" || p.Delivery.WriteTool != "mcp__chat__send_message" || p.Delivery.Model != "small" {
		t.Errorf("pipeline = %+v", p)
	}
	// Notify defaults to failed and unknown.
	c2, err := Load(writeConfig(t, strings.Replace(pipelineConfig, "    notify: [failed, unknown, impact]\n", "", 1)))
	if err != nil || strings.Join(c2.Pipelines[0].Notify, ",") != "failed,unknown" {
		t.Errorf("notify default = %v, %v", c2.Pipelines[0].Notify, err)
	}
	// A knowledge directory, read-only, is made absolute.
	c3, err := Load(writeConfig(t, strings.Replace(pipelineConfig, `knowledge: {key: "{labels.alertname}"}`,
		`knowledge: {key: "{labels.alertname}", dir: other/knowledge, read_only: true}`, 1)))
	if err != nil || !filepath.IsAbs(c3.Pipelines[0].Knowledge.Dir) || !*c3.Pipelines[0].Knowledge.ReadOnly {
		t.Errorf("knowledge = %+v, %v", c3.Pipelines[0].Knowledge, err)
	}
}

func TestLoadPipelinesRefuses(t *testing.T) {
	for name, tt := range map[string]struct{ old, new, want string }{
		"source name with a slash": {"  alerts:\n    exec", "  al/erts:\n    exec", "no '/'"},
		"exec not a path":          {"exec: [sources/alerts.py,", "exec: [python3,", "is not a path"},
		"no exec":                  {"    exec: [sources/alerts.py, --team, core]\n", "", "exec is required"},
		"every too short":          {"    env: {ALERTS_URL", "    every: 1s\n    env: {ALERTS_URL", "every 1s is below"},
		"timeout not shorter":      {"    env: {ALERTS_URL", "    every: 10s\n    timeout: 10s\n    env: {ALERTS_URL", "shorter than every"},
		"vidan's variable":         {"ALERTS_URL:", "VIDAN_AT:", "is set by vidan"},
		"source unused":            {"    source: alerts\n", "    source: other\n", "used by no pipeline"},
		"pipeline name with a dot": {"name: core-alerts", "name: core.alerts", "may hold only a-z"},
		"pipeline name too long":   {"name: core-alerts", "name: " + strings.Repeat("a", 21), "may hold only a-z"},
		"fix stage":                {"    deliver: dry\n", "    deliver: dry\n    fix: {repos: [acme/api]}\n", "fix stages come with a later version"},
		"no deliver":               {"    deliver: dry\n", "", "use off, dry or on"},
		"deliver yes":              {"deliver: dry", "deliver: yes", "use off, dry or on"},
		"no budget":                {"    budget: {count: 60, interval: 24h}\n", "", "budget needs a positive count"},
		"unlimited budget":         {"count: 60, interval", "count: -1, interval", "budget needs a positive count"},
		"no verdicts":              {"    verdicts: {impact: \"R\", degraded: \"O\", noise: \"Y\", recovered: \"G\"}\n", "", "verdicts lists none"},
		"reserved verdict":         {"impact: \"R\",", "failed: \"R\", impact: \"R\",", "a kind vidan uses itself"},
		"notify unknown":           {"notify: [failed, unknown, impact]", "notify: [failed, posted]", "neither failed, unknown nor one of the verdicts"},
		"knowledge key":            {`key: "{labels.alertname}"`, `key: "{whatever}"`, "use {group}, {source} or {labels.<name>}"},
		"knowledge key text":       {`key: "{labels.alertname}"`, `key: "a/{group}"`, "literal parts"},
		"knowledge dir unstated":   {`knowledge: {key: "{labels.alertname}"}`, `knowledge: {key: "{labels.alertname}", dir: /tmp/k}`, "read_only is required"},
		"bad redact":               {`redact: ["x-access-key: (\\S+)"]`, `redact: ["("]`, "redact[0]"},
		"bad link host":            {"link_hosts: [chat.example.com", "link_hosts: [Chat.Example.com", "not a lower-case host name"},
		"empty forbidden":          {"forbidden: [projectx]", `forbidden: [" "]`, "forbidden[0] is empty"},
		"repo not watched":         {"repos: [acme/api]", "repos: [acme/web]", "is not one of github.repos"},
		"repo without base":        {"      base: main\n", "", "base is required"},
		"base with dashes":         {"base: main", "base: -main", "is not a branch name"},
		"base with dots":           {"base: main", "base: a..b", "is not a branch name"},
		"shadow over 1":            {"    repos: [acme/api]\n", "    repos: [acme/api]\n    shadow_max_utilization: 1.5\n", "shadow_max_utilization 1.5"},
		"investigate no model":     {"      model: big\n      effort: xhigh", "      effort: xhigh", "investigate.model is required"},
		"investigate no skills":    {"      skills: [alert-investigate]\n", "", "investigate.skills lists none"},
		"investigate no budget":    {"      max_budget_usd: 5\n      env: {DATA_ACCOUNT", "      env: {DATA_ACCOUNT", "investigate.max_budget_usd is required"},
		"investigate placeholder": {"      env: {DATA_ACCOUNT: me}\n", "      env: {DATA_ACCOUNT: me}\n      tools: [mcp__data__q]\n      tool_args:\n        mcp__data__q:\n          q: {value: \"{message}\"}\n",
			"is not a placeholder this tool may use"},
		"investigate tool no rules": {"      env: {DATA_ACCOUNT: me}\n", "      env: {DATA_ACCOUNT: me}\n      tools: [mcp__data__q]\n", "has no rules for mcp__data__q"},
		"no write tool":             {"      write_tool: mcp__chat__send_message\n", "", "write_tool is required"},
		"write tool not in tools":   {"write_tool: mcp__chat__send_message", "write_tool: mcp__chat__other", "is not in tools"},
		"write tool in a review":    {"allowed_tools: [mcp__tracker__get_ticket]", "allowed_tools: [mcp__tracker__get_ticket, mcp__chat__send_message]", "only a delivery may write"},
		"text not the message":      {`message: {value: "{message}", required: true}`, `message: {value: "Note: {message}", required: true}`, "exactly {message}"},
		"text optional":             {`message: {value: "{message}", required: true}`, `message: {value: "{message}"}`, "exactly {message}"},
		"write tool boolean":        {"          message: {value: \"{message}\", required: true}\n", "          message: {value: \"{message}\", required: true}\n          reply_broadcast: {type: boolean}\n", "may not be a boolean"},
		"write tool names vidan": {`channel_id: {value: "C123", required: true}
          thread_ts`, `channel_id: {value: "C-vidan", required: true}
          thread_ts`, "which vidan never writes"},
		"write tool twice": {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      max_calls: {mcp__chat__send_message: 2}\n", "the write tool runs once"},
		"read tool placeholder": {`channel_id: {value: "C123", required: true}
          oldest`, `channel_id: {value: "{ref}", required: true}
          oldest`, "is not a placeholder this tool may use"},
		"message cap too big": {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      message_cap: 9000\n", "message_cap 9000"},
		"note placeholder":    {"    deliver: dry\n", "    deliver: dry\n    notes: {repeat: \"again {count}\"}\n", "{count} is not one of its placeholders"},
		"note names vidan":    {"    deliver: dry\n", "    deliver: dry\n    notes: {skip: \"Vidan skipped {reason}\"}\n", "which vidan never writes"},
		"note forbidden word": {"    deliver: dry\n", "    deliver: dry\n    notes: {skip: \"ProjectX skipped {reason}\"}\n", "projectx"},
		"no claude":           {"  claude:\n    bin: /usr/local/bin/claude", "  claudex:\n    bin: /usr/local/bin/claude", "field claudex not found"},
		"no skills dir":       {"  skills_dir: /tmp/skills\n", "", "need review.skills_dir"},
		"concurrency":         {"sources:\n", "max_concurrent_runs: 20\nsources:\n", "max_concurrent_runs 20"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(pipelineConfig, tt.old) {
				t.Fatalf("the base configuration has no %q", tt.old)
			}
			_, err := Load(writeConfig(t, strings.Replace(pipelineConfig, tt.old, tt.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load = %v, want an error saying %q", err, tt.want)
			}
		})
	}
}

// TestPipelinesNeedClaude: a pipeline without review.claude is refused (the
// strict decoder catches a misspelt key; this catches a missing one).
func TestPipelinesNeedClaude(t *testing.T) {
	start := strings.Index(pipelineConfig, "  claude:\n")
	end := strings.Index(pipelineConfig, "sources:\n")
	noClaude := pipelineConfig[:start] + pipelineConfig[end:]
	noClaude = strings.Replace(noClaude, "review:\n  skills_dir: /tmp/skills\n", "review:\n  skills_dir: /tmp/skills\n", 1)
	if _, err := Load(writeConfig(t, noClaude)); err == nil || !strings.Contains(err.Error(), "pipelines need review.claude") {
		t.Errorf("Load = %v, want pipelines to need review.claude", err)
	}
}

// TestDefaultNotesNeverNameVidan: what vidan writes by default names no
// forbidden word.
func TestDefaultNotesNeverNameVidan(t *testing.T) {
	for _, text := range []string{DefaultRepeatNote, DefaultSkipNote} {
		if w, found := outbound.Forbidden(text); found {
			t.Errorf("a default note holds %q: %q", w, text)
		}
	}
}

// TestVerdictKindLength: a notification kind <pipeline>.<verdict> may be at
// most 40 characters, which only the longest names together pass.
func TestVerdictKindLength(t *testing.T) {
	long := strings.Replace(pipelineConfig, "name: core-alerts", "name: "+strings.Repeat("p", 20), 1)
	long = strings.Replace(long, "impact: \"R\",", strings.Repeat("v", 20)+": \"R\", impact: \"R\",", 1)
	if _, err := Load(writeConfig(t, long)); err == nil || !strings.Contains(err.Error(), "over 40 characters") {
		t.Errorf("Load = %v, want the 41-character kind refused", err)
	}
}
