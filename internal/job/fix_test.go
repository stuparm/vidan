package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// fixCLI is a fake CLI for a job's fix sessions, told apart by their
// directory: the fix and the rework run their shell step in the worktree
// (their working directory) and answer; the review answers.
func fixCLI(t *testing.T, fixStep, fixAnswer, reviewAnswer, reworkStep, reworkAnswer string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	init := func(tools string) string {
		return `{"type":"system","subtype":"init","tools":[` + tools + `],"mcp_servers":[],"permissionMode":"dontAsk","model":"big-1","claude_code_version":"9.9.9"}`
	}
	write, read := init(`"Read","Grep","Glob","Edit","Write","Bash","StructuredOutput"`), init(`"Read","Grep","Glob","StructuredOutput"`)
	result := func(answer string) string {
		return `{"type":"result","subtype":"success","num_turns":5,"total_cost_usd":0.5,"structured_output":` + answer + `}`
	}
	script := "#!/bin/sh\nfor a; do case \"$prev\" in --settings) dir=$(dirname \"$a\");; esac; prev=$a; done\n" +
		"case \"$dir\" in\n" +
		"*/fix) echo '" + write + "'; " + fixStep + "\necho '" + result(fixAnswer) + "' ;;\n" +
		"*/review) echo '" + read + "'; echo '" + result(reviewAnswer) + "' ;;\n" +
		"*/rework) echo '" + write + "'; " + reworkStep + "\necho '" + result(reworkAnswer) + "' ;;\n" +
		"esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// wrote is the shell step that writes a new file in the worktree and logs
// it as the guard would for an allowed Write.
func wrote(p, content string) string {
	return "mkdir -p \"$(dirname \"$PWD/" + p + "\")\"; printf '" + content + "' > \"$PWD/" + p + "\"; " +
		"printf '{\"tool_use_id\":\"w1\",\"tool_name\":\"Write\",\"allow\":true,\"path\":\"%s\"}\\n' \"$(pwd -P)/" + p + "\" >> \"$dir/guard.jsonl\";"
}

func fixAnswer(decision, typ, subject string) string {
	b, _ := json.Marshal(FixAnswer{Decision: decision, SkipReason: "nothing to fix: the rule is right", FixType: typ, Confidence: "high",
		Plan: "raise the window", CommitSubject: subject, CommitBody: "Why: the window is too short.", PRTitle: "fix: raise the window", PRBody: "Body."})
	return string(b)
}

const (
	reviewOK     = `{"verdict":"ok","findings":""}`
	reviewRework = `{"verdict":"rework","findings":"rules.yaml:2: say why 10m"}`
)

func fixPipeline() config.Pipeline {
	p := corePipeline()
	p.Repos = []string{"acme/api"}
	stage := func(skill string) config.Stage {
		return config.Stage{Skills: []string{skill}, Model: "big", Timeout: config.Span(time.Minute), MaxBudgetUSD: 2,
			Env: map[string]string{"GOCACHE": "{cache}/go"}}
	}
	review, rework := stage("fix-review"), stage("fix-rework")
	p.Fix = &config.Fix{Repo: "acme/api", Publish: "off", Gate: "confidence", Branch: "{labels.alertname|kebab}-{occurred|01-02-15h-04m}",
		Commands: [][]string{{"/usr/bin/true"}}, Author: config.FixAuthor{Name: "Ada", Email: "ada@example.com"},
		Trailer: "Co-Authored-By: A Model <noreply@example.com>", ReviewTypes: []string{"code bug"},
		SensitivePaths: []string{"go.mod"}, SensitiveLines: []string{`^\s*//go:generate\b`},
		Stages: config.FixStages{Fix: stage("alert-fix"), Review: &review, Rework: &rework}}
	return p
}

// fixJob prepares a job's directory with a worktree of a fresh origin and a
// runner whose CLI is bin.
func fixJob(t *testing.T, bin string) (*Runner, *journal.Journal, *Dir, Job) {
	t.Helper()
	originDir, clone, _ := origin(t)
	d, err := Prepare(context.Background(), t.TempDir(), "20261211T120000Z-core-apidown-fix", []Repo{
		{Name: "acme/api", LocalDir: clone, Base: "master", URL: originDir}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Cleanup(context.Background()) })
	skills := t.TempDir()
	for _, s := range []string{"alert-fix", "fix-review", "fix-rework"} {
		os.MkdirAll(filepath.Join(skills, s), 0o755)
		os.WriteFile(filepath.Join(skills, s, "SKILL.md"), []byte("---\nname: "+s+"\ndescription: "+s+"\n---\n# "+s+"\n"), 0o644)
	}
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	r := &Runner{Env: Env{Claude: config.Claude{Bin: bin}, Guard: "/usr/bin/true"}, Config: config.Config{Review: config.Review{SkillsDir: skills}},
		Journal: j, StateDir: t.TempDir(), Producer: inbox.Engine, Now: func() time.Time { return now }}
	job := testJob()
	job.ID, job.Pipeline = d.ID, fixPipeline()
	return r, j, d, job
}

var fixInv = &Investigation{Findings: "the window is 5m", Verdict: "noise", Confidence: "high", RootCause: "short window"}

func stageNames(t *testing.T, j *journal.Journal, id string) []string {
	t.Helper()
	evs, err := j.Read(context.Background(), journal.Query{Types: []event.Type{event.TypeStageFinished}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range evs {
		var f event.StageFinished
		json.Unmarshal(e.Data, &f)
		if e.Subject.Job == id {
			names = append(names, f.Stage)
		}
	}
	return names
}

func TestRunFixReviewed(t *testing.T) {
	step := "printf 'alert: ApiDown\\nfor: 10m\\n' > rules.yaml; " + wrote("notes/why.md", "why\\n")
	r, jr, d, j := fixJob(t, fixCLI(t, step, fixAnswer("fix", "code bug", "fix(rules): raise the window"), reviewOK, "", ""))
	readOnly, _ := filepath.EvalSymlinks(t.TempDir()) // a module cache, say
	j.Pipeline.Fix.AllowRead = []string{readOnly}
	out, next, err := r.RunFix(context.Background(), j, d, fixInv, "the overview", 5)
	if err != nil || out.Status != FixCommitted || len(out.Commits) != 1 || out.Review == nil || out.Review.Verdict != "ok" || next != 7 {
		t.Fatalf("outcome %+v, next %d, %v", out, next, err)
	}
	if strings.Join(out.Commit.Changed, ",") != "notes/why.md,rules.yaml" || len(out.Commit.Sensitive) != 0 || out.CostUSD != 1 {
		t.Errorf("commit %+v, cost %v", out.Commit, out.CostUSD)
	}
	if got := strings.Join(stageNames(t, jr, j.ID), " "); got != "fix review" {
		t.Errorf("stages %q", got)
	}
	wt := d.Worktrees[0]
	msg := gitIn(t, wt.LocalDir, "show", "-s", "--format=%an|%s|%b", out.Commits[0])
	if !strings.HasPrefix(msg, "Ada|fix(rules): raise the window|Why: the window is too short.") || !strings.Contains(msg, "Co-Authored-By: A Model") {
		t.Errorf("commit message %q", msg)
	}
	if p, _ := os.ReadFile(out.Patch); !strings.Contains(string(p), "+for: 10m") {
		t.Errorf("patch %q", p)
	}
	// The fix session's policy and sandbox.
	var pol guard.Policy
	b, _ := os.ReadFile(filepath.Join(d.Path, "fix", "policy.json"))
	json.Unmarshal(b, &pol)
	if len(pol.WriteRoots) != 1 || pol.WriteRoots[0] != wt.Git.Worktree || len(pol.Commands) != 1 {
		t.Errorf("fix policy %s", b)
	}
	if !slices.Contains(pol.Roots, readOnly) || slices.Contains(pol.WriteRoots, readOnly) {
		t.Errorf("the allow_read path is not a read-only root: %s", b)
	}
	var settings struct {
		Sandbox struct {
			Filesystem struct{ DenyWrite, AllowWrite []string }
		}
	}
	b, _ = os.ReadFile(filepath.Join(d.Path, "fix", "settings.json"))
	json.Unmarshal(b, &settings)
	if len(settings.Sandbox.Filesystem.DenyWrite) != 1 || settings.Sandbox.Filesystem.DenyWrite[0] != filepath.Join(wt.Git.Worktree, ".git") {
		t.Errorf("fix settings %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(d.Path, "fix", "prompt.md")); !strings.Contains(string(b), "- `/usr/bin/true`") {
		t.Errorf("the fix prompt does not list the commands: %s", b)
	}
	// The review read the diff and wrote nothing.
	if b, _ := os.ReadFile(filepath.Join(d.Path, "review", "policy.json")); strings.Contains(string(b), "write_roots") {
		t.Errorf("the review may write: %s", b)
	}
	if c, _ := os.ReadFile(filepath.Join(d.Context, "diff.patch")); !strings.Contains(string(c), "notes/why.md") {
		t.Errorf("diff.patch %q", c)
	}
}

func TestRunFixRework(t *testing.T) {
	step := "printf 'alert: ApiDown\\nfor: 10m\\n' > rules.yaml;"
	rework := "printf 'alert: ApiDown\\nfor: 10m # the window covers one scrape gap\\n' > rules.yaml;"
	r, _, d, j := fixJob(t, fixCLI(t, step, fixAnswer("fix", "code bug", "fix(rules): raise the window"), reviewRework, rework,
		fixAnswer("fix", "code bug", "fix(rules): say why")))
	out, _, err := r.RunFix(context.Background(), j, d, fixInv, "o", 5)
	if err != nil || out.Status != FixCommitted || len(out.Commits) != 2 || out.OpenPoints != "" {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	if parent := gitIn(t, d.Worktrees[0].LocalDir, "rev-parse", out.Commits[1]+"^"); parent != out.Commits[0] {
		t.Errorf("the rework's parent %s, want %s", parent, out.Commits[0])
	}
	// A rework that skips keeps the first commit, the review's points open.
	r2, _, d2, j2 := fixJob(t, fixCLI(t, step, fixAnswer("fix", "code bug", "fix(rules): raise the window"), reviewRework, "",
		fixAnswer("skip", "", "")))
	out, _, err = r2.RunFix(context.Background(), j2, d2, fixInv, "o", 5)
	if err != nil || out.Status != FixCommitted || len(out.Commits) != 1 || !strings.Contains(out.OpenPoints, "say why 10m") {
		t.Errorf("rework skipped: %+v, %v", out, err)
	}
}

func TestRunFixRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		step, answer, status, reason string
	}{
		"skip":                {"", fixAnswer("skip", "", ""), FixSkipped, "nothing to fix: the rule is right"},
		"a stray file":        {"printf x > left.txt;", fixAnswer("fix", "config", "fix: x"), FixFailed, "did not write"},
		"a forbidden subject": {"printf 'alert: B\\n' > rules.yaml;", fixAnswer("fix", "config", "fix: vidan says so"), FixFailed, "never writes"},
		"no change":           {"", fixAnswer("fix", "config", "fix: x"), FixFailed, "changed nothing"},
		"a bad decision":      {"", `{"decision":"maybe"}`, FixFailed, "the fix session failed"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, d, j := fixJob(t, fixCLI(t, tt.step, tt.answer, reviewOK, "", ""))
			out, _, err := r.RunFix(context.Background(), j, d, fixInv, "o", 5)
			if err != nil || out.Status != tt.status || !strings.Contains(out.Reason, tt.reason) || len(out.Commits) != 0 {
				t.Errorf("outcome %+v, %v; want %s %q", out, err, tt.status, tt.reason)
			}
		})
	}
	// A worktree that changed before the fix: no session runs.
	r, _, d, j := fixJob(t, fixCLI(t, "", fixAnswer("fix", "config", "x"), reviewOK, "", ""))
	os.WriteFile(filepath.Join(d.Worktrees[0].Path, "rules.yaml"), []byte("changed\n"), 0o644)
	if out, _, err := r.RunFix(context.Background(), j, d, fixInv, "o", 5); err != nil || out.Status != FixFailed || !strings.Contains(out.Reason, "not clean") {
		t.Errorf("dirty worktree: %+v, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(d.Path, "fix")); err == nil {
		t.Error("a fix session ran in a dirty worktree")
	}
}
