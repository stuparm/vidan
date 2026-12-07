package guard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func ptr(s string) *string { return &s }

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

const postTool = "mcp__example__post_thing"

// writeFixture is the fixture's policy plus a write tool whose text is
// pinned, as a delivery run's policy would be after Bind.
func writeFixture(t *testing.T, text string) fixture {
	t.Helper()
	f := newFixture(t)
	f.policy.MCP[postTool] = Args{
		"target": {Value: ptr("T123"), Required: true},
		"text":   {Value: ptr(text), Required: true},
		"thread": {Match: `[0-9]+\.[0-9]+`},
	}
	f.policy.WriteTool = postTool
	f.policy.MaxCalls = map[string]int{"mcp__example__get_thing": 2}
	f.policy.Log = filepath.Join(t.TempDir(), "guard.jsonl")
	return f
}

func TestPolicyValidate(t *testing.T) {
	good := writeFixture(t, "hello").policy
	if err := good.Validate(); err != nil {
		t.Fatalf("a good policy: %v", err)
	}
	for name, change := range map[string]func(p *Policy){
		"no roots":           func(p *Policy) { p.Roots = nil },
		"an empty root":      func(p *Policy) { p.Roots = append(p.Roots, "") },
		"a relative root":    func(p *Policy) { p.Roots = append(p.Roots, "context") },
		"the file system":    func(p *Policy) { p.Roots = append(p.Roots, "/") },
		"an unclean root":    func(p *Policy) { p.Roots = append(p.Roots, p.Roots[0]+"/../x") },
		"a trailing slash":   func(p *Policy) { p.Roots = append(p.Roots, p.Roots[0]+"/") },
		"write tool not mcp": func(p *Policy) { p.WriteTool = "mcp__example__other" },
		"write tool unpinned": func(p *Policy) {
			p.MCP[postTool] = Args{"target": {Value: ptr("T123")}, "text": {Match: "(?s).*", Required: true}}
		},
		"cap of zero":       func(p *Policy) { p.MaxCalls = map[string]int{"mcp__example__get_thing": 0} },
		"cap on a stranger": func(p *Policy) { p.MaxCalls = map[string]int{"mcp__example__other": 1} },
		"a bad rule":        func(p *Policy) { p.MCP["mcp__example__get_thing"] = Args{"id": {}} },
		"not an mcp name":   func(p *Policy) { p.MCP["Write"] = Args{} },
	} {
		p := good
		p.Roots = append([]string{}, good.Roots...)
		p.MCP = map[string]Args{}
		for k, v := range good.MCP {
			p.MCP[k] = v
		}
		change(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A cap on a built-in tool the policy allows is fine.
	p := good
	p.MaxCalls = map[string]int{Read: 3}
	if err := p.Validate(); err != nil {
		t.Errorf("a cap on Read: %v", err)
	}
}

// TestDecideEmptyRoot: a root of "" must never make every absolute path
// readable (the hole a run without a checkout would open), even if a policy
// that Validate refuses reached Decide.
func TestDecideEmptyRoot(t *testing.T) {
	f := newFixture(t)
	f.policy.Roots = []string{f.ctx, ""}
	if d := Decide(f.policy, call(Read, map[string]any{"file_path": filepath.Join(f.outside, "secret")})); d.Allow {
		t.Error("an empty root lets a file outside be read")
	}
	if d := Decide(f.policy, call(Read, map[string]any{"file_path": filepath.Join(f.ctx, "pr.json")})); !d.Allow {
		t.Errorf("the real root no longer works: %+v", d)
	}
}

func TestArgsValidateValue(t *testing.T) {
	for name, tt := range map[string]struct {
		args         Args
		placeholders []string
		ok           bool
	}{
		"literal":                 {Args{"t": {Value: ptr("C1")}}, nil, true},
		"empty literal":           {Args{"t": {Value: ptr("")}}, nil, true},
		"placeholder allowed":     {Args{"t": {Value: ptr("{message}")}}, []string{"message", "ref"}, true},
		"two placeholders":        {Args{"t": {Value: ptr("{ref}: {message}")}}, []string{"message", "ref"}, true},
		"misspelt placeholder":    {Args{"t": {Value: ptr("{mesage}")}}, []string{"message", "ref"}, false},
		"placeholder not allowed": {Args{"t": {Value: ptr("{message}")}}, nil, false},
		"value and match":         {Args{"t": {Value: ptr("x"), Match: "x"}}, nil, false},
		"value and type":          {Args{"t": {Value: ptr("x"), Type: "boolean"}}, nil, false},
	} {
		if err := tt.args.Validate(tt.placeholders...); (err == nil) != tt.ok {
			t.Errorf("%s: Validate = %v, want ok %v", name, err, tt.ok)
		}
	}
}

func TestArgsBind(t *testing.T) {
	a := Args{
		"text":   {Value: ptr("{message}"), Required: true},
		"thread": {Value: ptr("{ref}")},
		"target": {Match: "C[0-9]+"},
	}
	// The message holds a placeholder's text: one pass leaves it as it is.
	b, err := a.Bind(map[string]string{"message": "see {ref} and {message}", "ref": "1.2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := *b["text"].Value; got != "see {ref} and {message}" {
		t.Errorf("text = %q: a replacement was scanned again", got)
	}
	if got := *b["thread"].Value; got != "1.2" || !b["text"].Required || b["target"].Match != "C[0-9]+" {
		t.Errorf("bound rules = %+v", b)
	}
	if *a["text"].Value != "{message}" {
		t.Error("Bind changed the rules it was given")
	}
	if _, err := a.Bind(map[string]string{"message": "x"}); err == nil {
		t.Error("a placeholder without a value is not an error")
	}
	// A bound policy holds literals: its braces are text, not placeholders.
	p := writeFixture(t, "{message} as text").policy
	if err := p.Validate(); err != nil {
		t.Errorf("a bound text with braces: %v", err)
	}
}

func TestDecideValue(t *testing.T) {
	text := "| 🟢 **Recovered** | `svc` · `eu` |\n|---|---|\n| What | ok \\| fine |\n"
	f := writeFixture(t, text)
	post := func(s string) Input {
		return call(postTool, map[string]any{"target": "T123", "text": s, "thread": "1796641751.122939"})
	}
	if d := Decide(f.policy, post(text)); !d.Allow {
		t.Fatalf("the exact text is refused: %+v", d)
	}
	for name, tt := range map[string]struct {
		got, want string // want: a part the reason must hold
	}{
		"one character": {strings.Replace(text, "Recovered", "Recovred", 1), "at character 11"},
		"cut short":     {text[:20], "ends after"},
		"extra at end":  {text + "!", "past the end"},
		"no newline":    {strings.TrimSuffix(text, "\n"), "ends after"},
		"pipe unescape": {strings.Replace(text, `\|`, "|", 1), "differs"},
	} {
		d := Decide(f.policy, post(tt.got))
		if d.Allow || !strings.Contains(d.Reason, tt.want) {
			t.Errorf("%s: %+v, want a refusal saying %q", name, d, tt.want)
		}
		if len(d.Reason) > 400 {
			t.Errorf("%s: the reason repeats too much of the text (%d bytes)", name, len(d.Reason))
		}
	}
	// The target is pinned too, and an unlisted argument is refused.
	if d := Decide(f.policy, call(postTool, map[string]any{"target": "T999", "text": text})); d.Allow {
		t.Error("another target is allowed")
	}
	if d := Decide(f.policy, call(postTool, map[string]any{"target": "T123", "text": text, "broadcast": true})); d.Allow {
		t.Error("an unlisted argument is allowed")
	}
}

func TestLimit(t *testing.T) {
	log := func(rs ...Record) []byte {
		var b bytes.Buffer
		for _, r := range rs {
			j, _ := json.Marshal(r)
			b.Write(append(j, '\n'))
		}
		return b.Bytes()
	}
	in := func(id string) Input { return Input{ToolName: postTool, ToolUseID: id} }
	if d := limit(in("a"), 1, nil); !d.Allow {
		t.Errorf("the first call is refused: %+v", d)
	}
	once := log(Record{ToolUseID: "a", ToolName: postTool, Allow: true, Write: true})
	if d := limit(in("b"), 1, once); d.Allow {
		t.Error("a second call is allowed")
	}
	if d := limit(in("a"), 1, once); !d.Allow {
		t.Error("the hook run again for the same call is refused")
	}
	refusedFirst := log(Record{ToolUseID: "a", ToolName: postTool, Allow: false}, Record{ToolUseID: "x", ToolName: "mcp__example__get_thing", Allow: true})
	if d := limit(in("b"), 1, refusedFirst); !d.Allow {
		t.Error("a refused call, or another tool's call, counted against the cap")
	}
	if d := limit(in(""), 1, nil); d.Allow {
		t.Error("a call without an id is allowed")
	}
	if d := limit(in("b"), 5, append(once, []byte("{not json\n")...)); d.Allow {
		t.Error("a log line that cannot be read does not fail closed")
	}
}

// TestMainCaps runs the hook as the CLI would, with calls in parallel.
func TestMainCaps(t *testing.T) {
	text := "the report"
	f := writeFixture(t, text)
	path, sum := writePolicy(t, f.policy)
	hook := func(id, tool string, input map[string]any) bool {
		b, _ := json.Marshal(map[string]any{"tool_name": tool, "tool_use_id": id, "tool_input": input})
		var out bytes.Buffer
		if code := Main([]string{path, sum}, bytes.NewReader(b), &out); code != 0 {
			t.Errorf("exit %d", code)
		}
		return out.Len() == 0
	}
	postIn := map[string]any{"target": "T123", "text": text}

	// Eight posts at once: exactly one gets through.
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hook(fmt.Sprintf("p%d", i), postTool, postIn) {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 1 {
		t.Fatalf("%d of 8 parallel posts allowed, want 1", allowed)
	}
	var first string
	writes := 0
	for _, r := range records(t, f.policy.Log) {
		if r.ToolName == postTool && !r.Write {
			t.Errorf("a post is not marked as a write: %+v", r)
		}
		if r.Allow && r.Write {
			writes++
			first = r.ToolUseID
		}
	}
	if writes != 1 {
		t.Errorf("%d allowed writes in the log, want 1", writes)
	}
	// The hook run again for the allowed post: the same answer, still one write.
	if !hook(first, postTool, postIn) {
		t.Error("the allowed post, asked again, is refused")
	}

	// A capped read tool: two calls, then a refusal.
	get := map[string]any{"id": "EX-1"}
	if !hook("g1", "mcp__example__get_thing", get) || !hook("g2", "mcp__example__get_thing", get) {
		t.Error("calls within the cap are refused")
	}
	if hook("g3", "mcp__example__get_thing", get) {
		t.Error("a third call over a cap of 2 is allowed")
	}
	// An uncapped tool is not limited.
	for i := range 5 {
		if !hook(fmt.Sprintf("r%d", i), Read, map[string]any{"file_path": filepath.Join(f.ctx, "pr.json")}) {
			t.Error("an uncapped read is refused")
		}
	}
}

func TestMainStrictPolicy(t *testing.T) {
	f := newFixture(t)
	f.policy.Log = filepath.Join(t.TempDir(), "guard.jsonl")
	pass := `{"tool_name":"Read","tool_use_id":"u1","tool_input":{"file_path":"` + filepath.Join(f.ctx, "pr.json") + `"}}`
	run := func(policy []byte) string {
		p := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(p, policy, 0o600); err != nil {
			t.Fatal(err)
		}
		path, sum := p, sha(policy)
		var out bytes.Buffer
		Main([]string{path, sum}, strings.NewReader(pass), &out)
		return out.String()
	}
	good, _ := json.Marshal(f.policy)
	if out := run(good); out != "" {
		t.Fatalf("a good policy refuses: %s", out)
	}
	var m map[string]any
	_ = json.Unmarshal(good, &m)
	m["new_rule_from_a_newer_vidan"] = true
	unknown, _ := json.Marshal(m)
	if out := run(unknown); !strings.Contains(out, "deny") || !strings.Contains(out, "unknown field") {
		t.Errorf("a policy field the guard does not know: %q, want a refusal", out)
	}
	f.policy.Roots = append(f.policy.Roots, "")
	empty, _ := json.Marshal(f.policy)
	if out := run(empty); !strings.Contains(out, "deny") {
		t.Errorf("a policy with an empty root: %q, want a refusal", out)
	}
}

// TestForbidden: what a run writes never names vidan, nor a configured word,
// whatever the rules allow; reads are not limited.
func TestForbidden(t *testing.T) {
	f := newFixture(t)
	f.policy.MCP[postTool] = Args{
		"target": {Value: ptr("T123"), Required: true},
		"text":   {Match: `(?s).*`, Required: true},
	}
	f.policy.MCP["mcp__example__search"] = Args{"query": {Match: `(?s).*`}}
	f.policy.WriteTool = postTool
	f.policy.Forbidden = []string{"SecretProject"}
	post := func(text string) Decision {
		return Decide(f.policy, call(postTool, map[string]any{"target": "T123", "text": text}))
	}
	if d := post("| 🟢 **Recovered** | `svc` |"); !d.Allow {
		t.Fatalf("an ordinary text is refused: %+v", d)
	}
	for _, text := range []string{
		"posted by vidan",
		"see ~/.local/state/VIDAN/runs/x",
		"VIDAN_AT was set",
		"vi​dan with a zero-width space",
		"Vidanović", // a name that holds it is refused too: never posted is the rule
		"the secretproject plan",
	} {
		if d := post(text); d.Allow || !strings.Contains(d.Reason, "may never write") {
			t.Errorf("%q: %+v, want a refusal", text, d)
		}
	}
	if d := Decide(f.policy, call(postTool, map[string]any{"target": "T123", "text": "ok", "extra": "vidan"})); d.Allow {
		t.Error("an unlisted argument holding the word is allowed")
	}
	if d := Decide(f.policy, call("mcp__example__search", map[string]any{"query": "vidan"})); !d.Allow {
		t.Errorf("a read naming vidan is refused: %+v", d)
	}

	// A policy whose pinned text already holds a forbidden word never loads.
	for name, p := range map[string]Policy{
		"self name": writeFixture(t, "made by Vidan").policy,
		"another word": func() Policy {
			p := writeFixture(t, "the SecretProject plan").policy
			p.Forbidden = []string{"secretproject"}
			return p
		}(),
		"empty word": func() Policy { p := writeFixture(t, "ok").policy; p.Forbidden = []string{" "}; return p }(),
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate passed", name)
		}
	}
}
