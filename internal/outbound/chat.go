package outbound

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ChatCutNotice ends a chat text that did not fit.
const ChatCutNotice = "\n\n_The rest of this message did not fit._"

var (
	// The chat's own markup: a mention, a broadcast, a channel, a link with
	// a label, a bare link in angle brackets.
	angleMention = regexp.MustCompile(`<([@#!])([^<>\n]*)>`)
	angleLink    = regexp.MustCompile(`<((?:https?|mailto):[^<>|\s]+)(?:\|([^<>\n]*))?>`)
	mdLink       = regexp.MustCompile(`!?\[([^\]\n]*)\]\(([^()\s]+)\)`)
	bareLink     = regexp.MustCompile(`(?i)\b(?:https?://|mailto:|www\.)[^\s<>()\x60\x00]+`)
)

// Chat makes text safe to post in a chat as the user, and easy for a model
// to retype byte for byte:
//   - control and invisible formatting characters are dropped, line
//     separators become line breaks, and every other kind of space (a tab, a
//     no-break space) a plain space;
//   - the chat's angle-bracket markup (<@U1>, <!here>, <#C1|name>,
//     <url|label>) is rewritten as plain text everywhere, code included, so
//     it can neither mention nor link;
//   - outside code, a link (Markdown, bare, www., mailto:) is kept only when
//     it is https to one of linkHosts, by its parsed host, without a user;
//     any other is put in code, where no client links or previews it;
//   - outside code, a mention (@name, after a space or punctuation, so not
//     an address) is put in code: where the text lands may be a tracker
//     that notifies anyone named so;
//   - the text is cut to max characters, saying so.
func Chat(text string, linkHosts []string, max int) string {
	text = normalize(text)
	text = angleLink.ReplaceAllStringFunc(text, func(m string) string {
		s := angleLink.FindStringSubmatch(m)
		if s[2] != "" {
			return s[2] + " (" + s[1] + ")"
		}
		return s[1]
	})
	text = angleMention.ReplaceAllStringFunc(text, func(m string) string {
		s := angleMention.FindStringSubmatch(m)
		inner := s[2]
		if name, label, ok := strings.Cut(inner, "|"); ok {
			if label != "" {
				inner = label
			} else {
				inner = name
			}
		}
		if s[1] == "!" {
			return "@" + inner
		}
		return s[1] + inner
	})
	text = outsideCode(text, func(s string) string { return links(s, linkHosts) }) // and mentions
	return cutRunes(text, max)
}

// bareMention is @name at the start or after a character that cannot end a
// word or a backtick (so neither an address nor code); after another @ too,
// since @@name mentions name.
var bareMention = regexp.MustCompile("(^|[^\\w`])@([A-Za-z0-9_](?:[\\w.-]*[A-Za-z0-9_])?)")

// mentions puts every bare mention in s in code.
func mentions(s string) string {
	return bareMention.ReplaceAllString(s, "${1}`@${2}`")
}

// normalize drops control (but line breaks) and formatting characters,
// turns line and paragraph separators and \r\n into \n, and every other
// space into ' '.
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == ' ' || r == ' ':
			return '\n'
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

// outsideCode applies f to the parts of s outside fenced code blocks and
// inline code spans.
func outsideCode(s string, f func(string) string) string {
	var b strings.Builder
	parts := strings.Split(s, "```")
	for i, part := range parts {
		if i > 0 {
			b.WriteString("```")
		}
		if i%2 == 1 {
			b.WriteString(part) // inside a fence
			continue
		}
		spans := strings.Split(part, "`")
		for j, span := range spans {
			if j > 0 {
				b.WriteString("`")
			}
			if j%2 == 1 && j < len(spans)-1 {
				b.WriteString(span) // inside an inline span
				continue
			}
			b.WriteString(f(span))
		}
	}
	return b.String()
}

// links keeps the links to linkHosts and puts every other in code, then
// puts the mentions in code: in the text and in a link's label, never in a
// link itself (a kept URL may hold an @).
func links(s string, linkHosts []string) string {
	var kept []string
	keep := func(text string) string {
		kept = append(kept, text)
		return "\x00" + strings.Repeat("\x01", len(kept)) + "\x00"
	}
	s = mdLink.ReplaceAllStringFunc(s, func(m string) string {
		sub := mdLink.FindStringSubmatch(m)
		if allowed(sub[2], linkHosts) {
			return keep("[" + mentions(sub[1]) + "](" + sub[2] + ")")
		}
		return keep(mentions(sub[1]) + " (`" + sub[2] + "`)")
	})
	s = bareLink.ReplaceAllStringFunc(s, func(m string) string {
		trail := ""
		for strings.ContainsAny(m[len(m)-1:], ".,;:!?'\"") {
			trail = m[len(m)-1:] + trail
			m = m[:len(m)-1]
		}
		if allowed(m, linkHosts) {
			return keep(m) + trail
		}
		return keep("`"+m+"`") + trail
	})
	s = mentions(s)
	for i := len(kept); i >= 1; i-- {
		s = strings.Replace(s, "\x00"+strings.Repeat("\x01", i)+"\x00", kept[i-1], 1)
	}
	return s
}

// allowed reports whether raw is an https link, without a user, to one of
// hosts.
func allowed(raw string, hosts []string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return false
	}
	return slices.Contains(hosts, strings.ToLower(u.Hostname()))
}

// cutRunes cuts s to at most max characters, at a line when it can, closing
// an open code fence, and ends it with ChatCutNotice.
func cutRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	room := max - utf8.RuneCountInString(ChatCutNotice) - len("\n```")
	if room < 0 {
		room = 0
	}
	cut := string([]rune(s)[:room])
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i]
	}
	if strings.Count(cut, "```")%2 == 1 {
		cut += "\n```"
	}
	return cut + ChatCutNotice
}
