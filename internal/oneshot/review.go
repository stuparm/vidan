package oneshot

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/skillset"
)

// ReviewInput is what Review needs.
type ReviewInput struct {
	Run        Run
	Repo       string
	PR         github.PullRequest
	Target     Target
	Set        skillset.Set
	Claude     config.Claude
	CLIVersion string // checked before the run
	// MinSeverity is the least severe finding the review shows
	// (review.min_severity); empty shows all.
	MinSeverity string
	// StartedAt is the run's start, to the second; now when zero.
	StartedAt time.Time
	// Guard is the vidan binary the CLI runs, as `vidan guard`, before
	// every tool call.
	Guard string
	// Progress receives one line per tool call; nil for none.
	Progress io.Writer
	// BugPass runs a bug pass before the review; nil for none.
	BugPass *BugPassInput
}

// Review runs the reviewer on a prepared run, read-only, and returns the
// report. Everything it was given and returned is saved under the run's
// review/ directory: instructions.md, prompt.md, schema.json, events.jsonl,
// result.json.
//
// The report is returned also when the review fails or ctx ends, with its
// status and error kind set and what the session got done, and it is saved
// as result.json then too, so that the run can be recorded.
func Review(ctx context.Context, in ReviewInput) (reviewer.Report, error) {
	r := newReport(in)
	dir := filepath.Join(in.Run.Dir, "review")
	err := review(ctx, in, dir, &r)
	r.Status, r.ErrorKind = outcome(ctx, err)
	if err != nil {
		r.Error = err.Error()
	}
	r.Normalize()
	if serr := save(dir, "result.json", r); serr != nil {
		err = errors.Join(err, fmt.Errorf("saving the result: %w", serr))
	}
	return r, err
}

// newReport is the report of a run before it ran: what it reviews, and with
// what.
func newReport(in ReviewInput) reviewer.Report {
	started := in.StartedAt
	if started.IsZero() {
		started = time.Now()
	}
	r := reviewer.Report{
		RunID: in.Run.ID, Reviewer: reviews.Reviewer, Repo: in.Repo, Number: in.PR.Number, Title: in.PR.Title, URL: in.PR.HTMLURL,
		Kind: in.Target.Kind, HeadSHA: in.PR.Head.SHA, MergeBase: in.Run.MergeBase, ReviewAt: in.Target.At.UTC(),
		SetHash: in.Set.Hash, MinSeverity: in.MinSeverity, CLIVersion: in.CLIVersion, StartedAt: started.UTC().Truncate(time.Second),
	}
	for _, s := range in.Set.Skills {
		r.Skills = append(r.Skills, s.Name)
	}
	return r
}

// kindError tags an error with its event.Error* kind.
type kindError struct {
	kind string
	err  error
}

func (e kindError) Error() string { return e.err.Error() }
func (e kindError) Unwrap() error { return e.err }

func withKind(kind string, err error) error { return kindError{kind, err} }

// outcome is the status and error kind of a run that ended with err. A run
// whose ctx ended is abandoned and stopped, whatever failed on the way out;
// otherwise it failed with the kind its error was tagged with, vidan's own
// when untagged.
func outcome(ctx context.Context, err error) (status, kind string) {
	switch {
	case err == nil:
		return event.RunSucceeded, ""
	case errors.Is(err, claude.ErrStopped) || ctx.Err() != nil:
		return event.RunAbandoned, event.ErrorStopped
	}
	var ke kindError
	if errors.As(err, &ke) {
		return event.RunFailed, ke.kind
	}
	return event.RunFailed, event.ErrorVidan
}

// cliKind is the kind of an error of claude.Run.
func cliKind(err error) string {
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

// review fills r with what the session did and returned.
func review(ctx context.Context, in ReviewInput, dir string, r *reviewer.Report) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cl := in.Claude
	// review.claude.timeout covers the bug pass and the review together.
	deadline := time.Now().Add(time.Duration(cl.Timeout))
	var cands []reviewer.Candidate
	passState := ""
	if in.BugPass != nil {
		timeout := min(time.Duration(in.BugPass.Config.Timeout), time.Until(deadline))
		var bp *reviewer.BugPass
		var err error
		cands, bp, err = bugPass(ctx, in, filepath.Join(dir, "bugpass"), timeout)
		r.BugPass = bp
		addPass(r, bp)
		if err != nil {
			return err
		}
		switch {
		case bp.Status != event.RunSucceeded:
			passState = bp.Status
		case len(cands) == 0:
			passState = "none"
		default:
			passState = "candidates"
		}
	}
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.ID
	}
	schema, err := reviewer.Schema(in.Set, ids...)
	if err != nil {
		return err
	}
	var skillDirs []reviewer.SkillDir
	if in.Run.Skills != "" {
		for _, s := range in.Set.Skills {
			skillDirs = append(skillDirs, reviewer.SkillDir{Name: s.Name, Dir: filepath.Join(in.Run.Skills, s.Name)})
		}
	}
	prompt := reviewer.Prompt(reviewer.PromptInput{
		Repo: in.Repo, Number: in.PR.Number, Kind: in.Target.Kind, HeadSHA: in.PR.Head.SHA,
		MergeBase: in.Run.MergeBase, ReviewAt: in.Target.At, Context: in.Run.Context, Checkout: in.Run.Checkout,
		Skills: skillDirs, BugPass: passState,
	})
	instructions := filepath.Join(dir, "instructions.md")
	for name, content := range map[string][]byte{
		"instructions.md": []byte(reviewer.Instructions(in.Set, in.MinSeverity, len(cands) > 0)),
		"prompt.md":       []byte(prompt),
		"schema.json":     schema,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			return err
		}
	}
	diff, err := os.ReadFile(filepath.Join(in.Run.Context, "pr.diff"))
	if err != nil {
		return err
	}
	events, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer events.Close()

	tools, err := BuildTools(in.Set, cl)
	if err != nil {
		return err
	}
	policy, settings, err := writePolicy(in, tools, dir, true)
	if err != nil {
		return err
	}
	// The configured variables first, vidan's last: vidan's win.
	extra := maps.Clone(cl.Env)
	if extra == nil {
		extra = map[string]string{}
	}
	maps.Copy(extra, map[string]string{
		"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",
		"GIT_CONFIG_GLOBAL":                    "/dev/null",
		"GIT_CONFIG_NOSYSTEM":                  "1",
		"GIT_TERMINAL_PROMPT":                  "0",
		"TMPDIR":                               in.Run.Tmp,
		// The CLI's Bash runs in the user's shell, after a snapshot of its
		// configuration: an empty ZDOTDIR keeps the user's zsh files out.
		"SHELL":   "/bin/zsh",
		"ZDOTDIR": in.Run.Zdot,
		// What the skills' scripts read, instead of taking it as arguments.
		"VIDAN_CONTEXT":    in.Run.Context,
		"VIDAN_CHECKOUT":   in.Run.Checkout,
		"VIDAN_GIT_DIR":    in.Run.GitDir,
		"VIDAN_MERGE_BASE": in.Run.MergeBase,
		"VIDAN_REVIEW_AT":  in.Target.At.UTC().Format(time.RFC3339),
	})
	rules := []string{guard.Read, guard.Grep, guard.Glob}
	for _, sp := range policy.Scripts {
		rules = append(rules, "Bash(python3 "+sp.Path+":*)")
	}
	if len(tools.MCP) > 0 {
		rules = append(append(rules, guard.ToolSearch), tools.MCPNames()...)
	}
	args := []string{
		"-p", prompt,
		"--append-system-prompt-file", instructions,
		"--add-dir", in.Run.Checkout,
	}
	if in.Run.Skills != "" {
		args = append(args, "--add-dir", in.Run.Skills)
	}
	args = append(args,
		"--restricted",
		"--tools", strings.Join(tools.Builtins, ","),
		"--allowedTools", strings.Join(rules, " "),
		"--settings", settings,
	)
	if len(tools.MCP) == 0 {
		// It also keeps out the account's connectors, which then do not
		// even get offered.
		args = append(args, "--strict-mcp-config")
	}
	args = append(args,
		"--disable-slash-commands",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--output-format", "stream-json", "--verbose",
		"--json-schema", string(schema),
		"--no-session-persistence",
		"--max-budget-usd", strconv.FormatFloat(cl.MaxBudgetUSD, 'f', -1, 64),
		"--model", cl.Model,
	)
	if cl.Effort != "" {
		args = append(args, "--effort", cl.Effort)
	}
	left := time.Until(deadline)
	if left <= 0 {
		return withKind(event.ErrorTimeout, fmt.Errorf("the bug pass used all of review.claude.timeout %s", time.Duration(cl.Timeout)))
	}
	inv := claude.Invocation{
		Bin: cl.Bin, Dir: in.Run.Context, Env: claude.Env(cl.ConfigDir, extra), Args: args,
		Timeout:      left,
		Events:       events,
		CheckInit:    checkInit(in.CLIVersion, tools.Builtins),
		OnToolResult: func(tr claude.ToolResult) error { return audit(policy.Log, tr) },
	}
	if in.Progress != nil {
		inv.OnToolUse = progress(in.Progress, in.Run)
	}
	started := time.Now()
	init, res, runErr := claude.Run(ctx, inv)
	r.DurationMS += time.Since(started).Milliseconds()
	r.Model = init.Model
	r.Turns += res.NumTurns
	r.CostUSD += res.TotalCostUSD
	r.Effort = cl.Effort
	if init.Version != "" {
		r.CLIVersion = init.Version
	}
	u := res.Usage
	r.Tokens.Input += u.InputTokens
	r.Tokens.Output += u.OutputTokens
	r.Tokens.CacheRead += u.CacheReadInputTokens
	r.Tokens.CacheWrite += u.CacheCreationInputTokens
	if runErr != nil {
		return withKind(cliKind(runErr), runErr)
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return withKind(event.ErrorNoOutput, claude.ErrNoStructuredOutput)
	}
	var out reviewer.Output
	if err := json.Unmarshal(res.StructuredOutput, &out); err != nil {
		return withKind(event.ErrorSchema, fmt.Errorf("the structured output does not match the schema: %w", err))
	}
	r.Summary, r.Sections, r.NotChecked = out.Summary, out.Sections, out.NotChecked
	r.Findings, r.Rejected = reviewer.Check(out, in.Set, reviewer.DiffFiles(diff), in.MinSeverity)
	if r.BugPass != nil {
		r.BugPass.Dispositions = reviewer.Dispositions(cands, out.Dispositions)
		if r.BugPass.Status != event.RunSucceeded {
			r.NotChecked = append(r.NotChecked, fmt.Sprintf("The bug pass did not finish (%s), so no candidate bugs were verified.", r.BugPass.Status))
		}
	}
	return nil
}

// addPass adds the bug pass's time, turns, cost and tokens to the run's.
func addPass(r *reviewer.Report, bp *reviewer.BugPass) {
	r.DurationMS += bp.DurationMS
	r.Turns += bp.Turns
	r.CostUSD += bp.CostUSD
	r.Tokens.Input += bp.Tokens.Input
	r.Tokens.Output += bp.Tokens.Output
	r.Tokens.CacheRead += bp.Tokens.CacheRead
	r.Tokens.CacheWrite += bp.Tokens.CacheWrite
}

// writePolicy writes the run's guard policy, and the CLI settings that run
// the guard before every tool call, into dir; it returns the policy and the
// settings' path.
// withSkills adds the run's skills copy to the roots reads may reach.
func writePolicy(in ReviewInput, tools Tools, dir string, withSkills bool) (guard.Policy, string, error) {
	if in.Guard == "" || !plainPath.MatchString(in.Guard) {
		return guard.Policy{}, "", fmt.Errorf("the guard binary %q is not a plain path", in.Guard)
	}
	roots := []string{in.Run.Context, in.Run.Checkout}
	if withSkills && in.Run.Skills != "" {
		roots = append(roots, in.Run.Skills)
	}
	p := guard.Policy{
		Roots: roots, Tools: append(slices.Clone(tools.Builtins), guard.StructuredOutput),
		MCP: tools.MCP, Log: filepath.Join(dir, "guard.jsonl"),
	}
	for _, sf := range tools.Scripts {
		p.Scripts = append(p.Scripts, guard.Script{Path: filepath.Join(in.Run.Skills, sf.Skill, filepath.FromSlash(sf.Path)), SHA256: sf.SHA})
	}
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
			"type": "command", "command": in.Guard + " guard " + policyPath + " " + hex.EncodeToString(sum[:]), "timeout": 30,
		}},
	}}}}
	sb, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return guard.Policy{}, "", err
	}
	settingsPath := filepath.Join(dir, "settings.json")
	return p, settingsPath, os.WriteFile(settingsPath, sb, 0o600)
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

// checkInit refuses a session with tools beyond the run's, any MCP server
// of its own (the account's connectors never show here), any skill or slash
// command, another permission mode, or a CLI version other than the one
// checked before the run.
func checkInit(version string, builtins []string) func(claude.Init) error {
	allowed := append(slices.Clone(builtins), guard.StructuredOutput)
	return func(i claude.Init) error {
		var errs []error
		for _, t := range i.Tools {
			if !slices.Contains(allowed, t) {
				errs = append(errs, fmt.Errorf("tool %s", t))
			}
		}
		if len(i.MCPServers) > 0 {
			errs = append(errs, fmt.Errorf("%d MCP server(s)", len(i.MCPServers)))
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
			return fmt.Errorf("the session has more than a review may use: %w", errors.Join(errs...))
		}
		return nil
	}
}

// progress prints one line per tool call, with paths relative to the
// checkout or the context directory.
func progress(w io.Writer, run Run) func(claude.ToolUse) {
	rel := func(p string) string {
		for _, root := range []string{run.Checkout, run.Context, run.Skills} {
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

func save(dir, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o600)
}
