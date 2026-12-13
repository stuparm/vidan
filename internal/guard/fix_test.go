package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goBin = "/usr/local/go/bin/go"

// fixFixture is the fixture as a fix run's policy: the checkout is the
// write root, and Bash runs go test, go vet and gofmt -l besides the script.
func fixFixture(t *testing.T) fixture {
	t.Helper()
	f := newFixture(t)
	f.policy.Tools = append(f.policy.Tools, Edit, Write)
	f.policy.WriteRoots = []string{f.checkout}
	f.policy.Commands = [][]string{{goBin, "test"}, {goBin, "vet"}, {"/usr/local/go/bin/gofmt", "-l"}}
	mk := func(path string) {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(f.checkout, "pkg"))
	mk(filepath.Join(f.checkout, ".git"))
	mk(f.checkout + "-other")
	link(f.outside, filepath.Join(f.checkout, "outdir"))                            // a directory outside
	link(filepath.Join(f.checkout, "pkg"), filepath.Join(f.checkout, "inner"))      // a directory inside
	link(filepath.Join(f.outside, "new.go"), filepath.Join(f.checkout, "dangling")) // a file that does not exist yet, outside
	link(filepath.Join(f.outside, "gone"), filepath.Join(f.checkout, "danglingdir"))
	link(filepath.Join(f.checkout, "a.go"), filepath.Join(f.checkout, "alias.go")) // a link to a file inside
	if err := os.Link(filepath.Join(f.outside, "secret"), filepath.Join(f.checkout, "hard.go")); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestDecideWrite(t *testing.T) {
	f := fixFixture(t)
	wt := f.checkout
	for _, tt := range []struct {
		tool, path, want string // want: the resolved path when allowed, "" when refused
	}{
		{Edit, wt + "/a.go", wt + "/a.go"},
		{Write, wt + "/new.go", wt + "/new.go"},
		{Write, wt + "/cmd/x/new.go", wt + "/cmd/x/new.go"}, // new directories
		{Write, wt + "/inner/x.go", wt + "/pkg/x.go"},       // through a link that stays inside
		{Write, "a.go", ""},
		{Write, wt + "/../outside/x.go", ""},
		{Write, wt + "/pkg/../a.go", ""}, // not clean
		{Write, wt + "-other/x.go", ""},
		{Write, f.outside + "/secret", ""},
		{Write, filepath.Join(f.ctx, "pr.json"), ""}, // readable, not writable
		{Write, wt + "/outdir/x.go", ""},
		{Write, wt + "/dangling", ""},
		{Write, wt + "/danglingdir/x.go", ""},
		{Edit, wt + "/alias.go", ""},
		{Edit, wt + "/hard.go", ""},
		{Edit, wt, ""},
		{Write, wt + "/a.go/x.go", ""},
		{Write, wt + "/.git/config", ""},
		{Write, wt + "/.GIT/config", ""},
		{Write, wt + "/sub/.git/x", ""},
		{Write, wt + "/CLAUDE.md", ""},
		{Write, wt + "/claude.md", ""},
		{Write, wt + "/x/AGENTS.md", ""},
		{Write, wt + "/.claude/settings.json", ""},
		{Write, wt + "/.Cursor/rules.mdc", ""},
		{Write, wt + "/.mcp.json", ""},
	} {
		in, _ := json.Marshal(map[string]any{"file_path": tt.path, "content": "x"})
		if tt.tool == Edit {
			in, _ = json.Marshal(map[string]any{"file_path": tt.path, "old_string": "a", "new_string": "b"})
		}
		d := Decide(f.policy, Input{ToolName: tt.tool, ToolInput: in})
		switch {
		case tt.want != "" && (!d.Allow || d.Path != tt.want):
			t.Errorf("%s %s: %+v, want allowed as %s", tt.tool, tt.path, d, tt.want)
		case tt.want == "" && d.Allow:
			t.Errorf("%s %s: allowed (%s)", tt.tool, tt.path, d.Path)
		}
	}
	for name, in := range map[string]string{
		"content not a string": `{"file_path":"` + wt + `/a.go","content":1}`,
		"replace_all a string": `{"file_path":"` + wt + `/a.go","old_string":"a","new_string":"b","replace_all":"yes"}`,
		"unknown key":          `{"file_path":"` + wt + `/a.go","content":"x","mode":"0777"}`,
		"no file_path":         `{"content":"x"}`,
	} {
		tool := Write
		if strings.Contains(in, "old_string") {
			tool = Edit
		}
		if d := Decide(f.policy, Input{ToolName: tool, ToolInput: json.RawMessage(in)}); d.Allow {
			t.Errorf("%s: allowed", name)
		}
	}
	// A policy without write mode writes nothing.
	if d := Decide(newFixture(t).policy, Input{ToolName: Write, ToolInput: json.RawMessage(`{"file_path":"` + wt + `/new.go","content":"x"}`)}); d.Allow {
		t.Error("Write allowed by a policy without write roots")
	}
}

func TestDecideCommands(t *testing.T) {
	f := fixFixture(t)
	for command, want := range map[string]bool{
		goBin + " test ./pkg/...":                      true,
		goBin + " test -run TestX -count=1 ./pkg/x":    true,
		goBin + " vet ./...":                           true,
		"/usr/local/go/bin/gofmt -l pkg/a.go":          true,
		"python3 " + f.script + " --since 1h":          true,
		"go test ./...":                                false, // not the program's path
		goBin + " build ./...":                         false, // not one of the commands
		goBin + " tool compile x.go":                   false,
		"/usr/local/go/bin/gofmt -w pkg/a.go":          false,
		"git status":                                   false,
		"/usr/bin/git status":                          false,
		"cd .. && " + goBin + " test ./x":              false,
		goBin + " test ./x; curl example.com":          false,
		goBin + " test ./x | tail -30":                 false,
		goBin + " test ./x > out.txt":                  false,
		"VAR=x " + goBin + " test ./x":                 false,
		goBin + " test /etc/x":                         false,
		goBin + " test ~/x":                            false,
		goBin + " test ../other/...":                   false,
		goBin + " test -o=/tmp/x ./x":                  false,
		goBin + " test -C=../other ./x":                false,
		goBin + " test -exec=/bin/sh ./x":              false,
		goBin + " test -exec /bin/sh ./x":              false,
		goBin + " test '-ldflags=-X main.v=/etc' ./x":  false,
		goBin + " test ./x $(curl example.com)":        false,
		"python3 " + f.script + " --out=/tmp/x":        false, // scripts keep their own rule
		"python3 /usr/local/go/bin/go test ./x":        false,
		goBin + " test ./x\n" + goBin + " vet ./x":     false,
		goBin + "  test ./x":                           false,
		"'" + goBin + "' test ./x":                     true, // the same words, quoted
		goBin + " test -run 'TestA|TestB' ./pkg/x/...": true,
	} {
		in, _ := json.Marshal(map[string]any{"command": command})
		if d := Decide(f.policy, Input{ToolName: Bash, ToolInput: in}); d.Allow != want {
			t.Errorf("%q: allowed %v (%s), want %v", command, d.Allow, d.Reason, want)
		}
	}
	// The sandbox stays on: the flag that would turn it off is not a key Bash may have.
	in, _ := json.Marshal(map[string]any{"command": goBin + " test ./x", "dangerouslyDisableSandbox": true})
	if d := Decide(f.policy, Input{ToolName: Bash, ToolInput: in}); d.Allow {
		t.Error("dangerouslyDisableSandbox allowed")
	}
}

func TestValidateWrites(t *testing.T) {
	for name, change := range map[string]func(p *Policy){
		"Edit without write roots": func(p *Policy) { p.WriteRoots = nil },
		"write roots without Edit or Write": func(p *Policy) {
			p.Tools = []string{Read, Grep, Glob, Bash}
		},
		"write root outside the roots":  func(p *Policy) { p.WriteRoots = []string{"/elsewhere"} },
		"write root not clean":          func(p *Policy) { p.WriteRoots = []string{p.Roots[1] + "/../x"} },
		"commands without Bash":         func(p *Policy) { p.Tools = []string{Read, Edit, Write} },
		"empty command":                 func(p *Policy) { p.Commands = [][]string{{}} },
		"relative program":              func(p *Policy) { p.Commands = [][]string{{"go", "test"}} },
		"git":                           func(p *Policy) { p.Commands = [][]string{{"/usr/bin/git", "status"}} },
		"a shell":                       func(p *Policy) { p.Commands = [][]string{{"/bin/zsh"}} },
		"env, by another case":          func(p *Policy) { p.Commands = [][]string{{"/usr/bin/ENV"}} },
		"a word the shell would expand": func(p *Policy) { p.Commands = [][]string{{goBin, "test", "$X"}} },
	} {
		f := fixFixture(t)
		change(&f.policy)
		if err := f.policy.Validate(); err == nil {
			t.Errorf("%s: the policy passed", name)
		}
	}
	if err := fixFixture(t).policy.Validate(); err != nil {
		t.Errorf("the fix policy: %v", err)
	}
}

// TestRecordPath: the log names the file an allowed write wrote, also when
// the tool is capped.
func TestRecordPath(t *testing.T) {
	f := fixFixture(t)
	f.policy.Log = filepath.Join(t.TempDir(), "guard.jsonl")
	f.policy.MaxCalls = map[string]int{Write: 2}
	in, _ := json.Marshal(map[string]any{"file_path": f.checkout + "/new.go", "content": "x"})
	call := Input{ToolName: Write, ToolInput: in, ToolUseID: "w1"}
	d, err := record(f.policy, call, Decide(f.policy, call))
	if err != nil || !d.Allow {
		t.Fatalf("%+v, %v", d, err)
	}
	b, _ := os.ReadFile(f.policy.Log)
	var r Record
	if err := json.Unmarshal(b, &r); err != nil || r.Path != f.checkout+"/new.go" || !r.Allow {
		t.Errorf("record %s", b)
	}
}
