package job

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

const claimPrompt = `Connector tools load a few seconds after you start. First run ` + "`python3 %[1]s`" + ` once (it waits 5 seconds). Then load ` + "`%[2]s`" + ` with ToolSearch (query ` + "`select:%[2]s`" + `); if it is not there, run the wait script again and retry, at most %[3]d times in total.

Then call ` + "`%[2]s`" + ` once with exactly these arguments and no others: %[4]s. If the call is refused, read the reason, fix what it names and try again. Then stop, and say in one line what the tool returned.
`

// Claim runs the pipeline's claim session for the item to.Key: one call of
// its write tool, every argument pinned ({key} bound to the item). It
// succeeded when the guard's log holds exactly one allowed write and its
// result came; anything else is a failed stage, with nothing else written.
func Claim(ctx context.Context, env Env, d *Dir, p config.Pipeline, set skillset.Set, to Target) (Stage, error) {
	c := p.Claim
	stage := Stage{Name: event.StageClaim, Dir: filepath.Join(d.Path, event.StageClaim)}
	if err := copySkills(d, set); err != nil {
		return stage, err
	}
	st := c.Stage
	st.ToolArgs = maps.Clone(c.ToolArgs)
	bound, err := c.ToolArgs[c.WriteTool].Bind(map[string]string{"key": to.Key})
	if err != nil {
		return stage, err
	}
	st.ToolArgs[c.WriteTool] = bound
	var pinned []string
	for _, k := range slices.Sorted(maps.Keys(bound)) {
		pinned = append(pinned, fmt.Sprintf("%s `%s`", k, *bound[k].Value))
	}
	tools, err := buildStageTools(d, set, st, []string{d.Context}, false)
	if err != nil {
		return stage, err
	}
	tools.policy.WriteTool, tools.policy.Forbidden = c.WriteTool, p.Forbidden
	spec := session.Spec{
		Bin: env.Claude.Bin, ConfigDir: env.Claude.ConfigDir, Model: st.Model, Effort: st.Effort, MaxBudgetUSD: st.MaxBudgetUSD,
		Timeout: time.Duration(st.Timeout), CLIVersion: env.CLIVersion, Guard: env.Guard,
		Dir: stage.Dir, Cwd: d.Context, Tmp: d.Tmp, Zdot: d.Zdot,
		Prompt:       fmt.Sprintf(claimPrompt, tools.wait, c.WriteTool, waitCalls, strings.Join(pinned, ", ")),
		Instructions: "You make one call that is given to you, exactly as it is. You write nothing else anywhere.\n\n" + set.Text,
		Policy:       tools.policy, Env: st.Env,
	}
	if env.Progress != nil {
		spec.Progress = session.Progress(env.Progress, d.Context)
	}
	res, runErr := session.Run(ctx, spec)
	stage.Session = res
	writes, err := allowedWrites(filepath.Join(stage.Dir, "guard.jsonl"))
	if err != nil {
		return stage, err
	}
	results, err := toolResults(filepath.Join(stage.Dir, "events.jsonl"), c.WriteTool)
	if err != nil {
		return stage, err
	}
	switch _, came := results[firstOf(writes)]; {
	case len(writes) == 1 && came:
		stage.setOutcome(nil)
	case runErr != nil:
		stage.setOutcome(runErr)
	case len(writes) == 0:
		stage.setOutcome(fmt.Errorf("the claim made no allowed write"))
	default:
		stage.setOutcome(fmt.Errorf("the claim's write is not known to have been made (%d allowed)", len(writes)))
	}
	if stage.ResultSHA, err = saveResult(stage.Dir, struct {
		Status        string `json:"status"`
		Error         string `json:"error,omitempty"`
		AllowedWrites int    `json:"allowed_writes"`
	}{stage.Status, stage.Error, len(writes)}); err != nil {
		return stage, err
	}
	return stage, nil
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}
