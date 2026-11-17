package oneshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/skillset"
)

// readOnlyTools are the only tools the reviewer gets for now.
var readOnlyTools = []string{"Read", "Grep", "Glob"}

// ReviewInput is what Review needs.
type ReviewInput struct {
	Run        Run
	Repo       string
	PR         github.PullRequest
	Target     Target
	Set        skillset.Set
	Claude     config.Claude
	CLIVersion string // checked before the run
	// StartedAt is the run's start, to the second; now when zero.
	StartedAt time.Time
	// Progress receives one line per tool call; nil for none.
	Progress io.Writer
}

// CheckSkills refuses skills the reviewer cannot use yet: those that run
// scripts, since it gets no tools for them.
func CheckSkills(set skillset.Set) error {
	var names []string
	for _, s := range set.Skills {
		if len(s.Files) > 0 {
			names = append(names, s.Name)
		}
	}
	if len(names) > 0 {
		return fmt.Errorf("%s run(s) scripts, and the reviewer gets no tools for them yet: leave them out (vidan review --skills, or the repository's skills in the configuration)", strings.Join(names, ", "))
	}
	return nil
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
		SetHash: in.Set.Hash, CLIVersion: in.CLIVersion, StartedAt: started.UTC().Truncate(time.Second),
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
	}
	return event.ErrorCLI
}

// review fills r with what the session did and returned.
func review(ctx context.Context, in ReviewInput, dir string, r *reviewer.Report) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	schema, err := reviewer.Schema(in.Set)
	if err != nil {
		return err
	}
	prompt := reviewer.Prompt(reviewer.PromptInput{
		Repo: in.Repo, Number: in.PR.Number, Kind: in.Target.Kind, HeadSHA: in.PR.Head.SHA,
		MergeBase: in.Run.MergeBase, ReviewAt: in.Target.At, Context: in.Run.Context, Checkout: in.Run.Checkout,
	})
	instructions := filepath.Join(dir, "instructions.md")
	for name, content := range map[string][]byte{
		"instructions.md": []byte(reviewer.Instructions(in.Set)),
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

	extra := map[string]string{
		"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",
		"GIT_CONFIG_GLOBAL":                    "/dev/null",
		"GIT_CONFIG_NOSYSTEM":                  "1",
		"GIT_TERMINAL_PROMPT":                  "0",
		"TMPDIR":                               in.Run.Tmp,
	}
	for k, v := range in.Claude.Env {
		extra[k] = v
	}
	cl := in.Claude
	inv := claude.Invocation{
		Bin: cl.Bin, Dir: in.Run.Context, Env: claude.Env(cl.ConfigDir, extra),
		Args: []string{
			"-p", prompt,
			"--append-system-prompt-file", instructions,
			"--add-dir", in.Run.Checkout,
			"--restricted",
			"--tools", strings.Join(readOnlyTools, ","),
			"--allowedTools", strings.Join(readOnlyTools, " "),
			"--strict-mcp-config", "--disable-slash-commands",
			"--permission-mode", "dontAsk", "--permission-prompts", "none",
			"--output-format", "stream-json", "--verbose",
			"--json-schema", string(schema),
			"--no-session-persistence",
			"--max-budget-usd", strconv.FormatFloat(cl.MaxBudgetUSD, 'f', -1, 64),
			"--model", cl.Model,
		},
		Timeout:   time.Duration(cl.Timeout),
		Events:    events,
		CheckInit: checkInit(in.CLIVersion),
	}
	if in.Progress != nil {
		inv.OnToolUse = progress(in.Progress, in.Run)
	}
	started := time.Now()
	init, res, runErr := claude.Run(ctx, inv)
	r.DurationMS = time.Since(started).Milliseconds()
	r.Model, r.Turns, r.CostUSD = init.Model, res.NumTurns, res.TotalCostUSD
	if init.Version != "" {
		r.CLIVersion = init.Version
	}
	u := res.Usage
	r.Tokens = event.Tokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens}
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
	r.Findings, r.Rejected = reviewer.Check(out, in.Set, reviewer.DiffFiles(diff))
	return nil
}

// checkInit refuses a session with tools beyond the read-only ones, any MCP
// server, any skill or slash command, another permission mode, or a CLI
// version other than the one checked before the run.
func checkInit(version string) func(claude.Init) error {
	allowed := append(append([]string{}, readOnlyTools...), "StructuredOutput")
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
		for _, root := range []string{run.Checkout, run.Context} {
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
		case "StructuredOutput":
			line = "answer"
		default:
			line = strings.ToLower(tu.Name)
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
