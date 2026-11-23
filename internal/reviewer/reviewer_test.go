package reviewer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/skillset"
)

func testSet(t *testing.T) skillset.Set {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"general": "- [G1] Correctness.\n- [G2] Unintended change.\n",
		"product": "- [PS1] Product rule.\n",
	} {
		p := filepath.Join(dir, name, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("---\nname: "+name+"\ndescription: d\n---\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := skillset.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	set, err := lib.Set([]string{"general", "product"})
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestSchema(t *testing.T) {
	b, err := Schema(testSet(t))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"enum":["general/G1","general/G2","product/PS1"]`, `"enum":["general","product"]`, `"enum":["P0","P1","P2","P3"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("schema lacks %s:\n%s", want, b)
		}
	}
}

const diff = `diff --git a/a.go b/a.go
index 1..2 100644
--- a/a.go
+++ b/a.go
@@ -1 +1 @@
-x
+y
diff --git a/old.go b/old.go
deleted file mode 100644
--- a/old.go
+++ /dev/null
@@ -1 +0,0 @@
-z
diff --git a/new.go b/new.go
new file mode 100644
--- /dev/null
+++ b/new.go
@@ -0,0 +1 @@
+n
diff --git a/r1.go b/r2.go
similarity index 100%
rename from r1.go
rename to r2.go
`

func TestDiffFiles(t *testing.T) {
	got := DiffFiles([]byte(diff))
	for _, f := range []string{"a.go", "old.go", "new.go", "r2.go"} {
		if !got[f] {
			t.Errorf("DiffFiles lacks %s: %v", f, got)
		}
	}
	if got["/dev/null"] || len(got) != 4 {
		t.Errorf("DiffFiles = %v", got)
	}
}

func TestCheck(t *testing.T) {
	out := Output{Findings: []Finding{
		{Rule: "general/G1", Severity: "P2", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "kept second"},
		{Rule: "general/G9", Severity: "P1", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "unknown rule"},
		{Rule: "product/PS1", Severity: "P1", Path: "other.go", LineStart: 1, LineEnd: 1, Title: "outside the diff"},
		{Rule: "product/PS1", Severity: "P0", Path: "new.go", LineStart: 3, LineEnd: 2, Title: "bad range"},
		{Rule: "product/PS1", Severity: "P0", Path: "new.go", LineStart: 1, LineEnd: 1, Title: "kept first"},
	}}
	kept, rejected := Check(out, testSet(t), DiffFiles([]byte(diff)), "")
	if len(kept) != 2 || kept[0].Title != "kept first" || kept[1].Title != "kept second" {
		t.Errorf("kept = %+v", kept)
	}
	reasons := ""
	for _, r := range rejected {
		reasons += r.Reason + ";"
	}
	for _, want := range []string{"rule the skills do not have", "file the diff does not touch", "bad line range"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("rejected reasons %q lack %q", reasons, want)
		}
	}
}

func TestCheckMinSeverity(t *testing.T) {
	out := Output{Findings: []Finding{
		{Rule: "general/G1", Severity: "P2", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "at the threshold"},
		{Rule: "general/G1", Severity: "P3", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "below it"},
		{Rule: "general/G9", Severity: "P3", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "invalid and below"},
	}}
	kept, rejected := Check(out, testSet(t), DiffFiles([]byte(diff)), "P2")
	if len(kept) != 1 || kept[0].Title != "at the threshold" {
		t.Errorf("kept = %+v", kept)
	}
	got := map[string]string{}
	for _, r := range rejected {
		got[r.Finding.Title] = r.Reason
	}
	// An invalid finding keeps its own reason, whatever its severity.
	if got["below it"] != ReasonBelowThreshold || !strings.Contains(got["invalid and below"], "rule the skills do not have") {
		t.Errorf("rejected = %v", got)
	}
	if kept, _ := Check(out, testSet(t), DiffFiles([]byte(diff)), "P3"); len(kept) != 2 {
		t.Errorf("with P3, kept = %+v", kept)
	}
}

func TestInstructionsMinSeverity(t *testing.T) {
	for min, want := range map[string]string{"P2": "only when it is P2 or worse", "": "only when it is P3 or worse"} {
		text := Instructions(testSet(t), min)
		if !strings.Contains(text, want) || strings.Contains(text, "{min}") {
			t.Errorf("Instructions(%q) lacks %q", min, want)
		}
	}
}

func TestRender(t *testing.T) {
	r := Report{
		Repo: "acme/api", Number: 7, Title: "fix\u202e stuff", Kind: "open", HeadSHA: strings.Repeat("a", 40),
		ReviewAt: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC), Skills: []string{"general"}, SetHash: "abcdef1234567",
		Model: "m", Turns: 3, DurationMS: 60_400, CostUSD: 0.5, Summary: "Looks fine.\x1b[2J", Status: event.RunSucceeded,
		Findings: []Finding{{Rule: "general/G1", Severity: "P1", Path: "a.go", LineStart: 3, LineEnd: 5, Title: "Bug", Body: "It breaks.",
			Evidence: []Evidence{{Source: "a.go:4", Detail: "nil deref"}}}},
		Sections: []Section{{Skill: "general", Title: "Blast radius", Markdown: "| a | b |"}},
	}
	var text, md bytes.Buffer
	if err := Text(&text, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"acme/api#7  fix stuff", "m, 3 turns, 1m0s, $0.50", "[P1] general/G1  a.go:3-5", "    It breaks.", "    - a.go:4: nil deref", "Blast radius  (general)"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, text.String())
		}
	}
	if strings.Contains(text.String(), "left out") {
		t.Errorf("text mentions left-out findings with none: %s", text.String())
	}
	if strings.ContainsAny(text.String(), "\x1b\u202e") {
		t.Errorf("text kept control characters: %q", text.String())
	}
	if err := Markdown(&md, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.String(), "[`a.go:3-5`](https://github.com/acme/api/blob/"+strings.Repeat("a", 40)+"/a.go#L3-L5)") || !strings.Contains(md.String(), "### Blast radius") {
		t.Errorf("markdown:\n%s", md.String())
	}
	if strings.Contains(text.String(), "status") || strings.Contains(md.String(), "status") {
		t.Errorf("a run that succeeded shows its status:\n%s\n%s", text.String(), md.String())
	}

	r.Status, r.ErrorKind, r.Error = event.RunAbandoned, event.ErrorStopped, "stopped\u202e from the terminal"
	text.Reset()
	md.Reset()
	if err := Text(&text, r); err != nil {
		t.Fatal(err)
	}
	if err := Markdown(&md, r); err != nil {
		t.Fatal(err)
	}
	const status = "status abandoned (stopped): stopped from the terminal"
	if !strings.Contains(text.String(), status) || !strings.HasPrefix(md.String(), "**"+status+"**") {
		t.Errorf("the status of a stopped run is missing:\n%s\n%s", text.String(), md.String())
	}
}

func TestPromptHasNoPRText(t *testing.T) {
	p := Prompt(PromptInput{Repo: "acme/api", Number: 7, Kind: "merged", HeadSHA: "h", MergeBase: "m",
		ReviewAt: time.Date(2026, 10, 19, 12, 25, 0, 0, time.UTC), Context: "/run/context", Checkout: "/run/checkout"})
	for _, want := range []string{"acme/api#7 (merged)", "/run/context", "/run/checkout", "2026-10-19T12:25:00Z", "since been merged"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
}

func TestRenderMinSeverity(t *testing.T) {
	below := Finding{Rule: "general/G3", Severity: "P3", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "a nit"}
	invalid := Finding{Rule: "general/G9", Severity: "P1", Path: "a.go", LineStart: 1, LineEnd: 1, Title: "unknown rule"}
	r := Report{
		Repo: "acme/api", Number: 7, HeadSHA: strings.Repeat("a", 40), Skills: []string{"general"}, SetHash: "abcdef1234567",
		MinSeverity: "P2", Status: event.RunSucceeded, Summary: "Fine.",
		Rejected: []Rejected{{Finding: below, Reason: ReasonBelowThreshold}, {Finding: below, Reason: ReasonBelowThreshold},
			{Finding: invalid, Reason: "cites a rule the skills do not have"}},
	}
	var text, md bytes.Buffer
	if err := Text(&text, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"findings P2 and worse", "2 findings below P2 left out", "Rejected by vidan (1)", "unknown rule"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, text.String())
		}
	}
	if strings.Contains(text.String(), "a nit") {
		t.Errorf("text lists a finding below the threshold:\n%s", text.String())
	}
	if err := Markdown(&md, r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(md.String(), "a nit") || strings.Contains(md.String(), "unknown rule") {
		t.Errorf("markdown shows rejected findings:\n%s", md.String())
	}
}
