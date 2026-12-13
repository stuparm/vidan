package job

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// findSchema is the find session's answer: the message's reference, empty
// when it is not there.
const findSchema = `{"type":"object","properties":{"ref":{"type":"string","maxLength":64}},"required":["ref"],"additionalProperties":false}`

// findFrame is the find session's role; the skills say where and how to look.
const findFrame = "You find one chat message and return its reference. You write nothing anywhere.\n"

// Find runs the delivery's find session for a note in thread mode: it looks
// for the items' own message with its read tools and returns the message's
// reference when a result of the link's read tool in this session holds it
// (the model did not make it up); empty when it found none. A failed session
// is a Stage with its error and an empty reference; the error is vidan's own
// (the session could not be set up).
func Find(ctx context.Context, env Env, d *Dir, j Job, set skillset.Set, now time.Time) (Stage, string, error) {
	dl := j.Pipeline.Delivery
	stage := Stage{Name: event.StageFind, Dir: filepath.Join(d.Path, event.StageFind)}
	if dl.Find == nil || dl.Link == nil {
		return stage, "", fmt.Errorf("pipeline %s: delivery.find and delivery.link are needed to find the item's message", j.Pipeline.Name)
	}
	st := *dl.Find
	if err := writeJSON(filepath.Join(d.Context, "items.json"), j.Items); err != nil {
		return stage, "", err
	}
	if err := writeJSON(filepath.Join(d.Context, "job.json"), map[string]any{
		"job": j.ID, "pipeline": j.Pipeline.Name, "group": j.Group, "now": now.UTC().Format(time.RFC3339),
	}); err != nil {
		return stage, "", err
	}
	if err := copySkills(d, set); err != nil {
		return stage, "", err
	}
	tools, err := buildStageTools(d, set, st, []string{d.Context}, true)
	if err != nil {
		return stage, "", err
	}
	var p strings.Builder
	fmt.Fprintf(&p, "Find the chat message of the group %q, as your skills say.\n\n", j.Group)
	fmt.Fprintf(&p, "- The items, with their labels and times: %s\n", filepath.Join(d.Context, "items.json"))
	fmt.Fprintf(&p, "- The job: %s (the time now)\n", filepath.Join(d.Context, "job.json"))
	for _, s := range set.Skills {
		fmt.Fprintf(&p, "- The skill %s's files: %s\n", s.Name, filepath.Join(d.Path, "skills", s.Name))
	}
	if tools.wait != "" {
		fmt.Fprintf(&p, "\nConnector tools load a few seconds after you start. Before your first connector call, run `python3 %s` once (it waits 5 seconds), then load the tool with ToolSearch; if it is not there yet, wait and search again. The same script is how you wait before looking again.\n", tools.wait)
	}
	p.WriteString("\nAnswer with the message's reference (`ref`) exactly as the read tool returned it, or an empty `ref` if it is not there.\n")
	addDirs := []string{}
	if len(set.Skills) > 0 {
		addDirs = append(addDirs, filepath.Join(d.Path, "skills"))
	}
	spec := session.Spec{
		Bin: env.Claude.Bin, ConfigDir: env.Claude.ConfigDir, Model: st.Model, Effort: st.Effort, MaxBudgetUSD: st.MaxBudgetUSD,
		Timeout: time.Duration(st.Timeout), CLIVersion: env.CLIVersion, Guard: env.Guard,
		Dir: stage.Dir, Cwd: d.Context, Tmp: d.Tmp, Zdot: d.Zdot,
		Prompt: p.String(), Instructions: findFrame + "\n" + set.Text, Schema: []byte(findSchema),
		AddDirs: addDirs, Policy: tools.policy, Env: st.Env, Vars: map[string]string{"VIDAN_CONTEXT": d.Context},
	}
	if env.Progress != nil {
		spec.Progress = session.Progress(env.Progress, d.Context, filepath.Join(d.Path, "skills"))
	}
	res, runErr := session.Run(ctx, spec)
	stage.Session = res
	ref, err := parseFind(res.Result, runErr)
	stage.setOutcome(err)
	found := ""
	if err == nil && refRE.MatchString(ref) {
		ok, ierr := inResults(filepath.Join(stage.Dir, "events.jsonl"), dl.Link.Tool, ref)
		if ierr != nil {
			return stage, "", ierr
		}
		if ok {
			found = ref
		}
	}
	result := struct {
		Status    string `json:"status"`
		ErrorKind string `json:"error_kind,omitempty"`
		Error     string `json:"error,omitempty"`
		Ref       string `json:"ref"`
		Found     string `json:"found"` // the reference, when the read tool's results hold it
	}{stage.Status, stage.ErrorKind, stage.Error, ref, found}
	if stage.ResultSHA, err = saveResult(stage.Dir, result); err != nil {
		return stage, "", err
	}
	return stage, found, nil
}

// parseFind reads the find session's answer.
func parseFind(res claude.Result, runErr error) (string, error) {
	if runErr != nil {
		return "", runErr
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return "", session.WithKind(event.ErrorNoOutput, claude.ErrNoStructuredOutput)
	}
	var out struct {
		Ref *string `json:"ref"`
	}
	if err := json.Unmarshal(res.StructuredOutput, &out); err != nil || out.Ref == nil {
		return "", session.WithKind(event.ErrorSchema, fmt.Errorf("the structured output does not match the schema: %v", err))
	}
	return strings.TrimSpace(*out.Ref), nil
}
