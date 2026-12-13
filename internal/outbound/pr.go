package outbound

import (
	"regexp"
	"strings"
)

var (
	// generatedLine is the attribution a session adds to a body by habit;
	// the configured footer carries it.
	generatedLine = regexp.MustCompile(`\n*🤖 Generated with \[[^\]\n]*\]\([^)\n]*\)\s*$`)
	htmlTag       = regexp.MustCompile(`</?([A-Za-z][A-Za-z0-9-]*)\b[^<>]*>`)
	keptTag       = regexp.MustCompile(`^</?(details|summary)>$|^<details open>$`)
	mention       = regexp.MustCompile("(^|[^\\w@/.`-])@([A-Za-z0-9][A-Za-z0-9-]*(?:/[A-Za-z0-9._-]+)?)")
)

// PRBody makes a pull request's text safe to publish under the user's
// name:
//   - normalized as Chat does; every strip prefix (a local path) removed,
//     code included; a trailing "Generated with" line dropped;
//   - outside code: HTML other than <details> and <summary> shown as text,
//     an image turned into a link, a mention (@user, @org/team) put in code
//     (no one is notified), a link kept only when it is https to one of
//     linkHosts (any other in code).
func PRBody(text string, linkHosts, strip []string) string {
	text = normalize(text)
	for _, p := range strip {
		if p = strings.TrimRight(p, "/"); p != "" {
			text = strings.ReplaceAll(strings.ReplaceAll(text, p+"/", ""), p, "")
		}
	}
	text = generatedLine.ReplaceAllString(strings.TrimRight(text, " \n"), "")
	text = outsideCode(text, func(s string) string {
		s = htmlTag.ReplaceAllStringFunc(s, func(m string) string {
			if keptTag.MatchString(strings.ToLower(m)) {
				return m
			}
			return strings.ReplaceAll(m, "<", "&lt;")
		})
		s = mention.ReplaceAllString(s, "$1`@$2`")
		return links(s, linkHosts)
	})
	return strings.TrimSpace(text)
}

// PRTitle is a pull request's title: one line of at most 200 characters,
// without the strip prefixes.
func PRTitle(title string, strip []string) string {
	title = normalize(title)
	for _, p := range strip {
		if p = strings.TrimRight(p, "/"); p != "" {
			title = strings.ReplaceAll(strings.ReplaceAll(title, p+"/", ""), p, "")
		}
	}
	title = strings.Join(strings.Fields(title), " ")
	if r := []rune(title); len(r) > 200 {
		title = string(r[:200])
	}
	return title
}
