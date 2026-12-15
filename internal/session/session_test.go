package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/guard"
)

// fakeCLI writes a CLI that saves its arguments, prints init with tools and
// then the result line answer.
func fakeCLI(t *testing.T, tools, answer string) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile, bin = filepath.Join(dir, "args"), filepath.Join(dir, "claude")
	init := `{"type":"system","subtype":"init","tools":[` + tools + `],"mcp_servers":[],"permissionMode":"dontAsk","model":"m-1","claude_code_version":"9.9.9"}`
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > " + argsFile + "\necho '" + init + "'\necho '" + answer + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile
}

func value(args []string, flag string) []string {
	var vs []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			vs = append(vs, args[i+1])
		}
	}
	return vs
}

// TestRunWithoutSchema: a delivery's shape. No schema means no
// --json-schema and no StructuredOutput; an MCP tool keeps the account's
// connectors (no --strict-mcp-config) and comes with ToolSearch; the write
// tool's pin reaches policy.json.
func TestRunWithoutSchema(t *testing.T) {
	dir := t.TempDir()
	ctxDir := filepath.Join(dir, "context")
	wait := filepath.Join(dir, "wait.py")
	for _, d := range []string{ctxDir, filepath.Join(dir, "tmp"), filepath.Join(dir, "zdot")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(wait, []byte("print(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, argsFile := fakeCLI(t, `"Read","Bash","ToolSearch"`, `{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.07}`)
	msg := "the text"
	send := "mcp__chat__send"
	spec := Spec{
		Bin: bin, Model: "small", Effort: "low", MaxBudgetUSD: 1, Timeout: time.Minute, CLIVersion: "9.9.9", Guard: "/usr/bin/true",
		Dir: filepath.Join(dir, "deliver"), Cwd: ctxDir, Tmp: filepath.Join(dir, "tmp"), Zdot: filepath.Join(dir, "zdot"),
		Prompt: "post it", Instructions: "rules",
		Policy: guard.Policy{
			Roots: []string{ctxDir}, Tools: []string{guard.Read, guard.Bash, guard.ToolSearch},
			Scripts:   []guard.Script{{Path: wait, SHA256: strings.Repeat("0", 64)}},
			MCP:       map[string]guard.Args{send: {"channel": {Value: ptr("D1"), Required: true}, "text": {Value: &msg, Required: true}}},
			WriteTool: send, MaxCalls: map[string]int{guard.Bash: 6},
		},
	}
	res, err := Run(context.Background(), spec)
	if err != nil || res.NumTurns != 3 || res.TotalCostUSD != 0.07 || res.Init.Model != "m-1" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	raw, _ := os.ReadFile(argsFile)
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if slices.Contains(args, "--json-schema") || slices.Contains(args, "--strict-mcp-config") {
		t.Errorf("args %q", args)
	}
	if got := value(args, "--tools"); len(got) != 1 || got[0] != "Read,Bash,ToolSearch" {
		t.Errorf("--tools %v", got)
	}
	want := "Read Bash(python3 " + wait + ":*) ToolSearch " + send
	if got := value(args, "--allowedTools"); len(got) != 1 || got[0] != want {
		t.Errorf("--allowedTools %v, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "schema.json")); !os.IsNotExist(err) {
		t.Errorf("schema.json was written: %v", err)
	}
	var p guard.Policy
	b, _ := os.ReadFile(filepath.Join(spec.Dir, "policy.json"))
	if err := json.Unmarshal(b, &p); err != nil || p.WriteTool != send || p.Log != filepath.Join(spec.Dir, "guard.jsonl") {
		t.Errorf("policy %s, %v", b, err)
	}
}

func ptr(s string) *string { return &s }

// TestRunInitRefused: a session that starts with a tool its policy does not
// list is stopped, tagged as an init error.
func TestRunInitRefused(t *testing.T) {
	dir := t.TempDir()
	bin, _ := fakeCLI(t, `"Read","Write"`, `{"type":"result","subtype":"success"}`)
	_, err := Run(context.Background(), Spec{
		Bin: bin, Model: "m", MaxBudgetUSD: 1, Timeout: time.Minute, Guard: "/usr/bin/true",
		Dir: filepath.Join(dir, "s"), Cwd: dir, Tmp: dir, Zdot: dir,
		Policy: guard.Policy{Roots: []string{dir}, Tools: []string{guard.Read}},
	})
	if kind, ok := KindOf(err); !ok || kind != "init" || !strings.Contains(err.Error(), "tool Write") {
		t.Errorf("err %v (kind %q)", err, kind)
	}
}

// TestNewDir: names are taken exclusively, with a suffix; a held lock is
// live, a released one is not.
func TestNewDir(t *testing.T) {
	runs := filepath.Join(t.TempDir(), "runs")
	n1, d1, l1, err := NewDir(runs, "job")
	if err != nil {
		t.Fatal(err)
	}
	n2, d2, l2, err := NewDir(runs, "job")
	if err != nil || n1 != "job" || n2 != "job-2" {
		t.Fatalf("names %q %q, %v", n1, n2, err)
	}
	if !Live(d1) || !Live(d2) {
		t.Error("a held lock is not live")
	}
	if _, err := TakeLock(d1); err == nil {
		t.Error("a held lock was taken twice")
	}
	l1.Release()
	l1.Release()
	if Live(d1) || !Live(d2) {
		t.Error("released or held lock misread")
	}
	l2.Release()
	if Live(t.TempDir()) {
		t.Error("a directory with no lock file is live")
	}
}

// TestRunSandbox: a fix run's shape. Edit and Write are offered, but the
// CLI's rules let them write only inside the write roots; each command gets
// its own Bash rule; the settings carry the sandbox, closed by default.
func TestRunSandbox(t *testing.T) {
	dir := t.TempDir()
	wt, ctxDir, home := filepath.Join(dir, "wt"), filepath.Join(dir, "context"), filepath.Join(dir, "home")
	for _, d := range []string{wt, ctxDir, home, filepath.Join(dir, "tmp"), filepath.Join(dir, "zdot")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bin, argsFile := fakeCLI(t, `"Read","Edit","Write","Bash","StructuredOutput"`, `{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.5,"structured_output":{}}`)
	goBin := "/usr/local/go/bin/go"
	spec := Spec{
		Bin: bin, Model: "big", MaxBudgetUSD: 8, Timeout: time.Minute, Guard: "/usr/bin/true",
		Dir: filepath.Join(dir, "fix"), Cwd: wt, Tmp: filepath.Join(dir, "tmp"), Zdot: filepath.Join(dir, "zdot"),
		Prompt: "fix it", Instructions: "rules", Schema: []byte(`{"type":"object"}`),
		Policy: guard.Policy{
			Roots: []string{wt, ctxDir}, Tools: []string{guard.Read, guard.Edit, guard.Write, guard.Bash, guard.StructuredOutput},
			WriteRoots: []string{wt}, Commands: [][]string{{goBin, "test"}, {goBin, "vet"}},
		},
		Sandbox: &Sandbox{Home: home, AllowRead: []string{"/usr/local/go"}, AllowWrite: []string{wt, filepath.Join(dir, "tmp")},
			DenyWrite: []string{filepath.Join(wt, ".git")}, AllowedDomains: []string{"metrics.example.com"}},
	}
	if _, err := Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(argsFile)
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if got := value(args, "--tools"); len(got) != 1 || got[0] != "Read,Edit,Write,Bash" {
		t.Errorf("--tools %v", got)
	}
	rules := strings.Split(value(args, "--allowedTools")[0], " ")
	want := []string{"Read", "Edit(/" + wt + "/**)", "Bash(" + goBin, "test:*)", "Bash(" + goBin, "vet:*)"}
	if !slices.Equal(rules, want) {
		t.Errorf("--allowedTools %q, want %q", rules, want)
	}
	var settings struct {
		Sandbox struct {
			Enabled, FailIfUnavailable, AllowUnsandboxedCommands, AutoAllowBashIfSandboxed bool
			Filesystem                                                                     struct{ DenyRead, AllowRead, AllowWrite, DenyWrite []string }
			Network                                                                        struct {
				AllowLocalBinding bool
				AllowedDomains    []string
			}
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "fix", "settings.json"))
	if err := json.Unmarshal(b, &settings); err != nil {
		t.Fatal(err)
	}
	sb := settings.Sandbox
	if !sb.Enabled || !sb.FailIfUnavailable || sb.AllowUnsandboxedCommands || sb.AutoAllowBashIfSandboxed || sb.Network.AllowLocalBinding ||
		!slices.Equal(sb.Filesystem.DenyRead, []string{home + "/"}) || !slices.Contains(sb.Filesystem.AllowRead, wt) ||
		!slices.Contains(sb.Filesystem.AllowRead, "/usr/local/go") || !slices.Equal(sb.Filesystem.DenyWrite, []string{filepath.Join(wt, ".git")}) ||
		!slices.Equal(sb.Network.AllowedDomains, []string{"metrics.example.com"}) {
		t.Errorf("sandbox %s", b)
	}

	// Without a sandbox, or with a bad one, nothing runs.
	for name, change := range map[string]func(s *Spec){
		"no sandbox":        func(s *Spec) { s.Sandbox = nil },
		"no home":           func(s *Spec) { s.Sandbox.Home = "" },
		"relative path":     func(s *Spec) { s.Sandbox.AllowWrite = []string{"wt"} },
		"home writable":     func(s *Spec) { s.Sandbox.AllowWrite = []string{home} },
		"domain with a URL": func(s *Spec) { s.Sandbox.AllowedDomains = []string{"https://x.example.com"} },
	} {
		s := spec
		sbCopy := *spec.Sandbox
		s.Sandbox = &sbCopy
		s.Dir = filepath.Join(dir, "fix-"+strings.ReplaceAll(name, " ", "-"))
		change(&s)
		if _, err := Run(context.Background(), s); err == nil {
			t.Errorf("%s: the session ran", name)
		}
	}
}

// TestCheckInitConnectors: the account's claude.ai connectors may show in
// the init line (the CLI loads them in the background, and sometimes they
// are there before it prints it); any other MCP server is refused.
func TestCheckInitConnectors(t *testing.T) {
	check := checkInit("9.9.9", []string{"Read", "ToolSearch"})
	init := func(servers ...string) claude.Init {
		i := claude.Init{Tools: []string{"Read", "ToolSearch"}, PermissionMode: "dontAsk", Version: "9.9.9"}
		for _, s := range servers {
			i.MCPServers = append(i.MCPServers, json.RawMessage(s))
		}
		return i
	}
	if err := check(init(`{"name":"claude.ai Chat","status":"pending"}`, `{"name":"claude.ai Mail","status":"needs-auth"}`)); err != nil {
		t.Errorf("connectors: %v", err)
	}
	for name, s := range map[string]string{
		"local":       `{"name":"grafana","status":"connected"}`,
		"bare prefix": `{"name":"claude.ai","status":"connected"}`,
		"lookalike":   `{"name":"claude.aiX","status":"connected"}`,
		"no name":     `{"status":"connected"}`,
		"not json":    `"claude.ai Chat"`,
	} {
		if err := check(init(`{"name":"claude.ai Chat","status":"pending"}`, s)); err == nil || !strings.Contains(err.Error(), "MCP server") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
