// Package session runs one Claude Code session behind vidan's guard, for a
// review, a bug pass or a pipeline's stage: the CLI's arguments and
// environment, the guard's policy and the hook that runs it before every
// tool call, the check of what the session starts with, and the audit of
// every tool result against the guard's log.
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/reviewer"
)

// PlainPath matches a path the hook command, the CLI's tool rules and the
// guard can all take as one plain word.
var PlainPath = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// Spec is one session.
type Spec struct {
	// Bin and ConfigDir are the CLI and its login (review.claude).
	Bin, ConfigDir string
	Model, Effort  string
	MaxBudgetUSD   float64
	Timeout        time.Duration
	// CLIVersion is the version checked before the session; the session
	// must start with it. Empty: not checked.
	CLIVersion string
	// Guard is the vidan binary the CLI runs, as `vidan guard`, before every
	// tool call.
	Guard string

	// Dir receives the session's files: instructions.md, prompt.md,
	// schema.json, events.jsonl, policy.json, settings.json, guard.jsonl.
	Dir string
	// Cwd is the CLI's working directory.
	Cwd string
	// Tmp and Zdot are the session's TMPDIR, and an empty directory its
	// shell reads its zsh configuration from.
	Tmp, Zdot string

	Prompt       string
	Instructions string
	// Schema is the structured output's JSON schema; nil for none.
	Schema []byte
	// AddDirs are the directories besides Cwd the CLI may read.
	AddDirs []string
	// Policy is what the guard allows: roots, tools (StructuredOutput among
	// them with a Schema), scripts, MCP tools, the write tool. Run sets its
	// Log.
	Policy guard.Policy
	// Env are the configured variables; Vars are vidan's for the skills'
	// scripts (VIDAN_*). vidan's own and Vars win over Env.
	Env, Vars map[string]string
	// Progress, when set, is told every tool call.
	Progress func(claude.ToolUse)
	// Sandbox, when set, runs every Bash command inside the CLI's sandbox. A
	// policy that writes files or runs commands besides scripts (a fix run)
	// is refused without one.
	Sandbox *Sandbox
}

// Sandbox is what the CLI's Bash sandbox lets a command reach (macOS
// Seatbelt): nothing under Home but AllowRead and AllowWrite, writes only in
// AllowWrite but never in DenyWrite, no local port, and the network only to
// AllowedDomains, through the sandbox's proxy (none: no network). Paths are
// absolute and clean.
type Sandbox struct {
	Home                             string
	AllowRead, AllowWrite, DenyWrite []string
	AllowedDomains                   []string
}

// domainRE is a host name the sandbox's proxy may let through.
var domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// settings is the sandbox block of the CLI's settings: on, failing closed
// when the sandbox is not available, with no way for a command to run
// outside it, and no Bash allowed only because it is sandboxed.
func (sb Sandbox) settings() (map[string]any, error) {
	clean := func(what string, ps ...string) error {
		for _, p := range ps {
			if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
				return fmt.Errorf("the sandbox's %s path %q is not an absolute, clean path below /", what, p)
			}
		}
		return nil
	}
	if sb.Home == "" {
		return nil, fmt.Errorf("the sandbox has no home directory to keep closed")
	}
	if err := errors.Join(clean("home", sb.Home), clean("read", sb.AllowRead...), clean("write", sb.AllowWrite...), clean("deny-write", sb.DenyWrite...)); err != nil {
		return nil, err
	}
	for _, w := range sb.AllowWrite {
		if w == sb.Home {
			return nil, fmt.Errorf("the sandbox may not write the whole home directory")
		}
	}
	for _, d := range sb.AllowedDomains {
		if !domainRE.MatchString(d) {
			return nil, fmt.Errorf("the sandbox's domain %q is not a lower-case host name", d)
		}
	}
	network := map[string]any{"allowLocalBinding": false}
	if len(sb.AllowedDomains) > 0 {
		network["allowedDomains"] = slices.Clone(sb.AllowedDomains)
	}
	return map[string]any{
		"enabled": true, "failIfUnavailable": true, "allowUnsandboxedCommands": false, "autoAllowBashIfSandboxed": false,
		"filesystem": map[string]any{
			"denyRead":   []string{sb.Home + "/"},
			"allowRead":  append(slices.Clone(sb.AllowWrite), sb.AllowRead...),
			"allowWrite": slices.Clone(sb.AllowWrite),
			"denyWrite":  slices.Clone(sb.DenyWrite),
		},
		"network": network,
	}, nil
}

// Result is what a session did and returned.
type Result struct {
	Init claude.Init
	claude.Result
	DurationMS int64
}

// Run runs the session. It returns what the session got done also when it
// fails; the error is tagged with its event.Error* kind (KindOf).
func Run(ctx context.Context, s Spec) (Result, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return Result{}, err
	}
	instructions := filepath.Join(s.Dir, "instructions.md")
	files := map[string][]byte{"instructions.md": []byte(s.Instructions), "prompt.md": []byte(s.Prompt)}
	if s.Schema != nil {
		files["schema.json"] = s.Schema
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(s.Dir, name), content, 0o600); err != nil {
			return Result{}, err
		}
	}
	events, err := os.OpenFile(filepath.Join(s.Dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Result{}, err
	}
	defer events.Close()
	policy, settings, err := WriteSettings(s.Guard, s.Policy, s.Dir, s.Sandbox)
	if err != nil {
		return Result{}, err
	}

	// The configured variables first, vidan's last: vidan's win.
	extra := maps.Clone(s.Env)
	if extra == nil {
		extra = map[string]string{}
	}
	maps.Copy(extra, map[string]string{
		"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",
		"GIT_CONFIG_GLOBAL":                    "/dev/null",
		"GIT_CONFIG_NOSYSTEM":                  "1",
		"GIT_TERMINAL_PROMPT":                  "0",
		"TMPDIR":                               s.Tmp,
		// The CLI's Bash runs in the user's shell, after a snapshot of its
		// configuration: an empty ZDOTDIR keeps the user's zsh files out.
		"SHELL":   "/bin/zsh",
		"ZDOTDIR": s.Zdot,
	})
	maps.Copy(extra, s.Vars)

	builtins := slices.DeleteFunc(slices.Clone(policy.Tools), func(t string) bool { return t == guard.StructuredOutput })
	rules := slices.DeleteFunc(slices.Clone(builtins), func(t string) bool {
		return t == guard.Bash || t == guard.ToolSearch || t == guard.Edit || t == guard.Write
	})
	// The file tools write only inside the write roots: the CLI's rule for
	// Edit covers Write too, and "//" makes the path absolute.
	for _, r := range policy.WriteRoots {
		rules = append(rules, "Edit(/"+r+"/**)")
	}
	for _, sp := range policy.Scripts {
		rules = append(rules, "Bash(python3 "+sp.Path+":*)")
	}
	for _, c := range policy.Commands {
		rules = append(rules, "Bash("+strings.Join(c, " ")+":*)")
	}
	if len(policy.MCP) > 0 {
		rules = append(append(rules, guard.ToolSearch), slices.Sorted(maps.Keys(policy.MCP))...)
	}
	args := []string{"-p", s.Prompt, "--append-system-prompt-file", instructions}
	for _, d := range s.AddDirs {
		args = append(args, "--add-dir", d)
	}
	args = append(args,
		"--restricted",
		"--tools", strings.Join(builtins, ","),
		"--allowedTools", strings.Join(rules, " "),
		"--settings", settings,
	)
	if len(policy.MCP) == 0 {
		// It also keeps out the account's connectors, which then do not
		// even get offered.
		args = append(args, "--strict-mcp-config")
	}
	args = append(args,
		"--disable-slash-commands",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--output-format", "stream-json", "--verbose",
	)
	if s.Schema != nil {
		args = append(args, "--json-schema", string(s.Schema))
	}
	args = append(args,
		"--no-session-persistence",
		"--max-budget-usd", strconv.FormatFloat(s.MaxBudgetUSD, 'f', -1, 64),
		"--model", s.Model,
	)
	if s.Effort != "" {
		args = append(args, "--effort", s.Effort)
	}
	inv := claude.Invocation{
		Bin: s.Bin, Dir: s.Cwd, Env: claude.Env(s.ConfigDir, extra), Args: args,
		Timeout:      s.Timeout,
		Events:       events,
		CheckInit:    checkInit(s.CLIVersion, policy.Tools),
		OnToolResult: func(tr claude.ToolResult) error { return audit(policy.Log, tr) },
		OnToolUse:    s.Progress,
	}
	started := time.Now()
	init, res, runErr := claude.Run(ctx, inv)
	out := Result{Init: init, Result: res, DurationMS: time.Since(started).Milliseconds()}
	if runErr != nil {
		return out, WithKind(CLIKind(runErr), runErr)
	}
	return out, nil
}

// WritePolicy writes p, with its log in dir, and the CLI settings that run
// the guard before every tool call, into dir; it returns the policy as
// written and the settings' path.
func WritePolicy(guardBin string, p guard.Policy, dir string) (guard.Policy, string, error) {
	return WriteSettings(guardBin, p, dir, nil)
}

// WriteSettings is WritePolicy with the sandbox's block in the settings,
// when sb is set. A policy that writes files or runs commands besides its
// scripts is refused without a sandbox: what those commands run is
// model-written code.
func WriteSettings(guardBin string, p guard.Policy, dir string, sb *Sandbox) (guard.Policy, string, error) {
	if guardBin == "" || !PlainPath.MatchString(guardBin) {
		return guard.Policy{}, "", fmt.Errorf("the guard binary %q is not a plain path", guardBin)
	}
	if sb == nil && (len(p.WriteRoots) > 0 || len(p.Commands) > 0) {
		return guard.Policy{}, "", fmt.Errorf("the policy writes files or runs commands, which a session does only in a sandbox")
	}
	for _, r := range p.WriteRoots {
		if !PlainPath.MatchString(r) {
			return guard.Policy{}, "", fmt.Errorf("the write root %q is not a plain path", r)
		}
	}
	p.Log = filepath.Join(dir, "guard.jsonl")
	// The guard refuses every call under a policy that does not pass; say so
	// before the session starts.
	if err := p.Validate(); err != nil {
		return guard.Policy{}, "", fmt.Errorf("the guard policy: %w", err)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return guard.Policy{}, "", err
	}
	policyPath := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policyPath, b, 0o600); err != nil {
		return guard.Policy{}, "", err
	}
	sum := sha256.Sum256(b)
	settings := map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{
		"matcher": "*",
		"hooks": []any{map[string]any{
			"type": "command", "command": guardBin + " guard " + policyPath + " " + hex.EncodeToString(sum[:]), "timeout": 30,
		}},
	}}}}
	if sb != nil {
		block, err := sb.settings()
		if err != nil {
			return guard.Policy{}, "", err
		}
		settings["sandbox"] = block
	}
	b, err = json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return guard.Policy{}, "", err
	}
	settingsPath := filepath.Join(dir, "settings.json")
	return p, settingsPath, os.WriteFile(settingsPath, b, 0o600)
}

// audit checks a tool result against the guard's log: the guard decided the
// call, and a call it refused did not run. The CLI refuses some calls itself
// before any hook runs (an unknown tool, invalid input); those come back as
// errors starting with <tool_use_error>. Anything else means a hook failed
// open, and the run stops.
func audit(log string, tr claude.ToolResult) error {
	b, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading the guard's log: %w", err)
	}
	var rec *guard.Record
	for _, line := range strings.Split(string(b), "\n") {
		var r guard.Record
		if json.Unmarshal([]byte(line), &r) == nil && r.ToolUseID == tr.ToolUseID {
			rec = &r
		}
	}
	switch {
	case rec == nil && tr.IsError && strings.HasPrefix(strings.TrimSpace(tr.Text), "<tool_use_error>"):
		return nil
	case rec == nil:
		return fmt.Errorf("tool call %s ran without the guard's decision", tr.ToolUseID)
	case !rec.Allow && !tr.IsError:
		return fmt.Errorf("the guard refused %s (%s), but it ran", rec.ToolName, tr.ToolUseID)
	}
	return nil
}

// checkInit refuses a session with tools beyond allowed, any MCP server
// other than the account's claude.ai connectors, any skill or slash command,
// another permission mode, or a CLI version other than the one checked
// before the run. The connectors load in the background, all of them
// together, and the init line lists them when they were there first: what
// a session may call of them is still only its allowed tools, and the guard
// decides each call.
func checkInit(version string, allowed []string) func(claude.Init) error {
	allowed = slices.Clone(allowed)
	return func(i claude.Init) error {
		var errs []error
		for _, t := range i.Tools {
			if !slices.Contains(allowed, t) {
				errs = append(errs, fmt.Errorf("tool %s", t))
			}
		}
		for _, raw := range i.MCPServers {
			if name, ok := connector(raw); !ok {
				errs = append(errs, fmt.Errorf("MCP server %s", name))
			}
		}
		if len(i.Skills) > 0 || len(i.SlashCommands) > 0 {
			errs = append(errs, fmt.Errorf("%d skill(s) and %d slash command(s)", len(i.Skills), len(i.SlashCommands)))
		}
		if i.PermissionMode != "dontAsk" {
			errs = append(errs, fmt.Errorf("permission mode %q", i.PermissionMode))
		}
		if version != "" && i.Version != version {
			errs = append(errs, fmt.Errorf("CLI version %s, checked %s", i.Version, version))
		}
		if len(errs) > 0 {
			return fmt.Errorf("the session has more than this run may use: %w", errors.Join(errs...))
		}
		return nil
	}
}

// connectorPrefix starts the name of each of the account's claude.ai
// connectors in the init line, such as "claude.ai Chat".
const connectorPrefix = "claude.ai "

// connector returns the name of an init line's MCP server, and whether it is
// one of the account's connectors.
func connector(raw json.RawMessage) (string, bool) {
	var s struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &s) != nil || s.Name == "" {
		return strconv.Quote(string(raw)), false
	}
	return strconv.Quote(s.Name), strings.HasPrefix(s.Name, connectorPrefix) && len(s.Name) > len(connectorPrefix)
}

// Progress prints one line per tool call to w, with paths relative to the
// first of roots that holds them.
func Progress(w io.Writer, roots ...string) func(claude.ToolUse) {
	rel := func(p string) string {
		for _, root := range roots {
			if root == "" {
				continue
			}
			if r, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(r, "..") {
				return r
			}
		}
		return p
	}
	return func(tu claude.ToolUse) {
		var in struct {
			FilePath string `json:"file_path"`
			Path     string `json:"path"`
			Pattern  string `json:"pattern"`
			Command  string `json:"command"`
			Query    string `json:"query"`
		}
		_ = json.Unmarshal(tu.Input, &in)
		var line string
		switch tu.Name {
		case "Read":
			line = "read  " + rel(in.FilePath)
		case "Grep":
			line = "grep  " + in.Pattern
			if in.Path != "" {
				line += "  in " + rel(in.Path)
			}
		case "Glob":
			line = "glob  " + in.Pattern
		case "Bash":
			line = "run   " + in.Command
			if words, err := guard.Split(in.Command); err == nil && len(words) >= 2 && words[0] == "python3" {
				line = "run   " + strings.Join(append([]string{rel(words[1])}, words[2:]...), " ")
			}
		case "ToolSearch":
			line = "load  " + in.Query
		case "StructuredOutput":
			line = "answer"
		default:
			line = "call  " + tu.Name + " " + string(tu.Input)
		}
		fmt.Fprintf(w, "  %s\n", strings.Join(strings.Fields(reviewer.Clean(line)), " "))
	}
}

// KindError tags an error with its event.Error* kind.
type KindError struct {
	Kind string
	Err  error
}

func (e KindError) Error() string { return e.Err.Error() }
func (e KindError) Unwrap() error { return e.Err }

// WithKind tags err with kind.
func WithKind(kind string, err error) error { return KindError{kind, err} }

// KindOf returns the kind err is tagged with, if any.
func KindOf(err error) (string, bool) {
	var ke KindError
	if errors.As(err, &ke) {
		return ke.Kind, true
	}
	return "", false
}

// CLIKind is the kind of an error of claude.Run.
func CLIKind(err error) string {
	switch {
	case errors.Is(err, claude.ErrStopped):
		return event.ErrorStopped
	case errors.Is(err, claude.ErrTimeout):
		return event.ErrorTimeout
	case errors.Is(err, claude.ErrInit):
		return event.ErrorInit
	case errors.Is(err, claude.ErrBudget):
		return event.ErrorBudget
	case errors.Is(err, claude.ErrAudit):
		return event.ErrorVidan
	}
	return event.ErrorCLI
}
