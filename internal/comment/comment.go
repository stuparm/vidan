// Package comment builds the pull request comment that carries a review: the
// one thing vidan writes to GitHub.
//
// The comment is posted under a person's account, and much of its text was
// written by the reviewer, which read text from the pull request: so the
// reviewer's text is made inert before it is put together. No @ mention, team
// ping or bot command; no image, raw HTML, entity or link of its own; no
// reference into another repository; no line that starts like a slash
// command. vidan's own parts (the header, the links to the findings' lines,
// the marker) are added after that, from vidan's values.
package comment

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/outbound"
	"github.com/stuparm/vidan/internal/reviewer"
)

// DefaultHeader is the comment's first line when review.comment_header is
// not set. {head} is the reviewed head, its first 10 characters.
const DefaultHeader = "automated review of {head}"

// MaxBytes bounds a comment's body, under GitHub's 65,536 characters.
const MaxBytes = 65_000

// joiner is U+2060 WORD JOINER: invisible, and it breaks every pattern GitHub
// links (a mention, an autolink, a reference).
const joiner = "⁠"

var (
	// headerText is what a header template may hold: letters, digits,
	// spaces, parentheses and hyphens, and the {head} placeholder. No
	// character that can start a link, a mention, a reference, an image,
	// HTML, an entity or emphasis, so no template can carry one.
	headerText = regexp.MustCompile(`^[A-Za-z0-9 ()-]*(\{head\}[A-Za-z0-9 ()-]*)*$`)

	mdLink    = regexp.MustCompile(`\[([^\]\n]*)\]\([^)\n]*\)`)
	refDef    = regexp.MustCompile(`(?m)^(\s{0,3}\[[^\]\n]+\])(:)`)
	scheme    = regexp.MustCompile(`(?i)\b(https?|ftp|mailto)(:)`)
	www       = regexp.MustCompile(`(?i)\b(www)(\.)`)
	crossRef  = regexp.MustCompile(`\b([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+)(#)([0-9]+)`)
	slashLine = regexp.MustCompile(`(?m)^(\s*)/`)

	runIDText = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	shaText   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	markerRE  = regexp.MustCompile(`^<!-- automated-review run=([A-Za-z0-9._-]+) head=([0-9a-f]{40}) -->$`)
)

// ValidateHeader checks a header template: one line of 1 to 120 characters,
// only letters, digits, spaces, parentheses and hyphens, and {head}.
func ValidateHeader(tmpl string) error {
	switch {
	case strings.TrimSpace(tmpl) == "":
		return errors.New("is empty")
	case len(tmpl) > 120:
		return fmt.Errorf("is %d characters long, over 120", len(tmpl))
	case !headerText.MatchString(tmpl):
		return errors.New("may hold only letters, digits, spaces, parentheses, hyphens and {head}")
	}
	if w, found := outbound.Forbidden(tmpl); found {
		return fmt.Errorf("holds %q, which vidan never writes", w)
	}
	return nil
}

// Sanitize makes the reviewer's text inert for a comment, after removing
// control and format characters (reviewer.Clean). The word joiner it puts in
// is a format character too, so nothing may Clean the result again.
func Sanitize(s string) string {
	s = reviewer.Clean(s)
	// A link of the reviewer's own keeps its text only.
	s = mdLink.ReplaceAllString(s, "$1")
	s = strings.NewReplacer(
		"&", "&"+joiner, // no entity, such as &#64; for an at sign
		"<", "<"+joiner, // no raw HTML, comment or autolink
		"@", "@"+joiner, // no mention, team ping or email link
		"![", "!"+joiner+"[", // no image
	).Replace(s)
	s = refDef.ReplaceAllString(s, "$1"+joiner+"$2")
	s = scheme.ReplaceAllString(s, "$1"+joiner+"$2")
	s = www.ReplaceAllString(s, "$1"+joiner+"$2")
	s = crossRef.ReplaceAllString(s, "$1$2"+joiner+"$3")
	return slashLine.ReplaceAllString(s, "$1"+joiner+"/")
}

// Marker is the comment's last line: which run and head it carries. It is
// hidden when GitHub renders the comment.
func Marker(runID, head string) (string, error) {
	if !runIDText.MatchString(runID) || !shaText.MatchString(head) {
		return "", fmt.Errorf("run %q or head %q cannot go in a marker", runID, head)
	}
	return "<!-- automated-review run=" + runID + " head=" + head + " -->", nil
}

// ParseMarker reads the marker on a comment's last line. Only the last line
// counts, so a marker quoted inside a review does not.
func ParseMarker(body string) (runID, head string, ok bool) {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	m := markerRE.FindStringSubmatch(strings.TrimSpace(lines[len(lines)-1]))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// Body is the comment that carries the report, as posted and as
// `--output markdown` prints it, and whether it was cut to fit MaxBytes. The
// header is a template (ValidateHeader); its {head} becomes the head's first
// 10 characters.
func Body(r reviewer.Report, header string) (string, bool, error) {
	if err := ValidateHeader(header); err != nil {
		return "", false, fmt.Errorf("comment header %q %w", header, err)
	}
	marker, err := Marker(r.RunID, r.HeadSHA)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n", strings.ReplaceAll(header, "{head}", r.HeadSHA[:10]))
	if r.Status != event.RunSucceeded {
		fmt.Fprintf(&b, "**%s**\n\n", Sanitize(statusLine(r)))
	}
	if s := strings.TrimSpace(Sanitize(r.Summary)); s != "" {
		fmt.Fprintf(&b, "%s\n\n", s)
	}
	switch n := len(r.Findings); n {
	case 0:
		b.WriteString("No findings.\n")
	case 1:
		b.WriteString("**1 finding**\n")
	default:
		fmt.Fprintf(&b, "**%d findings**\n", n)
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "\n**%s** `%s` [`%s`](%s): **%s**\n\n%s\n", f.Severity, f.Rule, codeSpan(f.Path+":"+lines(f)),
			lineURL(r.Repo, r.HeadSHA, f), Sanitize(oneLine(f.Title)), strings.TrimSpace(Sanitize(f.Body)))
	}
	for _, s := range r.Sections {
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", Sanitize(oneLine(s.Title)), strings.TrimSpace(Sanitize(s.Markdown)))
	}
	if len(r.NotChecked) > 0 {
		b.WriteString("\n**Not checked**\n\n")
		for _, n := range r.NotChecked {
			fmt.Fprintf(&b, "- %s\n", Sanitize(oneLine(n)))
		}
	}
	if left := belowThreshold(r); left > 0 {
		fmt.Fprintf(&b, "\n%d finding%s below %s left out.\n", left, map[bool]string{true: "", false: "s"}[left == 1], r.MinSeverity)
	}
	body, cut := fit(b.String(), MaxBytes-len(marker)-2) // the marker on its own line
	return body + "\n" + marker + "\n", cut, nil
}

// cutNotice ends a body that did not fit.
const cutNotice = "\n\n_The rest of this review did not fit in a comment._\n"

// fit cuts body to at most limit bytes, at a line when it can, closing an
// open code fence, and says so at the end.
func fit(body string, limit int) (string, bool) {
	if len(body) <= limit {
		return body, false
	}
	room := limit - len(cutNotice) - len("```\n")
	cut := body[:room]
	for !utf8Start(body, len(cut)) {
		cut = cut[:len(cut)-1]
	}
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	if strings.Count("\n"+cut, "\n```")%2 == 1 {
		cut += "```\n"
	}
	return cut + cutNotice, true
}

// utf8Start reports whether byte i of s starts a character (or is its end).
func utf8Start(s string, i int) bool {
	return i >= len(s) || s[i]&0xC0 != 0x80
}

func belowThreshold(r reviewer.Report) int {
	n := 0
	for _, x := range r.Rejected {
		if x.Reason == reviewer.ReasonBelowThreshold {
			n++
		}
	}
	return n
}

// lineURL links a finding's lines at the reviewed head, each path segment
// escaped, so a path cannot leave the link.
func lineURL(repo, head string, f reviewer.Finding) string {
	segs := strings.Split(f.Path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := fmt.Sprintf("https://github.com/%s/blob/%s/%s#L%d", repo, head, strings.Join(segs, "/"), f.LineStart)
	if f.LineEnd > f.LineStart {
		u += fmt.Sprintf("-L%d", f.LineEnd)
	}
	return u
}

// codeSpan makes s safe inside single backticks.
func codeSpan(s string) string {
	return strings.ReplaceAll(oneLine(s), "`", "'")
}

func lines(f reviewer.Finding) string {
	if f.LineEnd > f.LineStart {
		return fmt.Sprintf("%d-%d", f.LineStart, f.LineEnd)
	}
	return fmt.Sprint(f.LineStart)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(reviewer.Clean(s)), " ")
}

func statusLine(r reviewer.Report) string {
	line := "status " + r.Status
	if r.ErrorKind != "" {
		line += " (" + r.ErrorKind + ")"
	}
	if r.Error != "" {
		line += ": " + r.Error
	}
	return line
}
