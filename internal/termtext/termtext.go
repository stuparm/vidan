// Package termtext measures, cuts and wraps text by terminal cells. It knows
// the common wide characters (East Asian wide and full-width, emoji) and the
// zero-width ones (combining marks, format characters such as the zero-width
// joiner, variation selectors). Terminals disagree at the edges, so callers
// must not depend on an exact width for correctness: vidan watch places each
// column by absolute position, so that a misjudged width only clips text.
package termtext

import (
	"strings"
	"unicode"
)

// vs16 asks for the emoji presentation of the character before it, which
// terminals draw two cells wide.
const vs16 = '\ufe0f'

// RuneWidth is how many cells r takes: 0, 1 or 2.
func RuneWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case r < 0x20 || (r >= 0x7f && r < 0xa0):
		return 0 // control characters; callers clean them away first
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case wide(r):
		return 2
	}
	return 1
}

// wide reports whether r is drawn two cells wide.
func wide(r rune) bool {
	if r < 0x1100 {
		return false
	}
	for _, rg := range wideRanges {
		if r < rg[0] {
			return false
		}
		if r <= rg[1] {
			return true
		}
	}
	return false
}

// wideRanges are sorted, inclusive ranges of wide characters: East Asian
// wide and full-width, and characters whose default presentation is emoji.
var wideRanges = [][2]rune{
	{0x1100, 0x115F}, {0x231A, 0x231B}, {0x2329, 0x232A}, {0x23E9, 0x23EC}, {0x23F0, 0x23F0},
	{0x23F3, 0x23F3}, {0x25FD, 0x25FE}, {0x2614, 0x2615}, {0x2648, 0x2653}, {0x267F, 0x267F},
	{0x2693, 0x2693}, {0x26A1, 0x26A1}, {0x26AA, 0x26AB}, {0x26BD, 0x26BE}, {0x26C4, 0x26C5},
	{0x26CE, 0x26CE}, {0x26D4, 0x26D4}, {0x26EA, 0x26EA}, {0x26F2, 0x26F3}, {0x26F5, 0x26F5},
	{0x26FA, 0x26FA}, {0x26FD, 0x26FD}, {0x2705, 0x2705}, {0x270A, 0x270B}, {0x2728, 0x2728},
	{0x274C, 0x274C}, {0x274E, 0x274E}, {0x2753, 0x2755}, {0x2757, 0x2757}, {0x2795, 0x2797},
	{0x27B0, 0x27B0}, {0x27BF, 0x27BF}, {0x2B1B, 0x2B1C}, {0x2B50, 0x2B50}, {0x2B55, 0x2B55},
	{0x2E80, 0x303E}, {0x3041, 0x33FF}, {0x3400, 0x4DBF}, {0x4E00, 0x9FFF}, {0xA000, 0xA4CF},
	{0xA960, 0xA97F}, {0xAC00, 0xD7A3}, {0xF900, 0xFAFF}, {0xFE10, 0xFE19}, {0xFE30, 0xFE6F},
	{0xFF00, 0xFF60}, {0xFFE0, 0xFFE6}, {0x16FE0, 0x16FE4}, {0x17000, 0x18CFF}, {0x1B000, 0x1B2FF},
	{0x1F004, 0x1F004}, {0x1F0CF, 0x1F0CF}, {0x1F18E, 0x1F18E}, {0x1F191, 0x1F19A}, {0x1F200, 0x1F2FF},
	{0x1F300, 0x1F64F}, {0x1F680, 0x1F6FF}, {0x1F7E0, 0x1F7EB}, {0x1F90C, 0x1F9FF}, {0x1FA70, 0x1FAFF},
	{0x20000, 0x2FFFD}, {0x30000, 0x3FFFD},
}

// Width is how many cells s takes. A character followed by VS16 counts two.
func Width(s string) int {
	w, prev := 0, 0
	for _, r := range s {
		if r == vs16 && prev == 1 {
			w++
			prev = 2
			continue
		}
		rw := RuneWidth(r)
		w += rw
		if rw > 0 {
			prev = rw
		}
	}
	return w
}

// Clip cuts s to at most max cells, ending a cut text with "…".
func Clip(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if Width(s) <= max {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if r == vs16 {
			rw = 1 // at most: the character before it may turn wide
		}
		if w+rw > max-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return strings.TrimRight(b.String(), " ") + "…"
}

// Pad fills s with spaces to n cells; it never cuts.
func Pad(s string, n int) string {
	if w := Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

// Wrap breaks s into lines of at most width cells, at spaces where it can,
// and keeps its own line breaks. A word longer than a line is split.
func Wrap(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	for _, para := range strings.Split(s, "\n") {
		para = strings.TrimRight(para, " ")
		if para == "" {
			out = append(out, "")
			continue
		}
		// Keep the paragraph's indent on its first line only.
		indent := len(para) - len(strings.TrimLeft(para, " "))
		line, lineW := strings.Repeat(" ", min(indent, width-1)), min(indent, width-1)
		for _, word := range strings.Fields(para) {
			ww := Width(word)
			if lineW > 0 && strings.TrimSpace(line) != "" && lineW+1+ww > width {
				out = append(out, line)
				line, lineW = "", 0
			}
			if strings.TrimSpace(line) != "" {
				line += " "
				lineW++
			}
			for ww > width-lineW && width-lineW > 0 {
				part := splitAt(word, width-lineW)
				out = append(out, line+part)
				word = word[len(part):]
				ww = Width(word)
				line, lineW = "", 0
			}
			line += word
			lineW += ww
		}
		out = append(out, line)
	}
	return out
}

// splitAt returns the longest prefix of s that fits in n cells, at least one
// character.
func splitAt(s string, n int) string {
	w := 0
	for i, r := range s {
		rw := RuneWidth(r)
		if w+rw > n && i > 0 {
			return s[:i]
		}
		w += rw
	}
	return s
}
