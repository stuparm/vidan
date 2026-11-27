package reviewer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/skillset"
)

func TestRecallSchema(t *testing.T) {
	b, err := RecallSchema()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"maxItems":15`) || !strings.Contains(string(b), `"concurrency"`) {
		t.Errorf("schema = %s", b)
	}
}

func TestParseCandidates(t *testing.T) {
	checkout := t.TempDir()
	if err := os.MkdirAll(filepath.Join(checkout, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a.go", "pkg/b.go"} {
		if err := os.WriteFile(filepath.Join(checkout, p), []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(checkout, "link.go")); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 2000)
	var items []string
	add := func(file, angle, summary string) {
		items = append(items, fmt.Sprintf(`{"file":%q,"line":3,"angle":%q,"summary":%q,"failure_scenario":%q}`, file, angle, summary, long))
	}
	add("a.go", "line", "first‮ hidden")
	add("../a.go", "line", "escapes")
	add("/etc/passwd", "line", "absolute")
	add("missing.go", "line", "no file")
	add("link.go", "line", "a symbolic link")
	add("pkg/b.go", "nope", "bad angle")
	add("pkg/b.go", "sweep", "   ")
	add("./pkg/b.go", "sweep", "second")
	for i := 0; i < 20; i++ {
		add("a.go", "callers", fmt.Sprintf("more %d", i))
	}
	got, err := ParseCandidates([]byte(`{"candidates":[`+strings.Join(items, ",")+`]}`), checkout)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxCandidates {
		t.Fatalf("kept %d, want %d", len(got), MaxCandidates)
	}
	if got[0].ID != "C1" || got[0].File != "a.go" || got[0].Summary != "first hidden" {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].ID != "C2" || got[1].File != "pkg/b.go" || got[1].Summary != "second" {
		t.Errorf("second = %+v", got[1])
	}
	if len(got[0].FailureScenario) > maxScenario+len("…") || !strings.HasSuffix(got[0].FailureScenario, "…") {
		t.Errorf("scenario not cut: %d bytes", len(got[0].FailureScenario))
	}
	if _, err := ParseCandidates([]byte(`{"candidates":"x"}`), checkout); err == nil {
		t.Error("bad output accepted")
	}
}

func TestDispositions(t *testing.T) {
	cands := []Candidate{{ID: "C1"}, {ID: "C2"}, {ID: "C3"}}
	got := Dispositions(cands, []Disposition{
		{ID: "C2", Verdict: VerdictTriggerUnconfirmed, Finding: "F", Reason: "lib"},
		{ID: "C2", Verdict: VerdictRefuted, Reason: "second verdict is dropped"},
		{ID: "C9", Verdict: VerdictConfirmed, Reason: "unknown id"},
		{ID: "C1", Verdict: "maybe", Reason: "unknown verdict"},
	})
	if len(got) != 3 || got[0].Verdict != VerdictUnclear || got[1].Verdict != VerdictTriggerUnconfirmed || got[1].Finding != "F" ||
		got[2].Verdict != VerdictUnclear {
		t.Errorf("dispositions = %+v", got)
	}
}

func TestSchemaWithCandidates(t *testing.T) {
	set := skillset.Set{Skills: []skillset.Skill{{Name: "general", Rules: []skillset.Rule{{ID: "G1"}}}}}
	plain, err := Schema(set)
	if err != nil || strings.Contains(string(plain), "dispositions") {
		t.Fatalf("plain schema: %v %s", err, plain)
	}
	with, err := Schema(set, "C1", "C2")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Required   []string `json:"required"`
		Properties struct {
			Dispositions struct {
				Items struct {
					Properties struct {
						ID      struct{ Enum []string } `json:"id"`
						Verdict struct{ Enum []string } `json:"verdict"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"dispositions"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(with, &s); err != nil {
		t.Fatal(err)
	}
	p := s.Properties.Dispositions.Items.Properties
	if len(p.ID.Enum) != 2 || len(p.Verdict.Enum) != len(Verdicts) || s.Required[len(s.Required)-1] != "dispositions" {
		t.Errorf("schema = %s", with)
	}
}

func TestPromptBugPass(t *testing.T) {
	in := PromptInput{Repo: "acme/api", Number: 1, Kind: "open", Context: "/ctx", Checkout: "/co", ReviewAt: time.Unix(0, 0)}
	for state, want := range map[string]string{
		"":           "",
		"candidates": "candidates to verify in /ctx/bugpass.json",
		"none":       "it found no candidates",
		"budget":     "it did not finish (budget)",
	} {
		in.BugPass = state
		got := Prompt(in)
		if want == "" && strings.Contains(got, "Bug pass") || want != "" && !strings.Contains(got, want) {
			t.Errorf("%q: prompt =\n%s", state, got)
		}
	}
	if p := RecallPrompt(in); !strings.Contains(p, "/ctx") || !strings.Contains(p, "/co") {
		t.Errorf("recall prompt = %s", p)
	}
}

func TestRecallInstructions(t *testing.T) {
	plain := RecallInstructions(nil)
	if strings.Contains(plain, "The repository's rules") || !strings.Contains(plain, "## Angles") {
		t.Error("instructions without rules")
	}
	with := RecallInstructions([]skillset.Skill{{Name: "rules", Raw: []byte("# my rules\n")}})
	if !strings.Contains(with, "The repository's rules") || !strings.Contains(with, "# my rules") {
		t.Errorf("instructions with rules lack them:\n%s", with[len(with)-200:])
	}
}
