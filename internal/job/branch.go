package job

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// branchToken is a placeholder of a fix branch template (config checks it).
var branchToken = regexp.MustCompile(`\{([a-z_][a-z0-9_.]*)(\|[^{}]*)?\}`)

var (
	kebabAcronym = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
	kebabCase    = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	kebabOther   = regexp.MustCompile(`[^a-z0-9]+`)
)

// Kebab writes a name in kebab case with acronyms kept whole:
// ACMEQueueDepthHigh → acme-queue-depth-high; anything but a-z and 0-9
// becomes one dash.
func Kebab(s string) string {
	s = kebabAcronym.ReplaceAllString(s, "$1-$2")
	s = kebabCase.ReplaceAllString(s, "$1-$2")
	return strings.Trim(kebabOther.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// earliest is when the group's first item started, in UTC: a later triage
// of the same firing gets the same branch, and finds what the first pushed.
func (j Job) earliest() time.Time {
	var t time.Time
	for _, it := range j.Items {
		if t.IsZero() || it.OccurredAt.Before(t) {
			t = it.OccurredAt
		}
	}
	return t.UTC()
}

// BranchName fills the fix branch template for the job's group:
// {labels.<name>} of its first item, {group}, each optionally |kebab, and
// {occurred|<layout>}, the earliest item's start in UTC.
func BranchName(tmpl string, j Job) (string, error) {
	return fillBranch(tmpl, j, false)
}

// BranchPattern matches the branch of every firing of the job's group: the
// template with {occurred|<layout>} standing for any time of that layout.
func BranchPattern(tmpl string, j Job) (*regexp.Regexp, error) {
	re, err := fillBranch(tmpl, j, true)
	if err != nil {
		return nil, err
	}
	return regexp.Compile("^" + re + "$")
}

// fillBranch fills tmpl; as a pattern, literal text is quoted and the time
// becomes the layout's shape.
func fillBranch(tmpl string, j Job, pattern bool) (string, error) {
	if len(j.Items) == 0 {
		return "", fmt.Errorf("the job has no items to name a branch after")
	}
	var out strings.Builder
	var errs []string
	last := 0
	for _, m := range branchToken.FindAllStringSubmatchIndex(tmpl, -1) {
		lit := tmpl[last:m[0]]
		if pattern {
			lit = regexp.QuoteMeta(lit)
		}
		out.WriteString(lit)
		last = m[1]
		name, filter := tmpl[m[2]:m[3]], ""
		if m[4] >= 0 {
			filter = strings.TrimPrefix(tmpl[m[4]:m[5]], "|")
		}
		var value string
		switch {
		case name == "occurred":
			if pattern {
				out.WriteString(layoutPattern(filter))
				continue
			}
			value = j.earliest().Format(filter)
		case name == "group":
			value = j.Group
		case strings.HasPrefix(name, "labels."):
			v, ok := j.Items[0].Labels[strings.TrimPrefix(name, "labels.")]
			if !ok || v == "" {
				errs = append(errs, fmt.Sprintf("the item has no label %s", strings.TrimPrefix(name, "labels.")))
			}
			value = v
		default:
			errs = append(errs, fmt.Sprintf("%s is not a branch placeholder", tmpl[m[0]:m[1]]))
		}
		if filter == "kebab" {
			value = Kebab(value)
		}
		if pattern {
			value = regexp.QuoteMeta(value)
		}
		out.WriteString(value)
	}
	tail := tmpl[last:]
	if pattern {
		tail = regexp.QuoteMeta(tail)
	}
	out.WriteString(tail)
	if len(errs) > 0 {
		return "", fmt.Errorf("the branch template %q: %s", tmpl, strings.Join(errs, "; "))
	}
	return out.String(), nil
}

// layoutTokens are the numeric parts of a Go time layout and their shapes.
var layoutTokens = []struct{ token, shape string }{
	{"2006", `\d{4}`}, {"01", `\d\d`}, {"02", `\d\d`}, {"06", `\d\d`}, {"15", `\d\d`}, {"04", `\d\d`}, {"05", `\d\d`},
}

// layoutPattern is a regular expression for any time written with layout.
func layoutPattern(layout string) string {
	var out strings.Builder
	for i := 0; i < len(layout); {
		matched := false
		for _, t := range layoutTokens {
			if strings.HasPrefix(layout[i:], t.token) {
				out.WriteString(t.shape)
				i += len(t.token)
				matched = true
				break
			}
		}
		if !matched {
			out.WriteString(regexp.QuoteMeta(layout[i : i+1]))
			i++
		}
	}
	return out.String()
}
