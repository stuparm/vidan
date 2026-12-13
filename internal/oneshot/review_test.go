package oneshot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/claude"
	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

const initLine = `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"m-1","claude_code_version":"9.9.9"}`

// reviewFixture is a prepared run of a feature branch, a set with one rule,
// a journal, and a fake CLI running script after printing its init.
type reviewFixture struct {
	in      ReviewInput
	journal *journal.Journal
}

func newReviewFixture(t *testing.T, script string) reviewFixture {
	t.Helper()
	clone, base, head := newClone(t)
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	pr := github.PullRequest{Number: 42, Title: "feat: change a", State: "open", HTMLURL: "https://github.com/acme/api/pull/42",
		User: github.User{Login: "dev"}, Head: github.Branch{Ref: "feature", SHA: head}, Base: github.Branch{Ref: "main", SHA: base}}
	target := Target{Kind: KindOpen, At: now, AtFrom: AtNow}
	state := t.TempDir()
	run, err := Prepare(context.Background(), Input{StateDir: state, Repo: "acme/api", PR: pr, Target: target,
		LocalDir: clone, Version: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Cleanup(context.Background()) })

	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '"+initLine+"'\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(context.Background(), filepath.Join(state, "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	set := skillset.Set{Skills: []skillset.Skill{{Name: "general", Rules: []skillset.Rule{{ID: "G1"}}}}, Text: "# general", Hash: "h1"}
	return reviewFixture{
		in: ReviewInput{Run: run, Repo: "acme/api", PR: pr, Target: target, Set: set, CLIVersion: "9.9.9",
			Claude: config.Claude{Bin: bin, ConfigDir: t.TempDir(), Model: "m", MaxBudgetUSD: 1, Timeout: config.Span(time.Minute)},
			Guard:  "/usr/bin/true"}, // the fake CLI runs no hooks
		journal: j,
	}
}

func TestReviewIsRecorded(t *testing.T) {
	output := `{"summary":"Changes a.","findings":[` +
		`{"rule":"general/G1","severity":"P2","path":"a.go","line_start":1,"line_end":1,"title":"Comment","body":"b","evidence":[{"source":"a.go:1","detail":"d"}]},` +
		`{"rule":"general/G1","severity":"P1","path":"z.go","line_start":1,"line_end":1,"title":"Elsewhere","body":"b","evidence":[]}],` +
		`"sections":[{"skill":"general","title":"Context","markdown":"Why.","tags":{"tickets":["ABC-1"]}}],"not_checked":[]}`
	f := newReviewFixture(t, `echo '{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.2,"usage":{"input_tokens":5,"output_tokens":7},"structured_output":`+output+`}'`+"\n")
	ctx := context.Background()
	report, err := Review(ctx, f.in)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != event.RunSucceeded || len(report.Findings) != 1 || len(report.Rejected) != 1 || report.Model != "m-1" ||
		report.Turns != 3 || report.Tokens.Output != 7 || len(report.Sections) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if err := Record(ctx, f.journal, f.in.Run, report, "m", map[string]string{"vidan": "test"}); err != nil {
		t.Fatal(err)
	}
	if err := reviews.Sync(ctx, f.journal); err != nil {
		t.Fatal(err)
	}
	got, err := reviews.Load(ctx, f.journal, report.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := mustJSON(t, got), mustJSON(t, report); a != b {
		t.Errorf("read back:\n%s\nrecorded:\n%s", a, b)
	}
	// result.json is the same report, so the run can be recorded from it.
	saved, err := os.ReadFile(filepath.Join(f.in.Run.Dir, "review", "result.json"))
	if err != nil || strings.TrimSpace(string(saved)) != mustJSON(t, report) {
		t.Errorf("result.json differs from the report: %v\n%s", err, saved)
	}

	evs, err := f.journal.Read(ctx, journal.Query{Types: []event.Type{event.TypeRunFinished}})
	if err != nil || len(evs) != 1 {
		t.Fatalf("run.finished: %v, %d events", err, len(evs))
	}
	var fin event.RunFinished
	if err := json.Unmarshal(evs[0].Data, &fin); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"review/result.json", "review/events.jsonl", "context/pr.diff", "context/meta.json"} {
		if len(fin.Files[want]) != 64 {
			t.Errorf("files lack %s: %v", want, fin.Files)
		}
	}
	for name := range fin.Files {
		if strings.HasPrefix(name, "checkout/") || strings.HasPrefix(name, "tmp/") {
			t.Errorf("files include %s", name)
		}
	}
}

func TestReviewStoppedIsRecorded(t *testing.T) {
	// The fake answers SIGINT as the CLI does: an error result with what the
	// session cost. Its sleep must not hold stdout.
	f := newReviewFixture(t, `trap 'echo "{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"num_turns\":4,\"total_cost_usd\":0.1}"; kill $p; exit 0' INT
sleep 30 >/dev/null & p=$!
wait
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	report, err := Review(ctx, f.in)
	if !errors.Is(err, claude.ErrStopped) {
		t.Fatalf("Review = %v, want stopped", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the review was not stopped promptly: %s", time.Since(start))
	}
	if report.Status != event.RunAbandoned || report.ErrorKind != event.ErrorStopped || report.Turns != 4 || report.CostUSD != 0.1 {
		t.Errorf("report = %+v", report)
	}

	// What vidan review does next, with the ended ctx.
	if err := Record(ctx, f.journal, f.in.Run, report, "m", nil); err != nil {
		t.Fatal(err)
	}
	done := context.WithoutCancel(ctx)
	if err := reviews.Sync(done, f.journal); err != nil {
		t.Fatal(err)
	}
	if err := f.in.Run.Cleanup(done); err != nil {
		t.Fatal(err)
	}
	got, err := reviews.Load(done, f.journal, report.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != event.RunAbandoned || got.ErrorKind != event.ErrorStopped || got.Turns != 4 {
		t.Errorf("recorded = %+v", got)
	}
	if _, err := os.Stat(f.in.Run.Checkout); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the worktree is still there: %v", err)
	}
}

func TestReviewFailures(t *testing.T) {
	tests := []struct {
		name, script, kind string
		cliVersion         string
	}{
		{"no output", `echo '{"type":"result","subtype":"success","num_turns":1}'` + "\n", event.ErrorNoOutput, ""},
		{"schema", `echo '{"type":"result","subtype":"success","structured_output":{"summary":1}}'` + "\n", event.ErrorSchema, ""},
		{"budget", `echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true}'` + "\n", event.ErrorBudget, ""},
		{"cli", "exit 3\n", event.ErrorCLI, ""},
		{"init", "exec sleep 30\n", event.ErrorInit, "1.0.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newReviewFixture(t, tt.script)
			if tt.cliVersion != "" {
				f.in.CLIVersion = tt.cliVersion
			}
			report, err := Review(context.Background(), f.in)
			if err == nil || report.Status != event.RunFailed || report.ErrorKind != tt.kind || report.Error == "" {
				t.Errorf("Review = %v; status %q, kind %q", err, report.Status, report.ErrorKind)
			}
		})
	}
}

func TestReviewCancelledBeforeStart(t *testing.T) {
	// The CLI never starts, so its error is not claude.ErrStopped; the run
	// is still abandoned and stopped, never abandoned with another kind.
	f := newReviewFixture(t, "exec sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := Review(ctx, f.in)
	if err == nil || report.Status != event.RunAbandoned || report.ErrorKind != event.ErrorStopped {
		t.Errorf("Review = %v; status %q, kind %q", err, report.Status, report.ErrorKind)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestWritePolicyRefusesBadRoots: a run whose checkout is not set must not
// get a policy, as an empty root once meant every absolute path.
func TestWritePolicyRefusesBadRoots(t *testing.T) {
	f := newReviewFixture(t, "")
	tools := Tools{Builtins: []string{"Read", "Grep", "Glob"}}
	if _, _, err := session.WritePolicy(f.in.Guard, policy(f.in.Run, tools, true), t.TempDir()); err != nil {
		t.Fatalf("a prepared run: %v", err)
	}
	for name, checkout := range map[string]string{"empty": "", "relative": "checkout"} {
		in := f.in
		in.Run.Checkout = checkout
		if _, _, err := session.WritePolicy(in.Guard, policy(in.Run, tools, true), t.TempDir()); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("%s checkout: %v, want a refusal of the root", name, err)
		}
	}
}
