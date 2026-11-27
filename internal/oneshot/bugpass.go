package oneshot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/skillset"
)

// BugPassInput configures a run's bug pass.
type BugPassInput struct {
	Config config.BugPass
	// Rules are the skills whose text the pass reads as the repository's
	// rules; they need not be all the review's skills.
	Rules []skillset.Skill
}

// NewBugPassInput is the bug pass of a review of repo with set, or nil when
// the configuration has none. The pass reads the repository's bug_pass_skills
// that are in set (a narrowed set keeps fewer).
func NewBugPassInput(cfg config.Config, repo string, set skillset.Set) *BugPassInput {
	if cfg.Review.BugPass == nil {
		return nil
	}
	in := &BugPassInput{Config: *cfg.Review.BugPass}
	r, ok := cfg.GitHub.Repos[repo]
	if !ok || r.Review == nil {
		return in
	}
	for _, name := range r.Review.BugPassSkills {
		for _, s := range set.Skills {
			if s.Name == name {
				in.Rules = append(in.Rules, s)
			}
		}
	}
	return in
}

// bugPassTools are the only tools the pass gets.
var bugPassTools = []string{guard.Read, guard.Grep, guard.Glob}

// bugPass runs the bug pass of a run in dir: a session with Read, Grep and Glob
// only, behind the guard, that returns candidate bugs. It writes the accepted
// candidates to the run's context as bugpass.json and returns them with the
// pass's report. A pass that runs out of budget or time, or returns no or bad
// output, leaves no candidates and no error: the review runs without them. A
// pass that is stopped, refused at init, fails the audit or fails in the CLI
// (a usage limit included) returns the error, which fails the run.
func bugPass(ctx context.Context, in ReviewInput, dir string, timeout time.Duration) ([]reviewer.Candidate, *reviewer.BugPass, error) {
	cfg := in.BugPass.Config
	bp := &reviewer.BugPass{Effort: cfg.Effort, Candidates: []reviewer.Candidate{}, Dispositions: []reviewer.Disposition{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, bp, err
	}
	schema, err := reviewer.RecallSchema()
	if err != nil {
		return nil, bp, err
	}
	prompt := reviewer.RecallPrompt(reviewer.PromptInput{
		Repo: in.Repo, Number: in.PR.Number, Kind: in.Target.Kind, HeadSHA: in.PR.Head.SHA,
		MergeBase: in.Run.MergeBase, ReviewAt: in.Target.At, Context: in.Run.Context, Checkout: in.Run.Checkout,
	})
	instructions := filepath.Join(dir, "instructions.md")
	for name, content := range map[string][]byte{
		"instructions.md": []byte(reviewer.RecallInstructions(in.BugPass.Rules)),
		"prompt.md":       []byte(prompt),
		"schema.json":     schema,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			return nil, bp, err
		}
	}
	events, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, bp, err
	}
	defer events.Close()

	tools := Tools{Builtins: bugPassTools}
	policy, settings, err := writePolicy(in, tools, dir, false)
	if err != nil {
		return nil, bp, err
	}
	cl := in.Claude
	// No configured variables and no VIDAN_ ones: the pass runs no script.
	extra := map[string]string{
		"CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",
		"GIT_CONFIG_GLOBAL":                    "/dev/null",
		"GIT_CONFIG_NOSYSTEM":                  "1",
		"GIT_TERMINAL_PROMPT":                  "0",
		"TMPDIR":                               in.Run.Tmp,
		"SHELL":                                "/bin/zsh",
		"ZDOTDIR":                              in.Run.Zdot,
	}
	args := []string{
		"-p", prompt,
		"--append-system-prompt-file", instructions,
		"--add-dir", in.Run.Checkout,
		"--restricted",
		"--tools", strings.Join(tools.Builtins, ","),
		"--allowedTools", strings.Join(tools.Builtins, " "),
		"--settings", settings,
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--output-format", "stream-json", "--verbose",
		"--json-schema", string(schema),
		"--no-session-persistence",
		"--max-budget-usd", strconv.FormatFloat(cfg.MaxBudgetUSD, 'f', -1, 64),
		"--model", cl.Model,
	}
	if cfg.Effort != "" {
		args = append(args, "--effort", cfg.Effort)
	}
	inv := claude.Invocation{
		Bin: cl.Bin, Dir: in.Run.Context, Env: claude.Env(cl.ConfigDir, extra), Args: args,
		Timeout:      timeout,
		Events:       events,
		CheckInit:    checkInit(in.CLIVersion, tools.Builtins),
		OnToolResult: func(tr claude.ToolResult) error { return audit(policy.Log, tr) },
	}
	if in.Progress != nil {
		fmt.Fprintln(in.Progress, "bug pass")
		inv.OnToolUse = progress(in.Progress, in.Run)
	}
	started := time.Now()
	_, res, runErr := claude.Run(ctx, inv)
	bp.DurationMS = time.Since(started).Milliseconds()
	bp.Turns, bp.CostUSD = res.NumTurns, res.TotalCostUSD
	u := res.Usage
	bp.Tokens = event.Tokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens}
	if runErr != nil {
		kind := cliKind(runErr)
		bp.Status, bp.Error = kind, runErr.Error()
		if kind == event.ErrorBudget || kind == event.ErrorTimeout {
			return nil, bp, nil
		}
		return nil, bp, withKind(kind, fmt.Errorf("the bug pass: %w", runErr))
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		bp.Status, bp.Error = event.ErrorNoOutput, claude.ErrNoStructuredOutput.Error()
		return nil, bp, nil
	}
	cands, err := reviewer.ParseCandidates(res.StructuredOutput, in.Run.Checkout)
	if err != nil {
		bp.Status, bp.Error = event.ErrorSchema, err.Error()
		return nil, bp, nil
	}
	bp.Status, bp.Candidates = event.RunSucceeded, cands
	if len(cands) > 0 {
		b, err := json.MarshalIndent(cands, "", "  ")
		if err != nil {
			return nil, bp, err
		}
		if err := os.WriteFile(filepath.Join(in.Run.Context, "bugpass.json"), append(b, '\n'), 0o600); err != nil {
			return nil, bp, err
		}
	}
	return cands, bp, nil
}
