package oneshot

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
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/skillset"
)

// twoSessionScript is a fake CLI body that answers the bug pass with pass and
// the review with review, and saves each session's arguments in dir.
func twoSessionScript(dir, pass, review string) string {
	return `case "$*" in
*bugpass/instructions.md*) printf '%s\0' "$@" > ` + dir + `/args-pass; echo '` + pass + `' ;;
*) printf '%s\0' "$@" > ` + dir + `/args-review; echo '` + review + `' ;;
esac
`
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

func flagValues(args []string, flag string) []string {
	var vs []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			vs = append(vs, args[i+1])
		}
	}
	return vs
}

const passAnswer = `{"type":"result","subtype":"success","num_turns":2,"total_cost_usd":0.25,"usage":{"input_tokens":3,"output_tokens":4},"structured_output":{"candidates":[` +
	`{"file":"a.go","line":1,"angle":"concurrency","summary":"A shared map is written by two goroutines","failure_scenario":"two callers wrap one error"},` +
	`{"file":"../outside.go","line":1,"angle":"line","summary":"escapes","failure_scenario":"x"},` +
	`{"file":"missing.go","line":1,"angle":"line","summary":"no such file","failure_scenario":"x"}]}}`

func bugPassFixture(t *testing.T, pass, review string) (reviewFixture, string) {
	t.Helper()
	dir := t.TempDir()
	f := newReviewFixture(t, twoSessionScript(dir, pass, review))
	f.in.BugPass = &BugPassInput{Config: config.BugPass{Effort: "xhigh", MaxBudgetUSD: 2, Timeout: config.Span(30 * time.Second)},
		Rules: []skillset.Skill{{Name: "general", Raw: []byte("# general rules\n")}}}
	return f, dir
}

func TestBugPassCandidatesAreVerified(t *testing.T) {
	review := `{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.5,"usage":{"input_tokens":5,"output_tokens":7},"structured_output":` +
		`{"summary":"s","findings":[{"rule":"general/G1","severity":"P1","path":"a.go","line_start":1,"line_end":1,"title":"Shared map written","body":"b","evidence":[]}],` +
		`"sections":[],"not_checked":[],"dispositions":[{"id":"C1","verdict":"confirmed","finding":"Shared map written","reason":"traced"}]}}`
	f, dir := bugPassFixture(t, passAnswer, review)
	report, err := Review(context.Background(), f.in)
	if err != nil {
		t.Fatal(err)
	}
	bp := report.BugPass
	if bp == nil || bp.Status != event.RunSucceeded || len(bp.Candidates) != 1 || bp.Candidates[0].ID != "C1" || bp.Candidates[0].File != "a.go" {
		t.Fatalf("bug pass = %+v", bp)
	}
	if len(bp.Dispositions) != 1 || bp.Dispositions[0].Verdict != reviewer.VerdictConfirmed || bp.Dispositions[0].Finding != "Shared map written" {
		t.Errorf("dispositions = %+v", bp.Dispositions)
	}
	if report.CostUSD != 0.75 || report.Turns != 5 || report.Tokens.Output != 11 || len(report.Findings) != 1 {
		t.Errorf("totals: cost %v turns %d tokens %+v findings %d", report.CostUSD, report.Turns, report.Tokens, len(report.Findings))
	}
	var onDisk []reviewer.Candidate
	if b, err := os.ReadFile(filepath.Join(f.in.Run.Context, "bugpass.json")); err != nil || json.Unmarshal(b, &onDisk) != nil || len(onDisk) != 1 {
		t.Errorf("bugpass.json: %v, %s", err, b)
	}
	rev := filepath.Join(f.in.Run.Dir, "review")
	prompt, _ := os.ReadFile(filepath.Join(rev, "prompt.md"))
	instr, _ := os.ReadFile(filepath.Join(rev, "instructions.md"))
	schema, _ := os.ReadFile(filepath.Join(rev, "schema.json"))
	if !strings.Contains(string(prompt), "bugpass.json") || !strings.Contains(string(instr), "trigger_unconfirmed") ||
		!strings.Contains(string(schema), `"dispositions"`) {
		t.Errorf("the review was not told about the candidates:\nprompt %s\nschema %s", prompt, schema)
	}
	for _, name := range []string{"instructions.md", "prompt.md", "schema.json", "events.jsonl", "policy.json", "settings.json"} {
		if _, err := os.Stat(filepath.Join(rev, "bugpass", name)); err != nil {
			t.Errorf("bugpass/%s: %v", name, err)
		}
	}
	passInstr, _ := os.ReadFile(filepath.Join(rev, "bugpass", "instructions.md"))
	if !strings.Contains(string(passInstr), "# general rules") {
		t.Error("the pass did not get the rule skills' text")
	}

	// The pass: Read, Grep and Glob only, no skills directory, no VIDAN_ variables, its own budget and effort.
	pass := readArgs(t, filepath.Join(dir, "args-pass"))
	if got := flagValues(pass, "--tools"); len(got) != 1 || got[0] != "Read,Grep,Glob" {
		t.Errorf("pass --tools %v", got)
	}
	if got := flagValues(pass, "--add-dir"); len(got) != 1 || got[0] != f.in.Run.Checkout {
		t.Errorf("pass --add-dir %v", got)
	}
	if !slices.Contains(pass, "--restricted") || !slices.Contains(pass, "--strict-mcp-config") || !slices.Contains(pass, "--disable-slash-commands") {
		t.Errorf("pass args %v", pass)
	}
	if b := flagValues(pass, "--max-budget-usd"); len(b) != 1 || b[0] != "2" {
		t.Errorf("pass budget %v", b)
	}
	if e := flagValues(pass, "--effort"); len(e) != 1 || e[0] != "xhigh" {
		t.Errorf("pass effort %v", e)
	}
	var policy struct {
		Roots []string `json:"roots"`
		Tools []string `json:"tools"`
	}
	if b, err := os.ReadFile(filepath.Join(rev, "bugpass", "policy.json")); err != nil || json.Unmarshal(b, &policy) != nil {
		t.Fatalf("pass policy: %v", err)
	}
	if slices.Contains(policy.Roots, f.in.Run.Skills) && f.in.Run.Skills != "" || slices.Contains(policy.Tools, "Bash") {
		t.Errorf("pass policy %+v", policy)
	}
}

func TestBugPassOutOfBudgetLeavesTheReview(t *testing.T) {
	pass := `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"num_turns":9,"total_cost_usd":2,"result":"budget"}`
	review := `{"type":"result","subtype":"success","num_turns":1,"total_cost_usd":0.5,"structured_output":{"summary":"s","findings":[],"sections":[],"not_checked":[]}}`
	f, dir := bugPassFixture(t, pass, review)
	report, err := Review(context.Background(), f.in)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != event.RunSucceeded || report.BugPass == nil || report.BugPass.Status != event.ErrorBudget || report.CostUSD != 2.5 {
		t.Fatalf("report %+v, bug pass %+v", report, report.BugPass)
	}
	if len(report.NotChecked) != 1 || !strings.Contains(report.NotChecked[0], "bug pass did not finish") {
		t.Errorf("not checked = %v", report.NotChecked)
	}
	prompt, _ := os.ReadFile(filepath.Join(f.in.Run.Dir, "review", "prompt.md"))
	schema, _ := os.ReadFile(filepath.Join(f.in.Run.Dir, "review", "schema.json"))
	if !strings.Contains(string(prompt), "did not finish") || strings.Contains(string(schema), "dispositions") {
		t.Errorf("prompt %s\nschema %s", prompt, schema)
	}
	if _, err := os.Stat(filepath.Join(f.in.Run.Context, "bugpass.json")); err == nil {
		t.Error("a failed pass wrote bugpass.json")
	}
	if _, err := os.Stat(filepath.Join(dir, "args-review")); err != nil {
		t.Error("the review did not run")
	}
}

func TestBugPassCLIErrorFailsTheRun(t *testing.T) {
	// A usage limit ends the CLI's run with an error result.
	pass := `{"type":"result","subtype":"success","is_error":true,"num_turns":4,"total_cost_usd":0.3,"result":"usage limit reached"}`
	review := `{"type":"result","subtype":"success","structured_output":{"summary":"s","findings":[],"sections":[],"not_checked":[]}}`
	f, dir := bugPassFixture(t, pass, review)
	report, err := Review(context.Background(), f.in)
	if err == nil || report.Status != event.RunFailed || report.ErrorKind != event.ErrorCLI {
		t.Fatalf("err %v, report %+v", err, report)
	}
	if report.BugPass == nil || report.BugPass.Status != event.ErrorCLI || report.CostUSD != 0.3 {
		t.Errorf("bug pass %+v, cost %v", report.BugPass, report.CostUSD)
	}
	if _, err := os.Stat(filepath.Join(dir, "args-review")); err == nil {
		t.Error("the review ran after the pass failed in the CLI")
	}
}

func TestBugPassMissingDispositionsAreUnclear(t *testing.T) {
	review := `{"type":"result","subtype":"success","structured_output":{"summary":"s","findings":[],"sections":[],"not_checked":[]}}`
	f, _ := bugPassFixture(t, passAnswer, review)
	report, err := Review(context.Background(), f.in)
	if err != nil {
		t.Fatal(err)
	}
	d := report.BugPass.Dispositions
	if len(d) != 1 || d[0].ID != "C1" || d[0].Verdict != reviewer.VerdictUnclear {
		t.Errorf("dispositions = %+v", d)
	}
}

func TestNewBugPassInput(t *testing.T) {
	set := skillset.Set{Skills: []skillset.Skill{{Name: "general"}, {Name: "rules"}, {Name: "data"}}}
	cfg := config.Config{}
	if NewBugPassInput(cfg, "acme/api", set) != nil {
		t.Error("a bug pass without review.bug_pass")
	}
	cfg.Review.BugPass = &config.BugPass{MaxBudgetUSD: 1, Timeout: config.Span(time.Minute)}
	cfg.GitHub.Repos = map[string]config.Repo{"acme/api": {Review: &config.RepoReview{
		Skills: []string{"general", "rules", "data"}, BugPassSkills: []string{"rules", "general", "gone"}}}}
	in := NewBugPassInput(cfg, "acme/api", set)
	if in == nil || len(in.Rules) != 2 || in.Rules[0].Name != "rules" || in.Rules[1].Name != "general" {
		t.Errorf("input = %+v", in)
	}
}
