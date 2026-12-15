package guard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fixture is a run with a context directory, a checkout and a skills copy
// holding one script, and a policy over them.
type fixture struct {
	dir, ctx, checkout, script, outside string
	policy                              Policy
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var is /private/var
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{dir: dir, ctx: filepath.Join(dir, "context"), checkout: filepath.Join(dir, "checkout")}
	skills := filepath.Join(dir, "skills")
	f.script = filepath.Join(skills, "s", "scripts", "x.py")
	f.outside = filepath.Join(dir, "outside")
	for _, d := range []string{f.ctx, f.checkout, filepath.Dir(f.script), f.outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(f.script, "print('x')\n")
	write(filepath.Join(f.ctx, "pr.json"), "{}")
	write(filepath.Join(f.checkout, "a.go"), "package a\n")
	write(filepath.Join(f.outside, "secret"), "s")
	if err := os.Symlink(filepath.Join(f.outside, "secret"), filepath.Join(f.checkout, "link")); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("print('x')\n"))
	f.policy = Policy{
		Roots:   []string{f.ctx, f.checkout, skills},
		Tools:   []string{Read, Grep, Glob, Bash, ToolSearch, StructuredOutput},
		Scripts: []Script{{Path: f.script, SHA256: hex.EncodeToString(sum[:])}},
		MCP: map[string]Args{"mcp__example__get_thing": {
			"id":    {Match: "EX-[0-9]+", Required: true},
			"deep":  {Type: "boolean"},
			"limit": {Type: "number"},
		}},
	}
	return f
}

func call(tool string, input any) Input {
	raw, ok := input.(string)
	if !ok {
		b, _ := json.Marshal(input)
		raw = string(b)
	}
	return Input{ToolName: tool, ToolInput: json.RawMessage(raw), ToolUseID: "t1"}
}

func bash(command string) Input { return call(Bash, map[string]any{"command": command}) }

func TestDecide(t *testing.T) {
	f := newFixture(t)
	s := f.script
	tests := []struct {
		name  string
		input Input
		allow bool
	}{
		// Bash: one script, plain or single-quoted words.
		{"script", bash("python3 " + s), true},
		{"script with a range", bash("python3 " + s + " pkg/a.go:1-20"), true},
		{"quoted words", bash("python3 " + s + " 'one two' x=1,y=2 'up{job=~\"a.*\"}' '$HOME|;&'"), true},
		{"description and timeout", call(Bash, map[string]any{"command": "python3 " + s, "description": "d", "timeout": 60000}), true},
		{"and", bash("python3 " + s + " a && echo hi"), false},
		{"semicolon", bash("python3 " + s + " a; echo hi"), false},
		{"pipe", bash("python3 " + s + " a | cat"), false},
		{"redirect", bash("python3 " + s + " > /tmp/x"), false},
		{"command substitution", bash("python3 " + s + " $(whoami)"), false},
		{"backticks", bash("python3 " + s + " `whoami`"), false},
		{"equals expansion", bash("python3 " + s + " =ls"), false},
		{"two quoted words joined", bash("python3 " + s + " 'a''b'"), false},
		{"quote then bare", bash("python3 " + s + " 'x'y"), false},
		{"bare then quote", bash("python3 " + s + " x'y'"), false},
		{"open quote", bash("python3 " + s + " 'x"), false},
		{"newline in quotes", bash("python3 " + s + " 'a\nb'"), false},
		{"newline", bash("python3 " + s + "\nls"), false},
		{"double space", bash("python3  " + s), false},
		{"trailing space", bash("python3 " + s + " "), false},
		{"glob", bash("python3 " + s + " *"), false},
		{"tilde", bash("python3 " + s + " '~/x'"), false},
		{"absolute path", bash("python3 " + s + " /etc/passwd"), false},
		{"flag with a path", bash("python3 " + s + " --file=/etc/passwd"), false},
		{"dot dot", bash("python3 " + s + " ../x:1-2"), false},
		{"another script", bash("python3 " + filepath.Join(f.outside, "x.py")), false},
		{"the script by another path", bash("python3 " + filepath.Dir(s) + "/../scripts/x.py"), false},
		{"env prefix", bash("PYTHONPATH=x python3 " + s), false},
		{"another program", bash("ls /"), false},
		{"python with a flag", bash("python3 -c " + s), false},
		{"keys differ in case", call(Bash, `{"command":"ls /","COMMAND":"python3 `+s+`"}`), false},
		{"sandbox off", call(Bash, map[string]any{"command": "python3 " + s, "dangerouslyDisableSandbox": true}), false},
		{"timeout as a string", call(Bash, map[string]any{"command": "python3 " + s, "timeout": "60"}), false},
		{"no command", call(Bash, map[string]any{"description": "d"}), false},
		{"not an object", call(Bash, `["python3"]`), false},

		// Read, Grep, Glob: inside the roots only.
		{"read context", call(Read, map[string]any{"file_path": filepath.Join(f.ctx, "pr.json")}), true},
		{"read checkout with a range", call(Read, map[string]any{"file_path": filepath.Join(f.checkout, "a.go"), "offset": 1, "limit": 5}), true},
		{"read the script", call(Read, map[string]any{"file_path": s}), true},
		{"read outside", call(Read, map[string]any{"file_path": filepath.Join(f.outside, "secret")}), false},
		{"read a link out", call(Read, map[string]any{"file_path": filepath.Join(f.checkout, "link")}), false},
		{"read through dot dot", call(Read, map[string]any{"file_path": filepath.Join(f.checkout, "..", "outside", "secret")}), false},
		{"read a missing file", call(Read, map[string]any{"file_path": filepath.Join(f.checkout, "nope")}), false},
		{"read relative", call(Read, map[string]any{"file_path": "a.go"}), false},
		{"read without a path", call(Read, map[string]any{}), false},
		{"read with an unknown key", call(Read, map[string]any{"file_path": filepath.Join(f.ctx, "pr.json"), "follow": true}), false},
		{"grep a route", call(Grep, map[string]any{"pattern": "/v1/projects", "path": f.checkout, "glob": "**/*.go", "-n": true}), true},
		{"grep the default directory", call(Grep, map[string]any{"pattern": "x"}), true},
		{"grep outside", call(Grep, map[string]any{"pattern": "x", "path": f.outside}), false},
		{"grep glob up", call(Grep, map[string]any{"pattern": "x", "glob": "../**"}), false},
		{"glob", call(Glob, map[string]any{"pattern": "**/*.go", "path": f.checkout}), true},
		{"glob absolute", call(Glob, map[string]any{"pattern": "/etc/*"}), false},
		{"glob up", call(Glob, map[string]any{"pattern": "../../**"}), false},

		// The rest.
		{"tool search", call(ToolSearch, map[string]any{"query": "select:mcp__example__get_thing", "max_results": 1}), true},
		{"answer", call(StructuredOutput, map[string]any{"summary": "ok"}), true},
		{"a tool not allowed", call("Write", map[string]any{"file_path": "/tmp/x", "content": "x"}), false},
		{"an unknown tool", call("FooBar", map[string]any{}), false},

		// MCP: the closed set of arguments.
		{"mcp", call("mcp__example__get_thing", map[string]any{"id": "EX-12", "deep": true, "limit": 5}), true},
		{"mcp another value", call("mcp__example__get_thing", map[string]any{"id": "EX-12 OR 1=1"}), false},
		{"mcp without the required", call("mcp__example__get_thing", map[string]any{"deep": true}), false},
		{"mcp an extra key", call("mcp__example__get_thing", map[string]any{"id": "EX-1", "includeSecrets": true}), false},
		{"mcp a key in another case", call("mcp__example__get_thing", map[string]any{"ID": "EX-1"}), false},
		{"mcp a boolean as a string", call("mcp__example__get_thing", map[string]any{"id": "EX-1", "deep": "true"}), false},
		{"mcp a number as a string", call("mcp__example__get_thing", map[string]any{"id": "EX-1", "limit": "5"}), false},
		{"mcp a string as a number", call("mcp__example__get_thing", map[string]any{"id": 12}), false},
		{"mcp another tool", call("mcp__example__delete_thing", map[string]any{"id": "EX-1"}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Decide(f.policy, tt.input)
			if d.Allow != tt.allow {
				t.Errorf("Decide = %+v, want allow %v", d, tt.allow)
			}
			if !d.Allow && d.Reason == "" {
				t.Error("a refusal without a reason")
			}
		})
	}
}

func TestDecideNotInPolicy(t *testing.T) {
	f := newFixture(t)
	f.policy.Tools = []string{Read, Grep, Glob, StructuredOutput} // no Bash, no ToolSearch
	for _, in := range []Input{bash("python3 " + f.script), call(ToolSearch, map[string]any{"query": "x"})} {
		if d := Decide(f.policy, in); d.Allow {
			t.Errorf("%s allowed without being in the policy", in.ToolName)
		}
	}
}

func TestDecideChangedScript(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.script, []byte("print('changed')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := Decide(f.policy, bash("python3 "+f.script)); d.Allow || !strings.Contains(d.Reason, "changed") {
		t.Errorf("Decide = %+v, want a refusal of the changed script", d)
	}
	if err := os.Remove(f.script); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.outside, "secret"), f.script); err != nil {
		t.Fatal(err)
	}
	if d := Decide(f.policy, bash("python3 "+f.script)); d.Allow {
		t.Error("a script replaced by a link is allowed")
	}
}

func TestArgsValidate(t *testing.T) {
	good := Args{"id": {Match: "X-[0-9]+", Required: true}, "deep": {Type: "boolean"}}
	if err := good.Validate(); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string]Args{
		"no rule":      {"id": {}},
		"both":         {"id": {Match: "x", Type: "number"}},
		"bad regex":    {"id": {Match: "("}},
		"unknown type": {"id": {Type: "object"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestSplitAgreesWithZsh runs every command the guard accepts through zsh as
// the CLI does (options set, then eval of the single-quoted command), with a
// python3 that prints its arguments, and compares them with the guard's
// words: the guard must check the arguments the script will get.
func TestSplitAgreesWithZsh(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	f := newFixture(t)
	shim := filepath.Join(t.TempDir(), "python3")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	commands := []string{
		"python3 " + f.script,
		"python3 " + f.script + " pkg/a.go:1-20 b/c.go:3-4",
		"python3 " + f.script + " 'one two' x=1,y=2",
		"python3 " + f.script + " 'up{job=~\"a.*|b\"}' '$HOME' '`id`' '!x' '{1,3}' '*' 'a~b'",
		"python3 " + f.script + " 100% +x -n @a a=b --since=7d ''",
	}
	for _, c := range commands {
		words, err := Split(c)
		if err != nil {
			t.Fatalf("Split(%q): %v", c, err)
		}
		if d := Decide(f.policy, bash(c)); !d.Allow {
			t.Fatalf("Decide(%q) = %+v; the test wants accepted commands", c, d)
		}
		wrapped := "setopt NO_EXTENDED_GLOB NO_BARE_GLOB_QUAL NO_BRACE_CCL NO_MAGIC_EQUAL_SUBST 2>/dev/null || true; eval '" +
			strings.ReplaceAll(c, "'", `'\''`) + "'"
		cmd := exec.Command(zsh, "-f", "-c", wrapped)
		cmd.Env = []string{"PATH=" + filepath.Dir(shim) + ":/usr/bin:/bin", "HOME=/nonexistent"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("zsh %q: %v", c, err)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		if !bytes.Equal([]byte(strings.Join(got, "\x00")), []byte(strings.Join(words[1:], "\x00"))) {
			t.Errorf("%q:\nzsh passes  %q\nguard reads %q", c, got, words[1:])
		}
	}
}

// writePolicy writes p and returns its path and SHA-256.
func writePolicy(t *testing.T, p Policy) (string, string) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return path, hex.EncodeToString(sum[:])
}

func records(t *testing.T, path string) []Record {
	t.Helper()
	b, _ := os.ReadFile(path)
	var out []Record
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestMain_(t *testing.T) {
	f := newFixture(t)
	f.policy.Log = filepath.Join(t.TempDir(), "guard.jsonl")
	path, sum := writePolicy(t, f.policy)
	hook := func(input string, args ...string) (int, string) {
		var out bytes.Buffer
		code := Main(args, strings.NewReader(input), &out)
		return code, out.String()
	}
	pass := `{"tool_name":"Read","tool_use_id":"u1","tool_input":{"file_path":"` + filepath.Join(f.ctx, "pr.json") + `"}}`
	if code, out := hook(pass, path, sum); code != 0 || out != "" {
		t.Errorf("a pass = %d %q, want 0 and nothing", code, out)
	}
	denied := `{"tool_name":"Bash","tool_use_id":"u2","tool_input":{"command":"ls /"}}`
	for name, tt := range map[string]struct {
		input string
		args  []string
	}{
		"denied":        {denied, []string{path, sum}},
		"garbage input": {"not json", []string{path, sum}},
		"no policy":     {pass, []string{filepath.Join(t.TempDir(), "none.json"), sum}},
		"changed SHA":   {pass, []string{path, strings.Repeat("0", 64)}},
		"no arguments":  {pass, nil},
	} {
		code, out := hook(tt.input, tt.args...)
		if code != 0 || !strings.Contains(out, `"permissionDecision":"deny"`) {
			t.Errorf("%s: %d %q, want 0 and a deny", name, code, out)
		}
	}
	// Every call that reached a loaded policy is logged, the denies too.
	byID := map[string]Record{}
	for _, r := range records(t, f.policy.Log) {
		byID[r.ToolUseID] = r
	}
	if r := byID["u1"]; !r.Allow {
		t.Errorf("the pass is not logged as allowed: %+v", byID)
	}
	if r := byID["u2"]; r.Allow || r.ToolName != "Bash" || r.Reason == "" {
		t.Errorf("the deny is not logged: %+v", byID)
	}

	// A panic is a deny, never exit 1.
	decide = func(Policy, Input) Decision { panic("boom") }
	defer func() { decide = Decide }()
	if code, out := hook(pass, path, sum); code != 0 || !strings.Contains(out, "boom") {
		t.Errorf("a panic = %d %q, want 0 and a deny", code, out)
	}
	decide = Decide

	// A pass that cannot be logged is a deny.
	f.policy.Log = filepath.Join(t.TempDir(), "no", "such", "dir", "guard.jsonl")
	path, sum = writePolicy(t, f.policy)
	if code, out := hook(pass, path, sum); code != 0 || !strings.Contains(out, "logging the decision") {
		t.Errorf("an unlogged pass = %d %q, want a deny", code, out)
	}
}

// TestDecideWriteToolExtraArgument: a write tool that can also edit (an id
// names the record to change) or reply (a parent) gets neither: an argument
// without a rule is refused, so the pinned call is the only one possible.
func TestDecideWriteToolExtraArgument(t *testing.T) {
	const tool = "mcp__tracker__comment"
	issue, body := "T-7", "the answer"
	p := Policy{WriteTool: tool, MCP: map[string]Args{tool: {
		"issueId": {Value: &issue, Required: true}, "body": {Value: &body, Required: true}}}}
	call := func(in string) Decision {
		return Decide(p, Input{ToolName: tool, ToolInput: json.RawMessage(in)})
	}
	if d := call(`{"issueId":"T-7","body":"the answer"}`); !d.Allow {
		t.Fatalf("the pinned call: %+v", d)
	}
	for name, in := range map[string]string{
		"edit another":  `{"issueId":"T-7","body":"the answer","id":"c-1"}`,
		"reply":         `{"issueId":"T-7","body":"the answer","parentId":"c-1"}`,
		"other ticket":  `{"issueId":"T-8","body":"the answer"}`,
		"other text":    `{"issueId":"T-7","body":"something else"}`,
		"missing issue": `{"body":"the answer"}`,
	} {
		if d := call(in); d.Allow {
			t.Errorf("%s: allowed", name)
		}
	}
}
