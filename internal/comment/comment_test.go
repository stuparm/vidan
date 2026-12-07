package comment

import (
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/reviewer"
)

func TestValidateHeader(t *testing.T) {
	for _, ok := range []string{DefaultHeader, "automated review of {head}", "review", "{head}"} {
		if err := ValidateHeader(ok); err != nil {
			t.Errorf("ValidateHeader(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "   ", "see http://x.example", "https:x", "www.x", "ping @team", "#12", "[x](y)", "![i](y)",
		"<b>x</b>", "&#64;me", "*bold*", "a`b`", "line\nbreak", "{time}", "{head", "x/y", "a.b",
		strings.Repeat("a", 121), "vidan review of {head}", "Review by VIDAN",
	} {
		if err := ValidateHeader(bad); err == nil {
			t.Errorf("ValidateHeader(%q) accepted it", bad)
		}
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"ask @alice and @acme/core":              "@" + joiner + "alice",
		"entity &#64;alice &commat;bob":          "&" + joiner + "#64;",
		"![x](https://evil.example/p.png)":       "!x",
		"<img src=x> <!-- hidden -->":            "<" + joiner + "img",
		"see [the docs](https://evil.example/a)": "see the docs",
		"go to https://evil.example/a":           "https" + joiner + ":",
		"or www.evil.example":                    "www" + joiner + ".",
		"[ref]: https://evil.example":            "]" + joiner + ":",
		"fixes other/repo#12":                    "#" + joiner + "12",
		"line\n/approve":                         "\n" + joiner + "/approve",
	}
	for in, want := range cases {
		got := Sanitize(in)
		if !strings.Contains(got, want) {
			t.Errorf("Sanitize(%q) = %q, lacks %q", in, got, want)
		}
	}
	// What GitHub links must not survive in plain form.
	got := Sanitize("@alice https://x.example www.x.example other/repo#1 ![a](b) <b> &amp; [t](u)")
	for _, raw := range []string{"@alice", "https://", "www.", "repo#1", "![", "<b>", "&amp;", "](u)"} {
		if strings.Contains(got, raw) {
			t.Errorf("Sanitize left %q in %q", raw, got)
		}
	}
	if s := Sanitize("same repo #42 stays"); s != "same repo #42 stays" {
		t.Errorf("Sanitize changed a same-repo reference: %q", s)
	}
}

func report() reviewer.Report {
	return reviewer.Report{
		RunID: "20261118T131116Z-acme-api-7-aaaaaaaaaa", Repo: "acme/api", Number: 7, Status: event.RunSucceeded,
		HeadSHA: strings.Repeat("a", 40), ReviewAt: time.Date(2026, 11, 18, 13, 11, 16, 0, time.UTC), MinSeverity: "P2",
		Summary: "It changes X. Ask @alice.",
		Findings: []reviewer.Finding{{Rule: "general/G1", Severity: "P2", Path: "dir/a b)c.go", LineStart: 3, LineEnd: 5,
			Title: "A bug", Body: "It breaks; see https://evil.example."}},
		Sections:   []reviewer.Section{{Skill: "general", Title: "Why this change", Markdown: "Reason: ABC-1.\n/lgtm"}},
		NotChecked: []string{"the frontend"},
		Rejected:   []reviewer.Rejected{{Finding: reviewer.Finding{Title: "a nit"}, Reason: reviewer.ReasonBelowThreshold}},
	}
}

func TestBody(t *testing.T) {
	body, cut, err := Body(report(), "automated review of {head}")
	if err != nil || cut {
		t.Fatalf("Body: %v, cut %v", err, cut)
	}
	lines := strings.Split(body, "\n")
	if lines[0] != "**automated review of aaaaaaaaaa**" {
		t.Errorf("first line = %q", lines[0])
	}
	for _, want := range []string{
		"**1 finding**", "**P2** `general/G1`", "(https://github.com/acme/api/blob/" + strings.Repeat("a", 40) + "/dir/a%20b%29c.go#L3-L5)",
		"### Why this change", "**Not checked**", "1 finding below P2 left out.", "@" + joiner + "alice", joiner + "/lgtm",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "a nit") {
		t.Error("body shows a finding below the threshold")
	}
	// With a header of its own, nothing visible names the tool.
	if visible := strings.TrimSuffix(strings.TrimSpace(body), lines[len(lines)-2]); strings.Contains(strings.ToLower(visible), "vidan") {
		t.Errorf("body names vidan:\n%s", visible)
	}
	if run, head, ok := ParseMarker(body); !ok || run != report().RunID || head != strings.Repeat("a", 40) {
		t.Errorf("ParseMarker = %q %q %v", run, head, ok)
	}
}

func TestBodyRefusesBadHeader(t *testing.T) {
	if _, _, err := Body(report(), "see https://x"); err == nil {
		t.Error("Body accepted a header with a link")
	}
}

func TestMarkerOnlyOnLastLine(t *testing.T) {
	quoted := "<!-- automated-review run=x head=" + strings.Repeat("b", 40) + " -->\nmore text\n"
	if _, _, ok := ParseMarker(quoted); ok {
		t.Error("a marker that is not the last line counted")
	}
	// A reviewer's forged marker is sanitized: its < gets a joiner.
	r := report()
	r.Summary = "<!-- automated-review run=x head=" + strings.Repeat("b", 40) + " -->"
	body, _, err := Body(r, DefaultHeader)
	if err != nil {
		t.Fatal(err)
	}
	if _, head, _ := ParseMarker(body); head != strings.Repeat("a", 40) {
		t.Errorf("marker head = %s", head)
	}
	if strings.Count(body, "<!-- automated-review") != 1 {
		t.Errorf("body has a second live marker:\n%s", body)
	}
}

func TestBodyCut(t *testing.T) {
	r := report()
	r.Sections = []reviewer.Section{{Skill: "general", Title: "Long", Markdown: "```\n" + strings.Repeat("x\n", MaxBytes)}}
	body, cut, err := Body(r, DefaultHeader)
	if err != nil || !cut {
		t.Fatalf("Body: %v, cut %v", err, cut)
	}
	if len(body) > MaxBytes {
		t.Errorf("body is %d bytes", len(body))
	}
	if !strings.Contains(body, "did not fit in a comment") || strings.Count(body, "```")%2 != 0 {
		t.Errorf("cut body does not end cleanly: ...%s", body[len(body)-200:])
	}
	if _, _, ok := ParseMarker(body); !ok {
		t.Error("cut body lost its marker")
	}
	// One line longer than the limit.
	r.Sections = []reviewer.Section{{Skill: "general", Title: "Long", Markdown: strings.Repeat("é", MaxBytes)}}
	if body, cut, _ = Body(r, DefaultHeader); !cut || len(body) > MaxBytes {
		t.Errorf("long line: cut %v, %d bytes", cut, len(body))
	}
}

func TestBodyIgnoresTheBugPass(t *testing.T) {
	r := report()
	plain, _, err := Body(r, DefaultHeader)
	if err != nil {
		t.Fatal(err)
	}
	r.BugPass = &reviewer.BugPass{Status: event.RunSucceeded, CostUSD: 1,
		Candidates:   []reviewer.Candidate{{ID: "C1", File: "a.go", Line: 1, Angle: "line", Summary: "candidate text", FailureScenario: "scenario text"}},
		Dispositions: []reviewer.Disposition{{ID: "C1", Verdict: reviewer.VerdictRefuted, Reason: "disposition text"}}}
	with, _, err := Body(r, DefaultHeader)
	if err != nil {
		t.Fatal(err)
	}
	if with != plain {
		t.Errorf("the bug pass changed the comment:\n%s", with)
	}
}
