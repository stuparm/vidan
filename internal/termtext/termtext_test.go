package termtext

import (
	"strings"
	"testing"
)

func TestWidth(t *testing.T) {
	for s, want := range map[string]int{
		"":           0,
		"abc":        3,
		"✓ ✗ ⊘ ◆":    7,
		"日本":         4,
		"👀":          2,
		"⚠\ufe0f":    2, // a narrow character with VS16
		"e\u0301":    1, // a combining accent
		"a\u200db":   2, // a zero-width joiner
		"한국어":        6,
		"✅":          2,
		"│├─┤└┘":     6,
		"\u202eabc":  3, // a bidi override takes no cell
		"x\x1b[31my": 6, // ESC itself takes none; callers clean it first
	} {
		if got := Width(s); got != want {
			t.Errorf("Width(%q) = %d, want %d", s, got, want)
		}
	}
}

func TestClip(t *testing.T) {
	for _, tc := range []struct {
		s    string
		max  int
		want string
	}{
		{"short", 10, "short"},
		{"exactly", 7, "exactly"},
		{"too long text", 8, "too lon…"},
		{"日本語の文", 5, "日本…"},
		{"ab👀cd", 4, "ab…"},
		{"abc", 0, ""},
	} {
		got := Clip(tc.s, tc.max)
		if got != tc.want {
			t.Errorf("Clip(%q, %d) = %q, want %q", tc.s, tc.max, got, tc.want)
		}
		if Width(got) > tc.max {
			t.Errorf("Clip(%q, %d) is %d cells", tc.s, tc.max, Width(got))
		}
	}
}

func TestWrap(t *testing.T) {
	got := Wrap("the quick brown fox jumps\n\n  indented line here\nsupercalifragilistic", 10)
	want := []string{"the quick", "brown fox", "jumps", "", "  indented", "line here", "supercalif", "ragilistic"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Wrap:\n got %q\nwant %q", got, want)
	}
	for _, l := range Wrap(strings.Repeat("日本語 ", 20), 7) {
		if Width(l) > 7 {
			t.Errorf("line %q is %d cells", l, Width(l))
		}
	}
}
