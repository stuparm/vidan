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
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/session"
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
	if kind, ok := session.KindOf(err); ok {
		return event.RunFailed, kind
	}
	return event.RunFailed, event.ErrorVidan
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
	diff, err := os.ReadFile(filepath.Join(in.Run.Context, "pr.diff"))
	if err != nil {
		return err
	}
	tools, err := BuildTools(in.Set, cl)
	if err != nil {
		return err
	}
	left := time.Until(deadline)
	if left <= 0 {
		return session.WithKind(event.ErrorTimeout, fmt.Errorf("the bug pass used all of review.claude.timeout %s", time.Duration(cl.Timeout)))
	}
	addDirs := []string{in.Run.Checkout}
	if in.Run.Skills != "" {
		addDirs = append(addDirs, in.Run.Skills)
	}
	spec := session.Spec{
		Bin: cl.Bin, ConfigDir: cl.ConfigDir, Model: cl.Model, Effort: cl.Effort, MaxBudgetUSD: cl.MaxBudgetUSD, Timeout: left,
		CLIVersion: in.CLIVersion, Guard: in.Guard,
		Dir: dir, Cwd: in.Run.Context, Tmp: in.Run.Tmp, Zdot: in.Run.Zdot,
		Prompt: prompt, Instructions: reviewer.Instructions(in.Set, in.MinSeverity, len(cands) > 0), Schema: schema,
		AddDirs: addDirs, Policy: policy(in.Run, tools, true), Env: cl.Env,
		// What the skills' scripts read, instead of taking it as arguments.
		Vars: map[string]string{
			"VIDAN_CONTEXT":    in.Run.Context,
			"VIDAN_CHECKOUT":   in.Run.Checkout,
			"VIDAN_GIT_DIR":    in.Run.GitDir,
			"VIDAN_MERGE_BASE": in.Run.MergeBase,
			"VIDAN_REVIEW_AT":  in.Target.At.UTC().Format(time.RFC3339),
		},
	}
	if in.Progress != nil {
		spec.Progress = session.Progress(in.Progress, in.Run.Checkout, in.Run.Context, in.Run.Skills)
	}
	res, runErr := session.Run(ctx, spec)
	r.DurationMS += res.DurationMS
	r.Model = res.Init.Model
	r.Turns += res.NumTurns
	r.CostUSD += res.TotalCostUSD
	r.Effort = cl.Effort
	if res.Init.Version != "" {
		r.CLIVersion = res.Init.Version
	}
	u := res.Usage
	r.Tokens.Input += u.InputTokens
	r.Tokens.Output += u.OutputTokens
	r.Tokens.CacheRead += u.CacheReadInputTokens
	r.Tokens.CacheWrite += u.CacheCreationInputTokens
	if runErr != nil {
		return runErr
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return session.WithKind(event.ErrorNoOutput, claude.ErrNoStructuredOutput)
	}
	var out reviewer.Output
	if err := json.Unmarshal(res.StructuredOutput, &out); err != nil {
		return session.WithKind(event.ErrorSchema, fmt.Errorf("the structured output does not match the schema: %w", err))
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

// policy is the guard policy of a session of the run with tools: reads
// within the run's context and checkout, and with withSkills its skills
// copy, whose scripts Bash may run.
func policy(run Run, tools Tools, withSkills bool) guard.Policy {
	roots := []string{run.Context, run.Checkout}
	if withSkills && run.Skills != "" {
		roots = append(roots, run.Skills)
	}
	p := guard.Policy{Roots: roots, Tools: append(slices.Clone(tools.Builtins), guard.StructuredOutput), MCP: tools.MCP}
	for _, sf := range tools.Scripts {
		p.Scripts = append(p.Scripts, guard.Script{Path: filepath.Join(run.Skills, sf.Skill, filepath.FromSlash(sf.Path)), SHA256: sf.SHA})
	}
	return p
}

func save(dir, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o600)
}
