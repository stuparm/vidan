package oneshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/scheduler"
	"github.com/stuparm/vidan/internal/skillset"
)

const scriptBody = "print('hello')\n"

// scriptSet loads a skills directory with one skill "s": a rule, a script,
// a reference file, and, with tool, a request for that MCP tool.
func scriptSet(t *testing.T, tool string) (skillset.Set, string) {
	t.Helper()
	dir := t.TempDir()
	skill := filepath.Join(dir, "s")
	for _, d := range []string{"scripts", "references"} {
		if err := os.MkdirAll(filepath.Join(skill, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	front := "---\nname: s\ndescription: d\n"
	if tool != "" {
		front += "allowed-tools: " + tool + "\n"
	}
	files := map[string]string{
		"SKILL.md":           front + "---\n\n- [S1] A rule.\n",
		"scripts/x.py":       scriptBody,
		"references/note.md": "notes\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(skill, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := skillset.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lib.Set([]string{"s"})
	if err != nil {
		t.Fatal(err)
	}
	return set, skill
}

var thingArgs = guard.Args{"id": {Match: "EX-[0-9]+", Required: true}}

func TestBuildTools(t *testing.T) {
	set, _ := scriptSet(t, "mcp__example__get_thing")
	cl := config.Claude{AllowedTools: []string{"mcp__example__get_thing"}, ToolArgs: map[string]guard.Args{"mcp__example__get_thing": thingArgs}}
	tools, err := BuildTools(set, cl)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(tools.Builtins, ",") != "Read,Grep,Glob,Bash,ToolSearch" || len(tools.Scripts) != 1 ||
		tools.Scripts[0].Path != "scripts/x.py" || tools.MCP["mcp__example__get_thing"]["id"].Match != "EX-[0-9]+" {
		t.Errorf("tools = %+v", tools)
	}
	if _, err := BuildTools(set, config.Claude{}); err == nil || !strings.Contains(err.Error(), "asks for mcp__example__get_thing") {
		t.Errorf("a request outside the bound = %v", err)
	}
	plain, _ := scriptSet(t, "")
	if tools, _ := BuildTools(plain, config.Claude{}); strings.Join(tools.Builtins, ",") != "Read,Grep,Glob,Bash" {
		t.Errorf("without MCP: %v", tools.Builtins)
	}
}

// recordingCLI is a fake CLI that saves its arguments and environment,
// prints init with tools, then runs body.
func recordingCLI(t *testing.T, tools, body string) (bin, argsFile, envFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile, envFile = filepath.Join(dir, "args"), filepath.Join(dir, "env")
	bin = filepath.Join(dir, "claude")
	init := `{"type":"system","subtype":"init","tools":[` + tools + `],"mcp_servers":[],"permissionMode":"dontAsk","model":"m-1","claude_code_version":"9.9.9"}`
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > " + argsFile + "\nenv > " + envFile + "\necho '" + init + "'\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile, envFile
}

const okAnswer = `echo '{"type":"result","subtype":"success","num_turns":1,"structured_output":{"summary":"ok","findings":[],"sections":[],"not_checked":[]}}'`

// toolsFixture prepares a run of the clone fixture with a script skill that
// asks for an MCP tool.
func toolsFixture(t *testing.T, body string) (ReviewInput, string, string) {
	t.Helper()
	set, _ := scriptSet(t, "mcp__example__get_thing")
	f := newReviewFixture(t, "")
	in := f.in
	in.Run.Cleanup(context.Background())
	run, err := Prepare(context.Background(), Input{StateDir: t.TempDir(), Repo: "acme/api", PR: in.PR, Target: in.Target,
		LocalDir: in.Run.LocalDir, Version: "test", Now: in.Target.At, Set: set})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Cleanup(context.Background()) })
	bin, argsFile, envFile := recordingCLI(t, `"Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"`, body)
	in.Run, in.Set = run, set
	in.Claude.Bin = bin
	in.Claude.AllowedTools = []string{"mcp__example__get_thing"}
	in.Claude.ToolArgs = map[string]guard.Args{"mcp__example__get_thing": thingArgs}
	in.Claude.Env = map[string]string{"EXAMPLE_X": "1"}
	in.Claude.Effort = "xhigh"
	return in, argsFile, envFile
}

func TestReviewWithTools(t *testing.T) {
	in, argsFile, envFile := toolsFixture(t, okAnswer)
	if _, err := Review(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	run := in.Run
	script := filepath.Join(run.Skills, "s", "scripts", "x.py")

	// The skills copy: the set's files, read-only.
	if b, err := os.ReadFile(script); err != nil || string(b) != scriptBody {
		t.Errorf("copied script = %q, %v", b, err)
	}
	if info, err := os.Stat(script); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("copied script mode %v, %v; want read-only", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(run.Skills, "s", "references", "note.md")); err != nil {
		t.Errorf("the reference was not copied: %v", err)
	}

	// The CLI's arguments.
	raw, _ := os.ReadFile(argsFile)
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	value := func(flag string) []string {
		var vs []string
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				vs = append(vs, args[i+1])
			}
		}
		return vs
	}
	if dirs := value("--add-dir"); !slices.Equal(dirs, []string{run.Checkout, run.Skills}) {
		t.Errorf("--add-dir %v", dirs)
	}
	if got := value("--tools"); len(got) != 1 || got[0] != "Read,Grep,Glob,Bash,ToolSearch" {
		t.Errorf("--tools %v", got)
	}
	wantRules := "Read Grep Glob Bash(python3 " + script + ":*) ToolSearch mcp__example__get_thing"
	if got := value("--allowedTools"); len(got) != 1 || got[0] != wantRules {
		t.Errorf("--allowedTools %v, want %q", got, wantRules)
	}
	if got := value("--effort"); len(got) != 1 || got[0] != "xhigh" {
		t.Errorf("--effort %v", got)
	}
	if slices.Contains(args, "--strict-mcp-config") {
		t.Error("--strict-mcp-config with an MCP tool: it would drop the connectors")
	}

	// The policy and the hook that checks it.
	review := filepath.Join(run.Dir, "review")
	pb, err := os.ReadFile(filepath.Join(review, "policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p guard.Policy
	if err := json.Unmarshal(pb, &p); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(scriptBody))
	if !slices.Equal(p.Roots, []string{run.Context, run.Checkout, run.Skills}) || len(p.Scripts) != 1 ||
		p.Scripts[0] != (guard.Script{Path: script, SHA256: hex.EncodeToString(sum[:])}) ||
		!slices.Contains(p.Tools, guard.StructuredOutput) || p.Log != filepath.Join(review, "guard.jsonl") {
		t.Errorf("policy = %+v", p)
	}
	sb, _ := os.ReadFile(filepath.Join(review, "settings.json"))
	psum := sha256.Sum256(pb)
	wantHook := in.Guard + " guard " + filepath.Join(review, "policy.json") + " " + hex.EncodeToString(psum[:])
	if !strings.Contains(string(sb), wantHook) || !strings.Contains(string(sb), `"matcher": "*"`) {
		t.Errorf("settings.json = %s\nwant the hook %q", sb, wantHook)
	}
	if got := value("--settings"); len(got) != 1 || got[0] != filepath.Join(review, "settings.json") {
		t.Errorf("--settings %v", got)
	}

	// The environment: the configured variables, and vidan's.
	env, _ := os.ReadFile(envFile)
	for _, want := range []string{"EXAMPLE_X=1", "SHELL=/bin/zsh", "ZDOTDIR=" + run.Zdot, "VIDAN_CONTEXT=" + run.Context,
		"VIDAN_CHECKOUT=" + run.Checkout, "VIDAN_GIT_DIR=" + run.GitDir, "VIDAN_MERGE_BASE=" + run.MergeBase,
		"VIDAN_REVIEW_AT=" + in.Target.At.UTC().Format("2006-01-02T15:04:05Z")} {
		if !strings.Contains("\n"+string(env), "\n"+want+"\n") {
			t.Errorf("env lacks %s", want)
		}
	}
	if entries, _ := os.ReadDir(run.Zdot); len(entries) != 0 {
		t.Errorf("ZDOTDIR is not empty: %v", entries)
	}
	if run.GitDir == "" || !filepath.IsAbs(run.GitDir) {
		t.Errorf("git dir %q", run.GitDir)
	}
}

func TestReviewWithoutMCPKeepsConnectorsOut(t *testing.T) {
	set, _ := scriptSet(t, "")
	f := newReviewFixture(t, "")
	in := f.in
	bin, argsFile, _ := recordingCLI(t, `"Read","Grep","Glob","Bash","StructuredOutput"`, okAnswer)
	in.Set, in.Claude.Bin = set, bin
	in.Run.Cleanup(context.Background())
	run, err := Prepare(context.Background(), Input{StateDir: t.TempDir(), Repo: "acme/api", PR: in.PR, Target: in.Target,
		LocalDir: in.Run.LocalDir, Version: "test", Now: in.Target.At, Set: set})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Cleanup(context.Background()) })
	in.Run = run
	if _, err := Review(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(raw), "--strict-mcp-config") {
		t.Error("no --strict-mcp-config without MCP tools")
	}
}

func TestReviewInitWithAnExtraTool(t *testing.T) {
	in, _, _ := toolsFixture(t, okAnswer)
	bin, _, _ := recordingCLI(t, `"Read","Grep","Glob","Bash","ToolSearch","Write","StructuredOutput"`, okAnswer)
	in.Claude.Bin = bin
	if r, err := Review(context.Background(), in); !errors.Is(err, claude.ErrInit) || r.ErrorKind != event.ErrorInit {
		t.Errorf("Review = %v (%s), want the init check to stop it", err, r.ErrorKind)
	}
}

// The audit: every tool result must have the guard's decision, unless the
// CLI refused the call itself.
func TestReviewAudit(t *testing.T) {
	use := func(id string) string {
		return `echo '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"Read","input":{}}]}}'` + "\n"
	}
	result := func(id string, isError bool, text string) string {
		e := "false"
		if isError {
			e = "true"
		}
		return `echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":` + e + `,"content":"` + text + `"}]}}'` + "\n"
	}
	tests := []struct {
		name    string
		records []guard.Record
		body    string
		ok      bool
	}{
		{"allowed", []guard.Record{{ToolUseID: "u1", ToolName: "Read", Allow: true}}, use("u1") + result("u1", false, "data"), true},
		{"refused by the CLI first", nil, use("u1") + result("u1", true, "<tool_use_error>No such tool</tool_use_error>"), true},
		{"denied and refused", []guard.Record{{ToolUseID: "u1", ToolName: "Bash"}}, use("u1") + result("u1", true, "denied"), true},
		{"ran without a decision", nil, use("u1") + result("u1", false, "data"), false},
		{"an error without a decision", nil, use("u1") + result("u1", true, "Exit code 1"), false},
		{"denied but ran", []guard.Record{{ToolUseID: "u1", ToolName: "Bash"}}, use("u1") + result("u1", false, "ran anyway"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The fake writes the guard's records where the policy says,
			// before printing the results, as the real hook would have.
			in, _, _ := toolsFixture(t, "")
			log := filepath.Join(in.Run.Dir, "review", "guard.jsonl")
			var lines string
			for _, r := range tt.records {
				b, _ := json.Marshal(r)
				lines += string(b) + "\n"
			}
			bin, _, _ := recordingCLI(t, `"Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"`,
				"printf '%s' '"+lines+"' > "+log+"\n"+tt.body+okAnswer)
			in.Claude.Bin = bin
			r, err := Review(context.Background(), in)
			if tt.ok && err != nil {
				t.Errorf("Review = %v", err)
			}
			if !tt.ok && (!errors.Is(err, claude.ErrAudit) || r.ErrorKind != event.ErrorVidan) {
				t.Errorf("Review = %v (%s), want the audit to stop it", err, r.ErrorKind)
			}
		})
	}
}

func TestPrepareSkillsChanged(t *testing.T) {
	set, skill := scriptSet(t, "")
	if err := os.WriteFile(filepath.Join(skill, "scripts", "x.py"), []byte("print('changed')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clone, base, head := newClone(t)
	state := t.TempDir()
	in := Input{StateDir: state, Repo: "acme/api", LocalDir: clone, Version: "test", Set: set}
	in.PR.Number, in.PR.State = 42, "open"
	in.PR.Head.SHA, in.PR.Base.SHA = head, base
	if _, err := Prepare(context.Background(), in); !errors.Is(err, ErrSkillsChanged) {
		t.Fatalf("Prepare = %v, want ErrSkillsChanged", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(state, "runs")); len(entries) != 0 {
		t.Errorf("a refused Prepare left %d run directories", len(entries))
	}

	// The daemon reads it as: nothing can be reviewed until vidan restarts.
	f := newDaemonFixture(t, daemonAnswer)
	f.d.Sets["acme/api"] = set
	if p := f.d.Prepare(context.Background(), f.job()); p.Status != scheduler.NotNow || !p.Blocked || !errors.Is(p.Err, ErrSkillsChanged) {
		t.Errorf("daemon Prepare = %+v, want blocked", p)
	}
}
