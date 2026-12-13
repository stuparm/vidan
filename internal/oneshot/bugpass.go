package oneshot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/session"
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
	cl := in.Claude
	spec := session.Spec{
		Bin: cl.Bin, ConfigDir: cl.ConfigDir, Model: cl.Model, Effort: cfg.Effort, MaxBudgetUSD: cfg.MaxBudgetUSD, Timeout: timeout,
		CLIVersion: in.CLIVersion, Guard: in.Guard,
		Dir: dir, Cwd: in.Run.Context, Tmp: in.Run.Tmp, Zdot: in.Run.Zdot,
		Prompt: prompt, Instructions: reviewer.RecallInstructions(in.BugPass.Rules), Schema: schema,
		// No configured variables and no VIDAN_ ones: the pass runs no script.
		AddDirs: []string{in.Run.Checkout}, Policy: policy(in.Run, Tools{Builtins: bugPassTools}, false),
	}
	if in.Progress != nil {
		fmt.Fprintln(in.Progress, "bug pass")
		spec.Progress = session.Progress(in.Progress, in.Run.Checkout, in.Run.Context, in.Run.Skills)
	}
	res, runErr := session.Run(ctx, spec)
	bp.DurationMS = res.DurationMS
	bp.Turns, bp.CostUSD = res.NumTurns, res.TotalCostUSD
	u := res.Usage
	bp.Tokens = event.Tokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens}
	if runErr != nil {
		kind, _ := session.KindOf(runErr)
		bp.Status, bp.Error = kind, runErr.Error()
		if kind == event.ErrorBudget || kind == event.ErrorTimeout {
			return nil, bp, nil
		}
		return nil, bp, session.WithKind(kind, fmt.Errorf("the bug pass: %w", runErr))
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
