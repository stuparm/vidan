package reviewer

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

// Report is a finished review, as vidan saves and prints it.
type Report struct {
	RunID      string     `json:"run_id"`
	Repo       string     `json:"repo"`
	Number     int        `json:"number"`
	Title      string     `json:"title"`
	URL        string     `json:"url"`
	Kind       string     `json:"kind"`
	HeadSHA    string     `json:"head_sha"`
	MergeBase  string     `json:"merge_base"`
	ReviewAt   time.Time  `json:"review_at"`
	Skills     []string   `json:"skills"`
	SetHash    string     `json:"set_hash"`
	Model      string     `json:"model"`
	CLIVersion string     `json:"cli_version"`
	Turns      int        `json:"turns"`
	Duration   string     `json:"duration"`
	CostUSD    float64    `json:"cost_usd"`
	Summary    string     `json:"summary"`
	Findings   []Finding  `json:"findings"`
	Sections   []Section  `json:"sections"`
	NotChecked []string   `json:"not_checked"`
	Rejected   []Rejected `json:"rejected"`
}

// Clean drops control and bidirectional formatting characters, keeping
// newlines and tabs, so that model or GitHub text cannot rewrite a terminal
// or hide what it says.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// oneLine is Clean without newlines.
func oneLine(s string) string {
	return strings.Join(strings.Fields(Clean(s)), " ")
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func lines(f Finding) string {
	if f.LineEnd > f.LineStart {
		return fmt.Sprintf("%d-%d", f.LineStart, f.LineEnd)
	}
	return fmt.Sprint(f.LineStart)
}

// indent prefixes every line of s.
func indent(s, prefix string) string {
	ls := strings.Split(strings.TrimRight(Clean(s), "\n"), "\n")
	for i, l := range ls {
		ls[i] = strings.TrimRight(prefix+l, " ")
	}
	return strings.Join(ls, "\n")
}

// Text writes the report for a terminal.
func Text(w io.Writer, r Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s#%d  %s\n", r.Repo, r.Number, oneLine(r.Title))
	fmt.Fprintf(&b, "%s, head %s, as of %s\n", r.Kind, short(r.HeadSHA), r.ReviewAt.UTC().Format("2006-01-02 15:04 UTC"))
	fmt.Fprintf(&b, "skills %s (set %s)\n", strings.Join(r.Skills, ", "), short(r.SetHash))
	fmt.Fprintf(&b, "%s, %d turns, %s, $%.2f, run %s\n", r.Model, r.Turns, r.Duration, r.CostUSD, r.RunID)
	fmt.Fprintf(&b, "\nSummary\n%s\n", indent(r.Summary, "  "))
	fmt.Fprintf(&b, "\nFindings (%d)\n", len(r.Findings))
	if len(r.Findings) == 0 {
		b.WriteString("  none\n")
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "\n  [%s] %s  %s:%s", f.Severity, f.Rule, oneLine(f.Path), lines(f))
		if f.Symbol != "" {
			fmt.Fprintf(&b, "  (%s)", oneLine(f.Symbol))
		}
		fmt.Fprintf(&b, "\n  %s\n%s\n", oneLine(f.Title), indent(f.Body, "    "))
		for _, e := range f.Evidence {
			fmt.Fprintf(&b, "    - %s: %s\n", oneLine(e.Source), oneLine(e.Detail))
		}
	}
	for _, s := range r.Sections {
		fmt.Fprintf(&b, "\n%s  (%s)\n%s\n", oneLine(s.Title), s.Skill, indent(s.Markdown, "  "))
	}
	if len(r.NotChecked) > 0 {
		b.WriteString("\nNot checked\n")
		for _, n := range r.NotChecked {
			fmt.Fprintf(&b, "  - %s\n", oneLine(n))
		}
	}
	if len(r.Rejected) > 0 {
		fmt.Fprintf(&b, "\nRejected by vidan (%d)\n", len(r.Rejected))
		for _, x := range r.Rejected {
			fmt.Fprintf(&b, "  - %s (%s:%s): %s\n", oneLine(x.Finding.Title), oneLine(x.Finding.Path), lines(x.Finding), x.Reason)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// Markdown writes the report as the pull request comment would read: the
// findings with links to the lines at the reviewed head, then the sections.
func Markdown(w io.Writer, r Report) error {
	var b strings.Builder
	n := len(r.Findings)
	fmt.Fprintf(&b, "Review of %s as of %s: %d finding%s.\n\n", short(r.HeadSHA),
		r.ReviewAt.UTC().Format("2006-01-02 15:04 UTC"), n, map[bool]string{true: "", false: "s"}[n == 1])
	fmt.Fprintf(&b, "%s\n", Clean(r.Summary))
	if n > 0 {
		b.WriteString("\n### Findings\n")
	}
	for _, f := range r.Findings {
		link := fmt.Sprintf("https://github.com/%s/blob/%s/%s#L%d", r.Repo, r.HeadSHA, f.Path, f.LineStart)
		if f.LineEnd > f.LineStart {
			link += fmt.Sprintf("-L%d", f.LineEnd)
		}
		fmt.Fprintf(&b, "\n**%s** `%s` [`%s:%s`](%s): **%s**\n\n%s\n", f.Severity, f.Rule, oneLine(f.Path), lines(f), link,
			oneLine(f.Title), Clean(strings.TrimSpace(f.Body)))
	}
	for _, s := range r.Sections {
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", oneLine(s.Title), Clean(strings.TrimSpace(s.Markdown)))
	}
	_, err := io.WriteString(w, b.String())
	return err
}
