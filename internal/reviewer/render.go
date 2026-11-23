package reviewer

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/stuparm/vidan/internal/event"
)

// Report is a finished review, as vidan saves and prints it: also a review
// that failed or was stopped, with what it got done.
type Report struct {
	RunID string `json:"run_id"`
	// Status is an event.Run* status; ErrorKind and Error say why a run did
	// not succeed.
	Status    string    `json:"status"`
	ErrorKind string    `json:"error_kind,omitempty"`
	Error     string    `json:"error,omitempty"`
	Reviewer  string    `json:"reviewer"` // e.g. "claude", or the daemon's "noop"
	Repo      string    `json:"repo"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	Kind      string    `json:"kind"`
	HeadSHA   string    `json:"head_sha"`
	MergeBase string    `json:"merge_base"`
	ReviewAt  time.Time `json:"review_at"`
	Skills    []string  `json:"skills"`
	SetHash   string    `json:"set_hash"`
	// MinSeverity is the least severe finding shown; empty in runs from
	// before the threshold.
	MinSeverity string       `json:"min_severity,omitempty"`
	Model       string       `json:"model"`
	CLIVersion  string       `json:"cli_version"`
	StartedAt   time.Time    `json:"started_at"`
	DurationMS  int64        `json:"duration_ms"` // the reviewer's, on vidan's clock
	Turns       int          `json:"turns"`
	CostUSD     float64      `json:"cost_usd"`
	Tokens      event.Tokens `json:"tokens"`
	Summary     string       `json:"summary"`
	Findings    []Finding    `json:"findings"`
	Sections    []Section    `json:"sections"`
	NotChecked  []string     `json:"not_checked"`
	Rejected    []Rejected   `json:"rejected"`
}

// Normalize gives a report one form for "none", so that a report read back
// from the journal equals the one recorded: empty lists, never nil, and no
// empty tag lists.
func (r *Report) Normalize() {
	for _, l := range []*[]string{&r.Skills, &r.NotChecked} {
		if *l == nil {
			*l = []string{}
		}
	}
	if r.Findings == nil {
		r.Findings = []Finding{}
	}
	if r.Sections == nil {
		r.Sections = []Section{}
	}
	if r.Rejected == nil {
		r.Rejected = []Rejected{}
	}
	for i := range r.Findings {
		if r.Findings[i].Evidence == nil {
			r.Findings[i].Evidence = []Evidence{}
		}
	}
	for i := range r.Rejected {
		if r.Rejected[i].Finding.Evidence == nil {
			r.Rejected[i].Finding.Evidence = []Evidence{}
		}
	}
	for i := range r.Sections {
		t := &r.Sections[i].Tags
		for _, l := range []*[]string{&t.Services, &t.EntryPoints, &t.Alerts, &t.Tickets} {
			if len(*l) == 0 {
				*l = nil
			}
		}
	}
}

// Duration is how long the reviewer ran, to the second.
func (r Report) Duration() time.Duration {
	return (time.Duration(r.DurationMS) * time.Millisecond).Round(time.Second)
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
	fmt.Fprintf(&b, "%s#%d", r.Repo, r.Number)
	if r.Title != "" {
		fmt.Fprintf(&b, "  %s", oneLine(r.Title))
	}
	b.WriteString("\n")
	// What a run that never reviewed lacks (a daemon's noop run, a session
	// that never started) is left out.
	var what []string
	if r.Kind != "" {
		what = append(what, r.Kind)
	}
	what = append(what, "head "+short(r.HeadSHA))
	if !r.ReviewAt.IsZero() {
		what = append(what, "as of "+r.ReviewAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	fmt.Fprintf(&b, "%s\n", strings.Join(what, ", "))
	if len(r.Skills) > 0 {
		fmt.Fprintf(&b, "skills %s (set %s)", strings.Join(r.Skills, ", "), short(r.SetHash))
		if r.MinSeverity != "" {
			fmt.Fprintf(&b, ", findings %s and worse", oneLine(r.MinSeverity))
		}
		b.WriteString("\n")
	}
	if r.Model != "" {
		fmt.Fprintf(&b, "%s, %d turns, %s, $%.2f, run %s\n", oneLine(r.Model), r.Turns, r.Duration(), r.CostUSD, r.RunID)
	} else {
		fmt.Fprintf(&b, "reviewer %s, run %s\n", oneLine(r.Reviewer), r.RunID)
	}
	if r.Status != event.RunSucceeded {
		fmt.Fprintf(&b, "\n%s\n", oneLine(statusLine(r)))
	}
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
		fmt.Fprintf(&b, "\n%s  (%s)\n%s\n", oneLine(s.Title), oneLine(s.Skill), indent(s.Markdown, "  "))
	}
	if len(r.NotChecked) > 0 {
		b.WriteString("\nNot checked\n")
		for _, n := range r.NotChecked {
			fmt.Fprintf(&b, "  - %s\n", oneLine(n))
		}
	}
	// Findings below the threshold are left out on purpose: one line says how
	// many. The ones vidan could not accept are listed.
	var left int
	var invalid []Rejected
	for _, x := range r.Rejected {
		if x.Reason == ReasonBelowThreshold {
			left++
		} else {
			invalid = append(invalid, x)
		}
	}
	if left > 0 {
		fmt.Fprintf(&b, "\n%d finding%s below %s left out (--output json lists them)\n", left,
			map[bool]string{true: "", false: "s"}[left == 1], oneLine(r.MinSeverity))
	}
	if len(invalid) > 0 {
		fmt.Fprintf(&b, "\nRejected by vidan (%d)\n", len(invalid))
		for _, x := range invalid {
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
	if r.Status != event.RunSucceeded {
		fmt.Fprintf(&b, "**%s**\n\n", oneLine(statusLine(r)))
	}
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

// statusLine says how a run that did not succeed ended.
func statusLine(r Report) string {
	if r.Status == "" {
		return "status running: the run has not finished"
	}
	line := "status " + r.Status
	if r.ErrorKind != "" {
		line += " (" + r.ErrorKind + ")"
	}
	if r.Error != "" {
		line += ": " + r.Error
	}
	return line
}
