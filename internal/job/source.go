package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
	"github.com/stuparm/vidan/internal/source"
)

// keepPolls is how many poll directories of a session source are kept: the
// newest, to see what the last polls did.
const keepPolls = 30

const sourcePrompt = `Your tools are not loaded yet: connector tools load a few seconds after you start, and you load them with ToolSearch. First:

1. Run ` + "`python3 %[1]s`" + ` (it waits 5 seconds).
2. Call ToolSearch with the query ` + "`select:%[2]s`" + `.
3. If ToolSearch did not return them, go back to step 1, at most %[3]d times in all.

Then find the source's items with those tools, exactly as your skills say, with these settings:
%[4]s
Answer with every item you found, in the structured output, with complete true. Copy each text, link and number exactly as a tool returned it; never make up an item, a link or a time. If the tools never loaded, or a call of them failed, answer complete false with no items: never answer an empty set you did not find.
`

const sourceInstructions = `You read a source: you find its current items with the tools you are given and answer them as structured output. You never write, post, react or change anything anywhere.

`

// sourceSchema is the source protocol's answer, as a session gives it.
var sourceSchema = []byte(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["complete", "items"],
  "properties": {
    "complete": {"type": "boolean", "description": "true: the items are the whole current set"},
    "items": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["key", "occurred_at"],
        "properties": {
          "key": {"type": "string"},
          "version": {"type": "string"},
          "group": {"type": "string"},
          "title": {"type": "string"},
          "url": {"type": "string"},
          "occurred_at": {"type": "string", "description": "RFC 3339, such as 2026-12-14T09:30:00+01:00"},
          "ended_at": {"type": "string", "description": "RFC 3339: when the item ended, if it did"},
          "skip": {"type": "string", "description": "why vidan leaves the item alone, if it should"},
          "held_by": {"type": "string", "description": "who the item is with, if anyone"},
          "labels": {"type": "object", "additionalProperties": {"type": "string"}},
          "tags": {"type": "array", "items": {"type": "string"}},
          "brief": {"type": "string"},
          "data": {"type": "object"}
        }
      }
    }
  }
}`)

// SourceAsker answers the polls of a session source (config.SourceSession):
// each poll is a guarded session that may only read, with the source's
// tools, as its skills say, and that answers the source protocol's answer.
//
// The model's word is not taken for what it did. A poll counts only if the
// session's guard log and its tool results show at least MinCalls allowed
// calls of the source's tools that came back without an error; otherwise it
// fails, so that a session that never reached its tools cannot answer
// "nothing", which would make the items gone. And an item with a link that
// none of those results holds is dropped: a link the model made up asks for
// nothing.
type SourceAsker struct {
	Env       Env
	StateDir  string
	Name      string // the source's
	SkillsDir string
}

// Ask is a source.Runner's Ask.
func (a *SourceAsker) Ask(ctx context.Context, src config.Source, req source.Request) (source.Answer, string, error) {
	ss := src.Session
	if ss == nil {
		return source.Answer{}, "", fmt.Errorf("source %s is not a session source", a.Name)
	}
	lib, err := skillset.Load(a.SkillsDir)
	if err != nil {
		return source.Answer{}, "", err
	}
	set, err := lib.Set(ss.Skills)
	if err != nil {
		return source.Answer{}, "", err
	}
	d, err := a.pollDir(req.Now)
	if err != nil {
		return source.Answer{}, "", err
	}
	defer d.lock.Release()
	if err := copySkills(d, set); err != nil {
		return source.Answer{}, "", err
	}
	st := ss.Stage
	st.Timeout = src.Timeout
	tools, err := buildStageTools(d, set, st, []string{d.Context}, true)
	if err != nil {
		return source.Answer{}, "", err
	}

	settings := fmt.Sprintf("- NOW: %s (the machine's local time)\n", req.Now.Local().Format(time.RFC3339))
	for _, k := range slices.Sorted(maps.Keys(ss.Vars)) {
		settings += fmt.Sprintf("- %s: %s\n", k, ss.Vars[k])
	}
	dir := filepath.Join(d.Path, "poll")
	spec := session.Spec{
		Bin: a.Env.Claude.Bin, ConfigDir: a.Env.Claude.ConfigDir, Model: st.Model, Effort: st.Effort, MaxBudgetUSD: st.MaxBudgetUSD,
		Timeout: time.Duration(st.Timeout), CLIVersion: a.Env.CLIVersion, Guard: a.Env.Guard,
		Dir: dir, Cwd: d.Context, Tmp: d.Tmp, Zdot: d.Zdot,
		Prompt:       fmt.Sprintf(sourcePrompt, tools.wait, strings.Join(st.Tools, ","), waitCalls, settings),
		Instructions: sourceInstructions + set.Text, Schema: sourceSchema,
		AddDirs: []string{filepath.Join(d.Path, "skills")}, Policy: tools.policy, Env: st.Env,
	}
	res, runErr := session.Run(ctx, spec)
	answer, err := checkSourceSession(dir, res, runErr, ss)
	_, saveErr := saveResult(dir, struct {
		Status  string  `json:"status"`
		Error   string  `json:"error,omitempty"`
		Items   int     `json:"items"`
		CostUSD float64 `json:"cost_usd"`
	}{statusOf(err), errText(err), len(answer.Items), res.TotalCostUSD})
	if err != nil {
		return source.Answer{}, "", err
	}
	return answer, "", saveErr
}

// checkSourceSession checks a poll's session: it ran, it made enough calls
// of its tools that came back, and its answer parses; then it drops the
// items with a link no result holds.
func checkSourceSession(dir string, res session.Result, runErr error, ss *config.SourceSession) (source.Answer, error) {
	if runErr != nil {
		return source.Answer{}, runErr
	}
	results, err := sourceResults(dir, ss.Tools)
	if err != nil {
		return source.Answer{}, err
	}
	if need := max(ss.MinCalls, 1); len(results) < need {
		return source.Answer{}, fmt.Errorf("the session made %d call(s) of its tools that came back; a poll needs %d", len(results), need)
	}
	if len(res.StructuredOutput) == 0 || string(res.StructuredOutput) == "null" {
		return source.Answer{}, session.WithKind(event.ErrorNoOutput, errNoAnswer)
	}
	var done struct {
		Complete *bool `json:"complete"`
	}
	if json.Unmarshal(res.StructuredOutput, &done) == nil && done.Complete != nil && !*done.Complete {
		return source.Answer{}, errors.New("the session did not finish: it answered complete false (its tools did not load or a call failed)")
	}
	answer, err := source.Parse(res.StructuredOutput)
	if err != nil {
		return source.Answer{}, err
	}
	seen := seenLinks(results)
	kept := answer.Items[:0]
	for _, it := range answer.Items {
		if l := unseenLink(it, seen); l != "" {
			answer.Problems = append(answer.Problems, source.Problem{Key: it.Key, Field: "url", Action: source.Dropped,
				Reason: "the link " + l + " is in no result of the session's tools"})
			if answer.Unreadable == nil {
				answer.Unreadable = map[string]bool{}
			}
			answer.Unreadable[it.Key] = true
			continue
		}
		kept = append(kept, it)
	}
	answer.Items = kept
	return answer, nil
}

var errNoAnswer = errors.New("the session gave no answer")

// sourceResults returns the text of every allowed call of tools that came
// back without an error: the guard allowed it, and the session's events hold
// its result.
func sourceResults(dir string, tools []string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "guard.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		var r guard.Record
		if json.Unmarshal([]byte(line), &r) == nil && r.Allow && slices.Contains(tools, r.ToolName) {
			allowed[r.ToolUseID] = true
		}
	}
	var out []string
	for _, tool := range tools {
		results, err := toolResults(filepath.Join(dir, "events.jsonl"), tool)
		if err != nil {
			return nil, err
		}
		for _, id := range slices.Sorted(maps.Keys(results)) {
			if allowed[id] {
				out = append(out, results[id])
			}
		}
	}
	return out, nil
}

// httpsLink is a link as the check of a session source's answer reads it:
// it ends at a space, at markup, at a backslash (a JSON escape such as \n)
// and at an ellipsis (a field cut short).
var httpsLink = regexp.MustCompile(`https://[^\s<>|"'()\[\]{}\x60\\…]+`)

// linkAt returns the link of the match m in t, without the punctuation
// that ends a sentence.
func linkAt(t string, m []int) string { return strings.TrimRight(t[m[0]:m[1]], ".,;:!?*_") }

// seenLinks returns the links the results hold: in the strings of one that
// is JSON (its raw text holds them escaped, and an escape would end one
// early), else in its text.
func seenLinks(results []string) map[string]bool {
	seen := map[string]bool{}
	for _, r := range results {
		texts := source.Strings([]byte(r))
		if texts == nil {
			texts = []string{r}
		}
		for _, t := range texts {
			for _, m := range httpsLink.FindAllStringIndex(t, -1) {
				seen[linkAt(t, m)] = true
			}
		}
	}
	return seen
}

// unseenLink returns the first link of the item that seen does not hold, or
// "". Its url and the strings of its data hold links exactly as the results
// do. Its title and brief may end in a link cut short (the source cut the
// field, or vidan did), which only has to begin a link the results hold.
func unseenLink(it source.Item, seen map[string]bool) string {
	for _, t := range append([]string{it.URL}, source.Strings(it.Data)...) {
		for _, m := range httpsLink.FindAllStringIndex(t, -1) {
			if l := linkAt(t, m); !seen[l] {
				return l
			}
		}
	}
	for _, t := range []string{it.Title, it.Brief} {
		ms := httpsLink.FindAllStringIndex(t, -1)
		for i, m := range ms {
			l := linkAt(t, m)
			if seen[l] {
				continue
			}
			cut := i == len(ms)-1 && strings.Trim(t[m[1]:], " …") == ""
			if cut && slices.ContainsFunc(slices.Collect(maps.Keys(seen)), func(s string) bool { return strings.HasPrefix(s, l) }) {
				continue
			}
			return l
		}
	}
	return ""
}

// pollDir makes a poll's directory under StateDir/sources/<name>/, with its
// lock held, and removes all but the newest keepPolls of the source's
// others that no poll holds.
func (a *SourceAsker) pollDir(now time.Time) (*Dir, error) {
	root := filepath.Join(a.StateDir, "sources", a.Name)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if !session.PlainPath.MatchString(root) {
		return nil, fmt.Errorf("the state directory %s has a character other than letters, digits and _@%%+=:,./-, which a session's tool rules cannot hold", root)
	}
	prune(root, keepPolls-1)
	name, path, lock, err := session.NewDir(root, now.UTC().Format("20060102T150405Z"))
	if err != nil {
		return nil, err
	}
	d := &Dir{ID: name, Path: path, Context: filepath.Join(path, "context"), Tmp: filepath.Join(path, "tmp"),
		Zdot: filepath.Join(path, "zdot"), lock: lock}
	for _, dir := range []string{d.Context, d.Tmp, d.Zdot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			lock.Release()
			return nil, err
		}
	}
	return d, nil
}

// prune removes the poll directories of root but the newest keep (their
// names sort by time); one whose lock is held is left.
func prune(root string, keep int) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	slices.Sort(dirs)
	for _, name := range dirs[:max(len(dirs)-keep, 0)] {
		path := filepath.Join(root, name)
		lock, err := session.TakeLock(path)
		if err != nil {
			continue
		}
		_ = os.RemoveAll(path)
		lock.Release()
	}
}

func statusOf(err error) string {
	if err != nil {
		return "failed"
	}
	return "succeeded"
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
