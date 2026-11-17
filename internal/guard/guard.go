// Package guard decides, for each tool call of a review session, whether the
// call may run. vidan writes a Policy for each run; the CLI calls `vidan
// guard` as a PreToolUse hook before every call, and the guard answers with
// Decide.
//
// The guard only refuses. A call it lets through still has to pass the
// CLI's own permission rules, which vidan sets to the same tools: two layers
// that must agree. Anything the guard cannot parse, or does not know, is
// refused.
package guard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Built-in tools a policy may allow.
const (
	Read             = "Read"
	Grep             = "Grep"
	Glob             = "Glob"
	Bash             = "Bash"
	ToolSearch       = "ToolSearch"
	StructuredOutput = "StructuredOutput"
)

// Policy is what one review run may do. Paths are absolute and resolved
// (no symbolic links), as Decide compares them as strings.
type Policy struct {
	// Roots are the directories the session may read: the context
	// directory, the checkout and the skills copy.
	Roots []string `json:"roots"`
	// Tools are the built-in tools allowed.
	Tools []string `json:"tools"`
	// Scripts are the scripts Bash may run, with python3.
	Scripts []Script `json:"scripts,omitempty"`
	// MCP maps each allowed MCP tool to the rules for its arguments.
	MCP map[string]Args `json:"mcp,omitempty"`
	// Log is the file the guard appends a record of each decision to.
	Log string `json:"log"`
}

// Script is a script Bash may run, and the SHA-256 of its content.
type Script struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// Args are the rules for an MCP tool's arguments, by key. A key that is not
// listed is refused.
type Args map[string]Arg

// Arg is the rule for one argument.
type Arg struct {
	// Match is a regular expression a string value must match in full.
	Match string `json:"match,omitempty" yaml:"match"`
	// Type is the JSON type of a value that is not a string: "boolean" or
	// "number". An argument has either Match or Type.
	Type string `json:"type,omitempty" yaml:"type"`
	// Required arguments must be present.
	Required bool `json:"required,omitempty" yaml:"required"`
}

// Validate checks the rules themselves.
func (a Args) Validate() error {
	for key, arg := range a {
		switch {
		case arg.Match != "" && arg.Type != "":
			return fmt.Errorf("argument %s has both match and type", key)
		case arg.Match != "":
			if _, err := regexp.Compile(anchor(arg.Match)); err != nil {
				return fmt.Errorf("argument %s: match: %w", key, err)
			}
		case arg.Type == "boolean" || arg.Type == "number":
		default:
			return fmt.Errorf("argument %s needs match (for a string) or type boolean or number", key)
		}
	}
	return nil
}

func anchor(re string) string { return `^(?:` + re + `)$` }

// Input is the part of the CLI's PreToolUse hook input the guard reads.
type Input struct {
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	ToolUseID string          `json:"tool_use_id"`
}

// Decision is the guard's answer for one call.
type Decision struct {
	Allow  bool
	Reason string // why a call is refused, for the model to read
}

func deny(format string, a ...any) Decision {
	return Decision{Reason: fmt.Sprintf(format, a...)}
}

var allow = Decision{Allow: true}

// The keys each built-in tool may have in its input, as CLI 2.1.323 names
// them (asked of the CLI, 2026-11-17). A key not listed is refused: an
// unknown parameter could change what the tool does.
var builtinKeys = map[string][]string{
	Read:             {"file_path", "offset", "limit", "pages", "allow_large"},
	Grep:             {"pattern", "path", "glob", "type", "output_mode", "-i", "-n", "-o", "-A", "-B", "-C", "context", "head_limit", "offset", "multiline"},
	Glob:             {"pattern", "path"},
	Bash:             {"command", "description", "timeout"},
	ToolSearch:       {"query", "max_results"},
	StructuredOutput: nil, // its input is the answer, checked by the CLI's schema
}

// Decide answers whether the call in input may run under p.
func Decide(p Policy, input Input) Decision {
	name := input.ToolName
	if strings.HasPrefix(name, "mcp__") {
		rules, ok := p.MCP[name]
		if !ok {
			return deny("the tool %s is not allowed in this review", name)
		}
		return decideMCP(name, rules, input.ToolInput)
	}
	keys, known := builtinKeys[name]
	if !known || !slices.Contains(p.Tools, name) {
		return deny("the tool %s is not allowed in this review", name)
	}
	if name == StructuredOutput {
		return allow
	}
	fields, err := object(input.ToolInput)
	if err != nil {
		return deny("%s: %v", name, err)
	}
	for k := range fields {
		if !slices.Contains(keys, k) {
			return deny("%s: the parameter %q is not allowed", name, k)
		}
	}
	switch name {
	case Read:
		return decidePath(p, Read, fields, "file_path", true)
	case Grep:
		if d := decidePath(p, Grep, fields, "path", false); !d.Allow {
			return d
		}
		return decidePattern(fields, "glob")
	case Glob:
		if d := decidePath(p, Glob, fields, "path", false); !d.Allow {
			return d
		}
		return decidePattern(fields, "pattern")
	case Bash:
		return decideBash(p, fields)
	}
	return allow // ToolSearch: it only loads tools; calling them is decided here
}

// object decodes a tool input into its fields, keeping keys exactly as sent:
// Go's struct decoding would match keys without regard to case, and so
// check a different field from the one the tool reads.
func object(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("the input is not a JSON object")
	}
	return fields, nil
}

// stringField returns fields[key] as a string, and whether it is present.
func stringField(fields map[string]json.RawMessage, key string) (string, bool, error) {
	raw, ok := fields[key]
	if !ok {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", true, fmt.Errorf("%s is not a string", key)
	}
	return s, true, nil
}

// decidePath checks that fields[key], a path, resolves inside a root.
func decidePath(p Policy, tool string, fields map[string]json.RawMessage, key string, required bool) Decision {
	path, ok, err := stringField(fields, key)
	switch {
	case err != nil:
		return deny("%s: %v", tool, err)
	case !ok && required:
		return deny("%s: %s is missing", tool, key)
	case !ok:
		return allow // the tool's default is the working directory, the context directory
	}
	if !inRoots(p.Roots, path) {
		return deny("%s: %s is outside what this review may read (the context directory, the checkout and the skills)", tool, path)
	}
	return allow
}

// inRoots reports whether path, resolved, is a root or inside one. A path
// that does not exist is not.
func inRoots(roots []string, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, r := range roots {
		if real == r || strings.HasPrefix(real, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// decidePattern refuses a file pattern that could reach outside the
// directory it is matched in.
func decidePattern(fields map[string]json.RawMessage, key string) Decision {
	pattern, ok, err := stringField(fields, key)
	if err != nil {
		return deny("%v", err)
	}
	if ok && (strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, "~") || slices.Contains(strings.Split(pattern, "/"), "..")) {
		return deny("the pattern %q reaches outside the directory it searches", pattern)
	}
	return allow
}

// decideMCP checks an MCP tool's arguments against its rules.
func decideMCP(name string, rules Args, raw json.RawMessage) Decision {
	fields, err := object(raw)
	if err != nil {
		return deny("%s: %v", name, err)
	}
	for key, value := range fields {
		rule, ok := rules[key]
		if !ok {
			return deny("%s: the argument %q is not allowed", name, key)
		}
		switch rule.Type {
		case "boolean":
			if v := bytes.TrimSpace(value); !bytes.Equal(v, []byte("true")) && !bytes.Equal(v, []byte("false")) {
				return deny("%s: %s must be true or false", name, key)
			}
		case "number":
			if !isNumber(value) {
				return deny("%s: %s must be a number", name, key)
			}
		default:
			var s string
			if err := json.Unmarshal(value, &s); err != nil {
				return deny("%s: %s must be a string", name, key)
			}
			re, err := regexp.Compile(anchor(rule.Match))
			if err != nil || !re.MatchString(s) {
				return deny("%s: %s %q is not allowed", name, key, s)
			}
		}
	}
	for key, rule := range rules {
		if _, ok := fields[key]; rule.Required && !ok {
			return deny("%s: %s is required", name, key)
		}
	}
	return allow
}

// decideBash checks a command: python3, the exact path of an allowed script,
// then arguments, each a bare word or a single-quoted string, separated by
// single spaces. Nothing the shell would expand or chain gets through.
func decideBash(p Policy, fields map[string]json.RawMessage) Decision {
	for _, k := range []string{"description"} {
		if _, ok, err := stringField(fields, k); ok && err != nil {
			return deny("Bash: %v", err)
		}
	}
	if raw, ok := fields["timeout"]; ok && !isNumber(raw) {
		return deny("Bash: timeout must be a number")
	}
	command, ok, err := stringField(fields, "command")
	switch {
	case err != nil:
		return deny("Bash: %v", err)
	case !ok:
		return deny("Bash: command is missing")
	}
	words, err := Split(command)
	if err != nil {
		return deny("Bash: %v. Run one script as: python3 <script path> <arguments>, each argument a plain word or in single quotes", err)
	}
	if len(words) < 2 || words[0] != "python3" {
		return deny("Bash: only this review's scripts run, as: python3 <script path> <arguments>")
	}
	i := slices.IndexFunc(p.Scripts, func(s Script) bool { return s.Path == words[1] })
	if i < 0 {
		return deny("Bash: %s is not one of this review's scripts", words[1])
	}
	if err := checkHash(p.Scripts[i]); err != nil {
		return deny("Bash: %v", err)
	}
	for _, arg := range words[2:] {
		value := arg
		if strings.HasPrefix(value, "--") {
			if _, v, ok := strings.Cut(value, "="); ok {
				value = v
			}
		}
		if strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~") || slices.Contains(strings.Split(value, "/"), "..") {
			return deny("Bash: the argument %q is a path outside the repository; the scripts find their files themselves", arg)
		}
	}
	return allow
}

// checkHash checks that the script is a regular file with the content vidan
// hashed.
func checkHash(s Script) error {
	info, err := os.Lstat(s.Path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", s.Path)
	}
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != s.SHA256 {
		return fmt.Errorf("%s changed since the review started", s.Path)
	}
	return nil
}

// bareWord is the set of characters a word outside quotes may have. None of
// them is special to the shell, except "=" at the start of a word, which zsh
// expands to a command's path.
var bareWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// Split splits a command into its words, as the shell would, accepting only
// commands whose words are bare (bareWord, not starting with "=") or wholly
// single-quoted (no control character inside), separated by single spaces.
func Split(command string) ([]string, error) {
	if command == "" {
		return nil, fmt.Errorf("the command is empty")
	}
	var words []string
	for i := 0; ; {
		var word string
		if command[i] == '\'' {
			end := strings.IndexByte(command[i+1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("a single quote is not closed")
			}
			word = command[i+1 : i+1+end]
			if strings.ContainsFunc(word, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return nil, fmt.Errorf("a quoted word holds a control character")
			}
			i += end + 2
		} else {
			end := strings.IndexByte(command[i:], ' ')
			if end < 0 {
				end = len(command) - i
			}
			word = command[i : i+end]
			switch {
			case strings.HasPrefix(word, "="):
				return nil, fmt.Errorf("%q starts with =, which the shell expands", word)
			case !bareWord.MatchString(word):
				return nil, fmt.Errorf("%q holds a character the shell treats specially", word)
			}
			i += end
		}
		words = append(words, word)
		if i == len(command) {
			return words, nil
		}
		if command[i] != ' ' {
			return nil, fmt.Errorf("a quoted word must be followed by a space or the end")
		}
		i++
		if i == len(command) || command[i] == ' ' {
			return nil, fmt.Errorf("words are separated by more than one space, or the command ends with one")
		}
	}
}

// isNumber reports whether raw is a JSON number, not a string holding one.
func isNumber(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return false
	}
	_, ok := v.(json.Number)
	return ok
}
