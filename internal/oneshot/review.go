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
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/reviewer"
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
	// Progress receives one line per tool call; nil for none.
	Progress io.Writer
}

// Review runs the reviewer on a prepared run, read-only, and returns the
// report. Everything it was given and returned is saved under the run's
// review/ directory: instructions.md, prompt.md, schema.json, events.jsonl,
// result.json.
func Review(ctx context.Context, in ReviewInput) (reviewer.Report, error) {
	for _, s := range in.Set.Skills {
		if len(s.Files) > 0 {
			return reviewer.Report{}, fmt.Errorf("skill %s runs scripts, and the reviewer gets no tools for them yet: leave it out with --skills", s.Name)
		}
	}
	dir := filepath.Join(in.Run.Dir, "review")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return reviewer.Report{}, err
	}
	schema, err := reviewer.Schema(in.Set)
	if err != nil {
		return reviewer.Report{}, err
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
			return reviewer.Report{}, err
		}
	}
	events, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return reviewer.Report{}, err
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
	elapsed := time.Since(started).Round(time.Second)

	report := reviewer.Report{
		RunID: in.Run.ID, Repo: in.Repo, Number: in.PR.Number, Title: in.PR.Title, URL: in.PR.HTMLURL,
		Kind: in.Target.Kind, HeadSHA: in.PR.Head.SHA, MergeBase: in.Run.MergeBase, ReviewAt: in.Target.At.UTC(),
		SetHash: in.Set.Hash, Model: init.Model, CLIVersion: init.Version,
		Turns: res.NumTurns, Duration: elapsed.String(), CostUSD: res.TotalCostUSD,
	}
	for _, s := range in.Set.Skills {
		report.Skills = append(report.Skills, s.Name)
	}
	if runErr != nil {
		_ = save(dir, "result.json", report)
		return report, runErr
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		_ = save(dir, "result.json", report)
		return report, claude.ErrNoStructuredOutput
	}
	var out reviewer.Output
	if err := json.Unmarshal(res.StructuredOutput, &out); err != nil {
		_ = save(dir, "result.json", report)
		return report, fmt.Errorf("the structured output does not match the schema: %w", err)
	}
	diff, err := os.ReadFile(filepath.Join(in.Run.Context, "pr.diff"))
	if err != nil {
		return report, err
	}
	report.Summary, report.Sections, report.NotChecked = out.Summary, out.Sections, out.NotChecked
	report.Findings, report.Rejected = reviewer.Check(out, in.Set, reviewer.DiffFiles(diff))
	if report.Findings == nil {
		report.Findings = []reviewer.Finding{}
	}
	return report, save(dir, "result.json", report)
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
