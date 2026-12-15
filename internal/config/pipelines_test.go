package config

import (
	"os"
	"path/filepath"
	"slices"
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
    redact: ["x-api-key: (\\S+)"]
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
          thread_ts: {value: "{ref}", required: true}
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
	// A rule's name defaults to its first label.
	if p.Only[0].Name != "deployment" || p.Match[0].Name != "team" {
		t.Errorf("rule names = %q, %q", p.Only[0].Name, p.Match[0].Name)
	}
	c4, err := Load(writeConfig(t, strings.Replace(pipelineConfig, "only: [{labels: [deployment]", "only: [{name: env, labels: [deployment]", 1)))
	if err != nil || c4.Pipelines[0].Only[0].Name != "env" {
		t.Errorf("a named rule = %+v, %v", c4.Pipelines[0].Only, err)
	}
	// Tag rules, and the ticket switches.
	c5, err := Load(writeConfig(t, strings.Replace(strings.Replace(pipelineConfig,
		"match: [{labels: [team], values: [core]}]", "match: [{tags: [\"Area/Server\", bug]}, {exclude_tags: [Duplicate]}]", 1),
		"    deliver: dry\n", "    deliver: dry\n    once: true\n    settle: 5m\n    ignore_older: 72h\n    window: {before: 2h, max: 3h}\n", 1)))
	if err != nil {
		t.Fatalf("tag rules: %v", err)
	}
	if p5 := c5.Pipelines[0]; p5.Match[0].Name != "matching" || p5.Match[1].Name != "" || !p5.Once ||
		p5.Settle != Span(5*time.Minute) || p5.IgnoreOlder != Span(72*time.Hour) || p5.Window.Max != Span(3*time.Hour) {
		t.Errorf("tag rules = %+v", p5)
	}
	// A repository only a pipeline reads needs no discovery queries; one no
	// pipeline reads does.
	readOnly := strings.Replace(pipelineConfig, "      base: main\n", "      base: main\n    acme/web:\n      local_dir: /tmp/acme-web\n      base: main\n", 1)
	if _, err := Load(writeConfig(t, strings.Replace(readOnly, "repos: [acme/api]", "repos: [acme/api, acme/web]", 1))); err != nil {
		t.Errorf("a repository only a pipeline reads: %v", err)
	}
	if _, err := Load(writeConfig(t, readOnly)); err == nil || !strings.Contains(err.Error(), "github.repos[acme/web].discover lists no queries") {
		t.Errorf("a repository nothing reads or discovers: %v", err)
	}
	// Thread mode: the overview replies in the thread of the item's message.
	thread := strings.Replace(strings.Replace(pipelineConfig, "      env: {DATA_ACCOUNT: me}\n",
		"      env: {DATA_ACCOUNT: me}\n      tools: [mcp__chat__read_channel]\n      tool_args:\n        mcp__chat__read_channel:\n          channel_id: {value: \"C123\", required: true}\n", 1),
		"      write_tool: mcp__chat__send_message\n",
		"      write_tool: mcp__chat__send_message\n      thread: true\n      link: {tool: mcp__chat__read_channel, url: \"https://chat.example.com/archives/C123/p{ref_digits}\"}\n      find:\n        skills: [alert-find]\n        model: small\n        timeout: 1m\n        max_budget_usd: 0.5\n        tools: [mcp__chat__read_channel]\n        tool_args:\n          mcp__chat__read_channel:\n            channel_id: {value: \"C123\", required: true}\n", 1)
	if c6, err := Load(writeConfig(t, thread)); err != nil || !c6.Pipelines[0].Delivery.Thread || c6.Pipelines[0].Delivery.Find.Model != "small" {
		t.Errorf("thread mode: %v", err)
	}
	// A find stage only reads: it may not list a claim's write tool.
	findWrites := strings.NewReplacer(
		"        tools: [mcp__chat__read_channel]\n", "        tools: [mcp__chat__read_channel, mcp__tracker__assign]\n",
		"            channel_id: {value: \"C123\", required: true}\n",
		"            channel_id: {value: \"C123\", required: true}\n          mcp__tracker__assign:\n            id: {value: x, required: true}\n",
		"    deliver: dry\n", "    deliver: dry\n"+claimBlock).Replace(thread)
	if _, err := Load(writeConfig(t, findWrites)); err == nil || !strings.Contains(err.Error(), "claim.write_tool mcp__tracker__assign is also a tool that reads") {
		t.Errorf("a find stage with a claim's write tool: %v", err)
	}
	// Notify defaults to failed and unknown.
	c2, err := Load(writeConfig(t, strings.Replace(pipelineConfig, "    notify: [failed, unknown, impact]\n", "", 1)))
	if err != nil || strings.Join(c2.Pipelines[0].Notify, ",") != "failed,unknown,answered" {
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
		"no deliver":               {"    deliver: dry\n", "", "use off, dry or on"},
		"deliver yes":              {"deliver: dry", "deliver: yes", "use off, dry or on"},
		"no budget":                {"    budget: {count: 60, interval: 24h}\n", "", "budget needs a positive count"},
		"unlimited budget":         {"count: 60, interval", "count: -1, interval", "budget needs a positive count"},
		"no verdicts":              {"    verdicts: {impact: \"R\", degraded: \"O\", noise: \"Y\", recovered: \"G\"}\n", "", "verdicts lists none"},
		"reserved verdict":         {"impact: \"R\",", "failed: \"R\", impact: \"R\",", "a kind vidan uses itself"},
		"verdict symbol text":      {"impact: \"R\",", "impact: \"red!\",", "verdicts[impact] \"red!\" is not one symbol"},
		"notify unknown":           {"notify: [failed, unknown, impact]", "notify: [failed, posted]", "neither failed, unknown, answered, fix (with a fix block) nor one of the verdicts"},
		"knowledge key":            {`key: "{labels.alertname}"`, `key: "{whatever}"`, "use {group}, {source} or {labels.<name>}"},
		"knowledge key text":       {`key: "{labels.alertname}"`, `key: "a/{group}"`, "literal parts"},
		"knowledge dir unstated":   {`knowledge: {key: "{labels.alertname}"}`, `knowledge: {key: "{labels.alertname}", dir: /tmp/k}`, "read_only is required"},
		"bad redact":               {`redact: ["x-api-key: (\\S+)"]`, `redact: ["("]`, "redact[0]"},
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
		"investigate tool no rules":  {"      env: {DATA_ACCOUNT: me}\n", "      env: {DATA_ACCOUNT: me}\n      tools: [mcp__data__q]\n", "has no rules for mcp__data__q"},
		"no write tool":              {"      write_tool: mcp__chat__send_message\n", "", "write_tool is required"},
		"write tool not in tools":    {"write_tool: mcp__chat__send_message", "write_tool: mcp__chat__other", "is not in tools"},
		"write tool in a review":     {"allowed_tools: [mcp__tracker__get_ticket]", "allowed_tools: [mcp__tracker__get_ticket, mcp__chat__send_message]", "only a claim or a delivery may write"},
		"hours on a pipeline source": {"    env: {ALERTS_URL", "    hours: \"09:00-18:00\"\n    env: {ALERTS_URL", "days and hours are only for the source review.asks reads"},
		"text not the message":       {`message: {value: "{message}", required: true}`, `message: {value: "Note: {message}", required: true}`, "exactly {message}"},
		"text optional":              {`message: {value: "{message}", required: true}`, `message: {value: "{message}"}`, "exactly {message}"},
		"write tool boolean":         {"          message: {value: \"{message}\", required: true}\n", "          message: {value: \"{message}\", required: true}\n          reply_broadcast: {type: boolean}\n", "may not be a boolean"},
		"write tool names vidan": {`channel_id: {value: "C123", required: true}
          thread_ts`, `channel_id: {value: "C-vidan", required: true}
          thread_ts`, "which vidan never writes"},
		"write tool twice": {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      max_calls: {mcp__chat__send_message: 2}\n", "the write tool runs once"},
		"read tool placeholder": {`channel_id: {value: "C123", required: true}
          oldest`, `channel_id: {value: "{ref}", required: true}
          oldest`, "is not a placeholder this tool may use"},
		"message cap too big":          {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      message_cap: 9000\n", "message_cap 9000"},
		"note placeholder":             {"    deliver: dry\n", "    deliver: dry\n    notes: {repeat: \"again {count}\"}\n", "{count} is not one of its placeholders"},
		"note names vidan":             {"    deliver: dry\n", "    deliver: dry\n    notes: {skip: \"Vidan skipped {reason}\"}\n", "which vidan never writes"},
		"note forbidden word":          {"    deliver: dry\n", "    deliver: dry\n    notes: {skip: \"ProjectX skipped {reason}\"}\n", "projectx"},
		"no claude":                    {"  claude:\n    bin: /usr/local/bin/claude", "  claudex:\n    bin: /usr/local/bin/claude", "field claudex not found"},
		"no skills dir":                {"  skills_dir: /tmp/skills\n", "", "need review.skills_dir"},
		"concurrency":                  {"sources:\n", "max_concurrent_runs: 20\nsources:\n", "max_concurrent_runs 20"},
		"max_age below polling":        {"    env: {ALERTS_URL", "    every: 20m\n    timeout: 1m\n    env: {ALERTS_URL", "max_age 30m0s is shorter than twice its source's every (20m0s)"},
		"write tool match":             {`thread_ts: {value: "{ref}", required: true}`, `thread_ts: {match: "[0-9.]+", required: true}`, "thread_ts: every argument of a write tool is a required value"},
		"title placeholder":            {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      title: \"{labels.alertname} {who}\"\n", "{who} is not one of its placeholders"},
		"title link no link":           {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      title: \"[alert]({link})\"\n", "uses {link}, which needs delivery.link"},
		"title names vidan":            {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      title_missing: \"vidan {url}\"\n", "which vidan never writes"},
		"link tool":                    {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      link: {tool: mcp__chat__read_channel, url: \"https://chat.example.com/p{ref_digits}\"}\n", "is not one of the investigation's tools"},
		"link not https":               {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      link: {tool: mcp__data__q, url: \"http://chat.example.com/{ref}\"}\n", "is not an https URL"},
		"rule name":                    {"only: [{labels: [deployment]", "only: [{name: \"a b\", labels: [deployment]", "name \"a b\" may hold only"},
		"only value names vidan":       {"values: [prod]", "values: [prod, vidan-x]", "only[0] holds \"vidan\""},
		"only name forbidden":          {"only: [{labels: [deployment]", "only: [{name: projectx, labels: [deployment]", "only[0] holds \"projectx\""},
		"rule of two kinds":            {"only: [{labels: [deployment]", "only: [{tags: [bug], labels: [deployment]", "only[0] needs labels and values, tags, or exclude_tags: one of the three"},
		"rule labels no values":        {"match: [{labels: [team], values: [core]}]", "match: [{labels: [team]}]", "match[0] needs labels and values"},
		"empty tag":                    {"match: [{labels: [team], values: [core]}]", "match: [{tags: [\"\"]}]", "match[0]: tag 0 is empty"},
		"tag with spaces around":       {"match: [{labels: [team], values: [core]}]", "match: [{exclude_tags: [\" bug\"]}]", "has spaces around it"},
		"only tag names vidan":         {"only: [{labels: [deployment], values: [prod]}]", "only: [{tags: [vidan-x]}]", "only[0] holds \"vidan\""},
		"only exclude forbidden":       {"only: [{labels: [deployment], values: [prod]}]", "only: [{exclude_tags: [ProjectX]}]", "only[0] holds \"projectx\""},
		"pass_env reserved":            {"    env: {ALERTS_URL", "    pass_env: [HOME]\n    env: {ALERTS_URL", "pass_env[0]: HOME is set by vidan"},
		"pass_env bad name":            {"    env: {ALERTS_URL", "    pass_env: [A-KEY]\n    env: {ALERTS_URL", "is not a variable name"},
		"pass_env and env":             {"    env: {ALERTS_URL", "    pass_env: [ALERTS_URL]\n    env: {ALERTS_URL", "ALERTS_URL is also in env"},
		"settle too long":              {"    deliver: dry\n", "    deliver: dry\n    settle: 48h\n", "settle 2d must be between 0 and 24h"},
		"ignore_older not over settle": {"    deliver: dry\n", "    deliver: dry\n    settle: 10m\n    ignore_older: 5m\n", "longer than settle"},
		"thread without link":          {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      thread: true\n", "thread needs delivery.link"},
		"thread without ref": {"          thread_ts: {value: \"{ref}\", required: true}\n          message: {value: \"{message}\", required: true}\n      write_tool: mcp__chat__send_message\n",
			"          message: {value: \"{message}\", required: true}\n      write_tool: mcp__chat__send_message\n      thread: true\n",
			"thread needs one required argument of the write tool whose value is exactly {ref}"},
		"find without thread":        {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      find:\n        skills: [alert-find]\n        model: small\n        timeout: 1m\n        max_budget_usd: 0.5\n        tools: [mcp__chat__read_channel]\n        tool_args:\n          mcp__chat__read_channel:\n            channel_id: {value: \"C123\", required: true}\n", "find is for thread mode only"},
		"find writes":                {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      thread: true\n      find:\n        skills: [alert-find]\n        model: small\n        timeout: 1m\n        max_budget_usd: 0.5\n        tools: [mcp__chat__send_message]\n        tool_args:\n          mcp__chat__send_message:\n            channel_id: {value: \"C123\", required: true}\n", "find.tools lists the write tool"},
		"find without the link tool": {"      write_tool: mcp__chat__send_message\n", "      write_tool: mcp__chat__send_message\n      thread: true\n      link: {tool: mcp__chat__read_channel, url: \"https://chat.example.com/p{ref_digits}\"}\n      find:\n        skills: [alert-find]\n        model: small\n        timeout: 1m\n        max_budget_usd: 0.5\n        tools: [mcp__chat__other]\n        tool_args:\n          mcp__chat__other:\n            channel_id: {value: \"C123\", required: true}\n", "does not list the link's tool mcp__chat__read_channel"},
		"window max short":           {"    deliver: dry\n", "    deliver: dry\n    window: {max: 10s}\n", "max is at least 1m"},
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

// fixBlock is a valid fix block for pipelineConfig's pipeline.
const fixBlock = `    fix:
      repo: acme/api
      publish: "off"
      branch: "{labels.alertname|kebab}-{occurred|01-02-15h-04m}"
      commands: [[~/sdk/go/bin/go, test], [/usr/local/bin/gofmt, -l]]
      allow_read: [~/sdk/go]
      allowed_domains: [metrics.example.com]
      sensitive_paths: [".github/**", go.mod]
      author: {name: Ada, email: ada@example.com}
      trailer: "Co-Authored-By: A Model <noreply@example.com>"
      pr: {footer: "From [the alert]({alert}) and [its triage]({report})."}
      stages:
        fix: {skills: [alert-fix], model: big, timeout: 40m, max_budget_usd: 8, env: {GOCACHE: "{cache}/go"}}
        review: {skills: [fix-review], model: big, timeout: 15m, max_budget_usd: 4}
        rework: {skills: [fix-rework], model: big, timeout: 20m, max_budget_usd: 5}
`

func TestLoadFix(t *testing.T) {
	with := func(block string) string {
		return strings.Replace(pipelineConfig, "    deliver: dry\n", "    deliver: dry\n"+block, 1)
	}
	c, err := Load(writeConfig(t, strings.Replace(with(fixBlock), "notify: [failed, unknown, impact]", "notify: [failed, fix]", 1)))
	if err != nil {
		t.Fatal(err)
	}
	f := c.Pipelines[0].Fix
	home, _ := os.UserHomeDir()
	if f.Gate != "confidence" || !slices.Equal(f.ReviewTypes, []string{"code bug"}) || f.Lines.Pushed == "" || f.PR.NotReviewed == "" ||
		f.Commands[0][0] != filepath.Join(home, "sdk/go/bin/go") || f.AllowRead[0] != filepath.Join(home, "sdk/go") || len(f.SensitiveLines) != 1 {
		t.Errorf("fix = %+v", f)
	}
	for name, tt := range map[string]struct{ old, new, want string }{
		"repo not the pipeline's":  {"repo: acme/api", "repo: acme/web", "repo \"acme/web\" is not one of the pipeline's repos"},
		"publish missing":          {"      publish: \"off\"\n", "", "publish \"\": use off or on"},
		"gate":                     {"      publish: \"off\"\n", "      publish: \"off\"\n      gate: fix_wanted\n", "gate \"fix_wanted\""},
		"no branch":                {"      branch: \"{labels.alertname|kebab}-{occurred|01-02-15h-04m}\"\n", "", "fix.branch is required"},
		"branch placeholder":       {"{occurred|01-02-15h-04m}", "{when}", "{when} is not one of its placeholders"},
		"branch filter":            {"{labels.alertname|kebab}", "{labels.alertname|upper}", "the only filter is |kebab"},
		"branch layout":            {"{occurred|01-02-15h-04m}", "{occurred}", "needs a Go time layout"},
		"branch layout digit":      {"{occurred|01-02-15h-04m}", "{occurred|1-2}", "needs a Go time layout"},
		"branch layout pm":         {"{occurred|01-02-15h-04m}", "{occurred|01-02-03pm}", "needs a Go time layout"},
		"branch literal":           {"-{occurred", " x-{occurred", "its literal parts may hold only"},
		"branch names vidan":       {"-{occurred", "-vidan-{occurred", "holds \"vidan\""},
		"no commands":              {"      commands: [[~/sdk/go/bin/go, test], [/usr/local/bin/gofmt, -l]]\n", "", "commands lists none"},
		"git command":              {"[/usr/local/bin/gofmt, -l]", "[/usr/bin/git, status]", "starts git"},
		"relative command":         {"[/usr/local/bin/gofmt, -l]", "[gofmt, -l]", "absolute, clean program path"},
		"bad domain":               {"[metrics.example.com]", "[\"https://metrics.example.com\"]", "not a lower-case host name"},
		"sensitive path escape":    {"[\".github/**\", go.mod]", "[\"../x\"]", "is not a repository path"},
		"bad sensitive line":       {"      author:", "      sensitive_lines: [\"(\"]\n      author:", "sensitive_lines[0]"},
		"no author":                {"      author: {name: Ada, email: ada@example.com}\n", "", "author needs a name and an email"},
		"trailer names vidan":      {"A Model <noreply", "vidan <noreply", "trailer holds \"vidan\""},
		"footer placeholder":       {"its triage]({report})", "its triage]({run})", "{run} is not one of its placeholders"},
		"line placeholder":         {"      stages:", "      lines: {pushed: \"pushed {sha}\"}\n      stages:", "{sha} is not one of its placeholders"},
		"review without rework":    {"        rework: {skills: [fix-rework], model: big, timeout: 20m, max_budget_usd: 5}\n", "", "review and rework come together"},
		"fix stage with MCP":       {"env: {GOCACHE: \"{cache}/go\"}}", "env: {GOCACHE: \"{cache}/go\"}, tools: [mcp__chat__read_channel], tool_args: {mcp__chat__read_channel: {channel_id: {value: C1, required: true}}}}", "a fix session calls no MCP tool"},
		"env placeholder":          {"\"{cache}/go\"", "\"{home}/go\"", "{home} is not a placeholder here"},
		"fix stage without budget": {"timeout: 40m, max_budget_usd: 8,", "timeout: 40m,", "stages.fix.max_budget_usd is required"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(fixBlock, tt.old) {
				t.Fatalf("the fix block has no %q", tt.old)
			}
			_, err := Load(writeConfig(t, with(strings.Replace(fixBlock, tt.old, tt.new, 1))))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load = %v, want an error saying %q", err, tt.want)
			}
		})
	}
	// Without a review stage, nothing is reviewed.
	noReview := strings.Replace(strings.Replace(fixBlock, "        review: {skills: [fix-review], model: big, timeout: 15m, max_budget_usd: 4}\n", "", 1),
		"        rework: {skills: [fix-rework], model: big, timeout: 20m, max_budget_usd: 5}\n", "", 1)
	if c, err := Load(writeConfig(t, with(noReview))); err != nil || len(c.Pipelines[0].Fix.ReviewTypes) != 0 {
		t.Errorf("no review stage: %v", err)
	}
}

// claimBlock makes an item the user's own before its investigation: one
// write, every argument a pinned value, the item through {key}.
const claimBlock = `    claim:
      skills: [claim-it]
      model: small
      timeout: 2m
      max_budget_usd: 0.5
      tools: [mcp__tracker__assign]
      tool_args:
        mcp__tracker__assign:
          id: {value: "{key}", required: true}
          assignee: {value: "me", required: true}
      write_tool: mcp__tracker__assign
`

func TestLoadClaim(t *testing.T) {
	with := func(block string) string {
		return strings.Replace(pipelineConfig, "    deliver: dry\n", "    deliver: dry\n"+block, 1)
	}
	c, err := Load(writeConfig(t, with(claimBlock)))
	if err != nil {
		t.Fatal(err)
	}
	if cl := c.Pipelines[0].Claim; cl == nil || cl.WriteTool != "mcp__tracker__assign" || *cl.ToolArgs["mcp__tracker__assign"]["id"].Value != "{key}" {
		t.Errorf("claim = %+v", cl)
	}
	for name, tt := range map[string]struct{ old, new, want string }{
		"no write tool":      {"      write_tool: mcp__tracker__assign\n", "", "claim.write_tool is required"},
		"write tool unknown": {"write_tool: mcp__tracker__assign", "write_tool: mcp__tracker__other", "write_tool mcp__tracker__other is not in tools"},
		"message":            {`value: "me"`, `value: "{message}"`, "{message} is not a placeholder this tool may use"},
		"model chooses":      {`assignee: {value: "me", required: true}`, `assignee: {match: ".+", required: true}`, "every argument of a write tool is a required value"},
		"optional":           {`assignee: {value: "me", required: true}`, `assignee: {value: "me"}`, "every argument of a write tool is a required value"},
		"no skills":          {"      skills: [claim-it]\n", "", "claim.skills lists none"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, with(strings.Replace(claimBlock, tt.old, tt.new, 1))))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err %v, want %q", err, tt.want)
			}
		})
	}
	// A tool a review or an investigation reads with may not be the claim's
	// write tool.
	shared := with(strings.ReplaceAll(claimBlock, "mcp__tracker__assign", "mcp__tracker__get_ticket"))
	if _, err := Load(writeConfig(t, shared)); err == nil || !strings.Contains(err.Error(), "claim.write_tool mcp__tracker__get_ticket is also a tool") {
		t.Errorf("a claim writing with a read tool: %v", err)
	}
	// Nor may a claim read with a delivery's write tool, or write twice.
	sends := with(strings.NewReplacer("tools: [mcp__tracker__assign]", "tools: [mcp__tracker__assign, mcp__chat__send_message]",
		"      write_tool:", "        mcp__chat__send_message:\n          text: {match: \".+\", required: true}\n      write_tool:").Replace(claimBlock))
	if _, err := Load(writeConfig(t, sends)); err == nil || !strings.Contains(err.Error(), "delivery.write_tool mcp__chat__send_message is also a tool that reads") {
		t.Errorf("a claim that can send: %v", err)
	}
	twice := with(claimBlock + "      max_calls: {mcp__tracker__assign: 2}\n")
	if _, err := Load(writeConfig(t, twice)); err == nil || !strings.Contains(err.Error(), "claim.max_calls[mcp__tracker__assign]: the write tool runs once") {
		t.Errorf("a claim that writes twice: %v", err)
	}
	// Who holds a session source's items is a model's reading: no claim.
	session := strings.Replace(with(claimBlock), "    exec: [sources/alerts.py, --team, core]\n    env: {ALERTS_URL: \"https://alerts.example.com\"}\n",
		"    session:\n      skills: [find-alerts]\n      model: small\n      max_budget_usd: 0.05\n      tools: [mcp__alerts__list]\n"+
			"      tool_args:\n        mcp__alerts__list:\n          team: {value: core, required: true}\n", 1)
	if _, err := Load(writeConfig(t, session)); err == nil || !strings.Contains(err.Error(), "claim: source alerts is a session source") {
		t.Errorf("a claim on a session source: %v", err)
	}
}

// asksConfig has a reviewed repository and a source whose items ask for
// reviews; no pipeline.
const asksConfig = `
github:
  repos:
    acme/api:
      discover: ["q"]
      review:
        until_reviewed_by: ["@me"]
        skills: [review-general]
review:
  own_prs: true
  skills_dir: skills
  review_count: 3
  review_interval: 12h
  asks:
    source: asks
sources:
  asks:
    exec: [/usr/local/bin/asks]
`

func TestLoadAsks(t *testing.T) {
	c, err := Load(writeConfig(t, asksConfig))
	if err != nil {
		t.Fatal(err)
	}
	if c.Review.Asks == nil || c.Review.Asks.Source != "asks" {
		t.Errorf("review.asks = %+v", c.Review.Asks)
	}
	for name, tt := range map[string]struct{ old, new, want string }{
		"no source":      {"    source: asks\n", "    source: \"\"\n", "review.asks.source is required"},
		"unknown source": {"    source: asks\n", "    source: other\n", `review.asks.source "other" is not a source`},
		"no review rules": {"      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [review-general]\n", "",
			"review.asks needs a repository with review rules"},
		"also a pipeline": {"sources:\n", "pipelines:\n  - {name: p, source: asks, deliver: dry}\nsources:\n",
			`review.asks.source "asks" also feeds a pipeline`},
		"no reviews": {"  review_count: 3\n", "  review_count: 0\n", "review.asks needs reviews"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(asksConfig, tt.old) {
				t.Fatalf("the base configuration has no %q", tt.old)
			}
			_, err := Load(writeConfig(t, strings.Replace(asksConfig, tt.old, tt.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load = %v, want an error saying %q", err, tt.want)
			}
		})
	}
}

// sessionSourceConfig is asksConfig whose source is a session.
var sessionSourceConfig = strings.NewReplacer(
	"    exec: [/usr/local/bin/asks]\n", `    every: 3m
    timeout: 2m
    days: mon-fri
    hours: "09:00-18:30"
    session:
      skills: [find-asks]
      model: small
      effort: low
      max_budget_usd: 0.05
      min_calls: 2
      vars: {EMOJI: phone, WINDOW_DAYS: "14"}
      tools: [mcp__chat__search]
      tool_args:
        mcp__chat__search:
          query: {match: ".+", required: true}
`,
	"  review_interval: 12h\n", `  review_interval: 12h
  claude:
    bin: /usr/local/bin/claude
    min_version: 2.1.0
    max_version: 2.1.999
    expect_org: Acme
    model: big
    max_budget_usd: 5
    timeout: 20m
`).Replace(asksConfig)

func TestLoadSessionSource(t *testing.T) {
	c, err := Load(writeConfig(t, sessionSourceConfig))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Sources["asks"]
	if s.Session == nil || s.Session.MinCalls != 2 || s.Session.Vars["EMOJI"] != "phone" || s.Session.Tools[0] != "mcp__chat__search" {
		t.Fatalf("session = %+v", s.Session)
	}
	for name, tt := range map[string]struct{ old, new, want string }{
		"exec and session":   {"    session:\n", "    exec: [/usr/local/bin/asks]\n    session:\n", "has exec and session"},
		"own timeout":        {"      effort: low\n", "      effort: low\n      timeout: 1m\n", "session.timeout is not set"},
		"no tools":           {"      tools: [mcp__chat__search]\n      tool_args:\n        mcp__chat__search:\n          query: {match: \".+\", required: true}\n", "", "session.tools lists none"},
		"too often":          {"    every: 3m\n    timeout: 2m\n", "    every: 30s\n    timeout: 20s\n", "the least for a session source"},
		"env":                {"    every: 3m\n", "    every: 3m\n    env: {A: b}\n", "env and pass_env are for exec sources"},
		"bad var":            {"vars: {EMOJI: phone", "vars: {E-MOJI: phone", `"E-MOJI" is not a name`},
		"bad days":           {"days: mon-fri", "days: weekdays", `days "weekdays"`},
		"bad hours":          {`hours: "09:00-18:30"`, `hours: "18:30-09:00"`, `hours "18:30-09:00"`},
		"no day":             {"days: mon-fri", `days: " , "`, `days " , " names no day`},
		"no claude":          {"  claude:\n    bin: /usr/local/bin/claude\n", "  claudex:\n    bin: /usr/local/bin/claude\n", "field claudex not found"},
		"no skills":          {"      skills: [find-asks]\n", "", "session.skills lists none"},
		"no budget":          {"      max_budget_usd: 0.05\n", "", "session.max_budget_usd is required"},
		"negative min_calls": {"min_calls: 2", "min_calls: -1", "min_calls -1 must not be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(sessionSourceConfig, tt.old) {
				t.Fatalf("the base configuration has no %q", tt.old)
			}
			_, err := Load(writeConfig(t, strings.Replace(sessionSourceConfig, tt.old, tt.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load = %v, want an error saying %q", err, tt.want)
			}
		})
	}
}

func TestPolls(t *testing.T) {
	// 2026-12-14 is a Monday.
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, 14+d, h, m, 0, 0, time.Local) }
	s := Source{Days: "mon-fri", Hours: "09:00-18:30"}
	for _, tt := range []struct {
		at   time.Time
		want bool
	}{
		{day(0, 9, 0), true}, {day(0, 8, 59), false}, {day(0, 18, 29), true}, {day(0, 18, 30), false},
		{day(4, 12, 0), true}, {day(5, 12, 0), false}, {day(6, 12, 0), false},
	} {
		if got := s.Polls(tt.at); got != tt.want {
			t.Errorf("Polls(%s) = %v, want %v", tt.at.Format("Mon 15:04"), got, tt.want)
		}
	}
	if !(Source{}).Polls(day(6, 3, 0)) {
		t.Error("a source with no days or hours does not poll")
	}
	if w := (Source{Days: "fri-mon"}); !w.Polls(day(6, 3, 0)) || w.Polls(day(1, 3, 0)) {
		t.Error("fri-mon does not wrap the week")
	}
	if w := (Source{Days: "mon,wed"}); !w.Polls(day(2, 3, 0)) || w.Polls(day(1, 3, 0)) {
		t.Error("mon,wed is not a list")
	}
}
