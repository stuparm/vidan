package watch

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/termtext"
)

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func TestParseKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []Key
	}{
		"letters":      {"jkq", []Key{{Kind: KeyRune, Rune: 'j'}, {Kind: KeyRune, Rune: 'k'}, {Kind: KeyRune, Rune: 'q'}}},
		"arrows":       {"\x1b[A\x1b[B\x1bOC\x1b[D", []Key{{Kind: KeyUp}, {Kind: KeyDown}, {Kind: KeyRight}, {Kind: KeyLeft}}},
		"pages":        {"\x1b[5~\x1b[6~\x1b[1~\x1b[4~", []Key{{Kind: KeyPageUp}, {Kind: KeyPageDown}, {Kind: KeyHome}, {Kind: KeyEnd}}},
		"lone esc":     {"\x1b", []Key{{Kind: KeyEsc}}},
		"enter":        {"\r", []Key{{Kind: KeyEnter}}},
		"ctrl-c":       {"\x03", []Key{{Kind: KeyCtrlC}}},
		"click":        {"\x1b[<0;10;4M", []Key{{Kind: KeyMouse, Mouse: Mouse{Button: 0, X: 10, Y: 4, Press: true}}}},
		"release":      {"\x1b[<0;10;4m", []Key{{Kind: KeyMouse, Mouse: Mouse{Button: 0, X: 10, Y: 4}}}},
		"wheel":        {"\x1b[<65;1;1M", []Key{{Kind: KeyMouse, Mouse: Mouse{Button: 65, X: 1, Y: 1, Press: true}}}},
		"focus events": {"\x1b[I\x1b[Oj", []Key{{Kind: KeyRune, Rune: 'j'}}},
		"incomplete":   {"j\x1b[<0;1", []Key{{Kind: KeyRune, Rune: 'j'}}},
		"utf-8":        {"ž", []Key{{Kind: KeyRune, Rune: 'ž'}}},
		"alt-j":        {"\x1bj", []Key{{Kind: KeyRune, Rune: 'j'}}},
	} {
		t.Run(name, func(t *testing.T) {
			got := ParseKeys([]byte(tc.in))
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("ParseKeys(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func items(n int) []inbox.Item {
	var out []inbox.Item
	for i := range n {
		out = append(out, inbox.Item{ID: fmt.Sprintf("n%d", i), Kind: "review.posted", Title: fmt.Sprintf("item %d", i),
			URL: "https://example.com/" + fmt.Sprint(i), At: now.Add(-time.Duration(i) * time.Hour)})
	}
	return out
}

func model(n, w, h int) *Model {
	m := &Model{Width: w, Height: h, Now: now}
	m.SetItems(items(n))
	return m
}

func text(lines []Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Left
		if l.Right != "" {
			out[i] += " | " + l.Right
		}
	}
	return out
}

func TestDrawList(t *testing.T) {
	m := model(3, 43, 6)
	m.Items[1].Kind, m.Items[1].Title = "ticket.noted", "TIC-42 answered · logs status, a long title here"
	got := text(m.Draw())
	want := []string{
		"├─ vidan · 3 ─────────────────────────────┤",
		"  ✓  item 0 | now",
		"  ◆  TIC-42 answered · logs status, a… | 1h",
		"  ✓  item 2 | 2h",
		"",
		"└── ↑↓ · ↵ open · o link · d clear ───────┘",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("draw:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i, l := range m.Draw() {
		if termtext.Width(l.Left) > m.Width {
			t.Errorf("row %d is %d cells", i, termtext.Width(l.Left))
		}
		if l.Right != "" && termtext.Width(l.Left)+1+termtext.Width(l.Right)+1 > m.Width {
			t.Errorf("row %d: the title runs into the age", i)
		}
	}
	if !m.Draw()[1].Reverse || m.Draw()[2].Reverse {
		t.Error("the first item is not the only selected one")
	}
}

func TestDrawSmallAndEmpty(t *testing.T) {
	if got := text((&Model{Width: 10, Height: 2}).Draw()); got[0] != "vidan: pa…" {
		t.Errorf("too small: %q", got)
	}
	got := text(model(0, 30, 4).Draw())
	if got[1] != "  inbox is empty" || !strings.HasPrefix(got[3], "└── ↵ o d q") {
		t.Errorf("empty, narrow: %q", got)
	}
}

func TestSymbols(t *testing.T) {
	s := Symbols{"ticket.answered": "👀", "review.failed": "!"}
	if s.Of("ticket.answered") != "👀" || s.Of("review.failed") != "!" || s.Of("review.posted") != "✓" || s.Of("other") != FallbackSymbol {
		t.Error("symbol resolution")
	}
	m := model(1, 30, 3)
	m.Symbols = s
	m.Items[0].Kind = "ticket.answered"
	if l := m.Draw()[1].Left; !strings.HasPrefix(l, "  👀 item 0") {
		t.Errorf("a wide symbol fills the two-cell slot: %q", l)
	}
}

// TestVerdictSymbols: a pipeline's answered line, and a verdict's own line,
// show the verdict's symbol from the pipeline's verdicts; without one the
// kind's symbol stays, and a symbol configured for the kind wins.
func TestVerdictSymbols(t *testing.T) {
	m := model(5, 40, 7)
	m.Verdicts = Verdicts{"core": {"impact": "R", "noise": "🟢"}, "tickets": {"bug": "B"}}
	m.Symbols = Symbols{"tickets.answered": "👀"}
	set := func(i int, kind, pipeline, verdict string) {
		m.Items[i].Kind, m.Items[i].Pipeline, m.Items[i].Verdict = kind, pipeline, verdict
	}
	set(0, "core.answered", "core", "impact")
	set(1, "core.noise", "core", "noise")
	set(2, "core.answered", "core", "unlisted")
	set(3, "other.answered", "other", "impact")
	set(4, "tickets.answered", "tickets", "bug")
	got := text(m.Draw())
	for i, want := range []string{"R ", "🟢", "✓ ", "✓ ", "👀"} {
		if !strings.HasPrefix(got[i+1], "  "+want) {
			t.Errorf("line %d: %q, want the symbol %q", i, got[i+1], want)
		}
	}
}

func TestMoveAndScroll(t *testing.T) {
	m := model(10, 40, 5) // three rows of items
	for range 4 {
		m.Update(Key{Kind: KeyDown})
	}
	if m.Selected != 4 || m.Top != 2 {
		t.Errorf("after 4 down: selected %d top %d", m.Selected, m.Top)
	}
	m.Update(Key{Kind: KeyRune, Rune: 'G'})
	if m.Selected != 9 || m.Top != 7 {
		t.Errorf("end: selected %d top %d", m.Selected, m.Top)
	}
	m.Update(Key{Kind: KeyDown})
	if m.Selected != 9 {
		t.Error("moved past the end")
	}
	m.Update(Key{Kind: KeyHome})
	if m.Selected != 0 || m.Top != 0 {
		t.Errorf("home: selected %d top %d", m.Selected, m.Top)
	}
}

func TestSelectionFollowsItsNotification(t *testing.T) {
	m := model(5, 40, 10)
	m.Update(Key{Kind: KeyDown})
	m.Update(Key{Kind: KeyDown}) // n2
	// A new notification arrives on top: the selection stays on n2.
	m.SetItems(append([]inbox.Item{{ID: "new", Title: "new", At: now}}, items(5)...))
	if m.Items[m.Selected].ID != "n2" {
		t.Errorf("selected %s, want n2", m.Items[m.Selected].ID)
	}
	// n2 is cleared: the selection stays at its place.
	rest := append([]inbox.Item{{ID: "new", Title: "new", At: now}}, items(5)...)
	rest = append(rest[:3], rest[4:]...)
	m.SetItems(rest)
	if m.Selected != 3 || m.Items[m.Selected].ID != "n3" {
		t.Errorf("after clearing: selected %d (%s)", m.Selected, m.Items[m.Selected].ID)
	}
	m.SetItems(nil)
	if m.Selected != 0 {
		t.Errorf("empty: selected %d", m.Selected)
	}
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'd'}); cmd.Kind != CmdNone {
		t.Errorf("clear on an empty inbox: %v", cmd)
	}
}

func TestCommands(t *testing.T) {
	m := model(2, 40, 10)
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'o'}); cmd.Kind != CmdOpen || cmd.URL != "https://example.com/0" {
		t.Errorf("o: %+v", cmd)
	}
	m.Items[0].URL = ""
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'o'}); cmd.Kind != CmdNone || m.Flash != "no link" {
		t.Errorf("o without a link: %+v, flash %q", cmd, m.Flash)
	}
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'd'}); cmd.Kind != CmdDismiss || cmd.Item.ID != "n0" {
		t.Errorf("d: %+v", cmd)
	}
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'q'}); cmd.Kind != CmdQuit {
		t.Errorf("q: %+v", cmd)
	}
	if cmd := m.Update(Key{Kind: KeyCtrlC}); cmd.Kind != CmdQuit {
		t.Errorf("ctrl-c: %+v", cmd)
	}
}

func TestDetail(t *testing.T) {
	m := model(2, 30, 6)
	m.Items[0].RunID = "run1"
	m.Items[0].Body = "line one\nline two\nline three\nline four\nline five"
	cmd := m.Update(Key{Kind: KeyEnter})
	if cmd.Kind != CmdDetail || m.View != ViewDetail || !m.Detail.Loading {
		t.Fatalf("enter: %+v, view %v, loading %v", cmd, m.View, m.Detail.Loading)
	}
	got := text(m.Draw())
	if !strings.HasPrefix(got[0], "├─ ✓ review.posted · now ") || !strings.HasPrefix(got[5], "└── c o d q") {
		t.Errorf("detail frame: %q", got)
	}
	// While the review loads, c copies what is shown, without "loading…".
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'c'}); cmd.Kind != CmdCopy || !strings.HasPrefix(cmd.Text, m.Items[0].Title) || strings.Contains(cmd.Text, "loading") {
		t.Errorf("c while loading: %+v", cmd)
	}
	m.SetDetail("other", "not this one")
	m.SetDetail("n0", "the review\n"+strings.Repeat("more\n", 20))
	if m.Detail.Loading || !strings.HasPrefix(m.Detail.Text, "the review") {
		t.Error("detail text not set")
	}
	m.Update(Key{Kind: KeyEnd})
	m.Draw()
	if m.Detail.Scroll == 0 || m.Detail.Scroll > 20 {
		t.Errorf("scroll after end: %d", m.Detail.Scroll)
	}
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'o'}); cmd.Kind != CmdOpen {
		t.Errorf("o in detail: %+v", cmd)
	}
	// c copies the text unwrapped (a path longer than the pane stays on one
	// line) and without control characters.
	long := "Report: /Users/someone/.local/state/vidan/runs/20261209T191744Z-a-long-run-name/report.md"
	m.SetDetail("n0", "the \x1b[31mreview\n"+long)
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'c'}); cmd.Kind != CmdCopy || cmd.Text != "the [31mreview\n"+long {
		t.Errorf("c in detail: %+v", cmd)
	}
	if m.View != ViewDetail {
		t.Error("c left the detail")
	}
	m.Update(Key{Kind: KeyEsc})
	if m.View != ViewList {
		t.Error("esc did not go back")
	}
	m.Update(Key{Kind: KeyEnter})
	if cmd := m.Update(Key{Kind: KeyRune, Rune: 'd'}); cmd.Kind != CmdDismiss || m.View != ViewList {
		t.Errorf("d in detail: %+v, view %v", cmd, m.View)
	}
}

func TestMouse(t *testing.T) {
	m := model(5, 40, 10)
	click := func(y int, after time.Duration) Cmd {
		m.Now = m.Now.Add(after)
		return m.Update(Key{Kind: KeyMouse, Mouse: Mouse{Button: ButtonLeft, X: 5, Y: y, Press: true}})
	}
	if cmd := click(4, time.Second); cmd.Kind != CmdNone || m.Selected != 2 {
		t.Errorf("click on row 4: %+v, selected %d", cmd, m.Selected)
	}
	if cmd := m.Update(Key{Kind: KeyMouse, Mouse: Mouse{Button: ButtonLeft, X: 5, Y: 4}}); cmd.Kind != CmdNone {
		t.Errorf("a release did something: %+v", cmd)
	}
	// A slow second click (the one that focuses a tmux pane) only selects.
	if cmd := click(4, time.Second); cmd.Kind != CmdNone {
		t.Errorf("a slow second click opened: %+v", cmd)
	}
	if cmd := click(4, 200*time.Millisecond); cmd.Kind != CmdDetail || cmd.Item.ID != "n2" {
		t.Errorf("double click: %+v", cmd)
	}
	m.Update(Key{Kind: KeyRune, Rune: 'q'})
	if m.View != ViewList {
		t.Fatal("q did not go back")
	}
	// A double click across two rows is two clicks.
	click(3, time.Second)
	if cmd := click(4, 100*time.Millisecond); cmd.Kind != CmdNone || m.Selected != 2 {
		t.Errorf("clicks on two rows: %+v, selected %d", cmd, m.Selected)
	}
	for _, y := range []int{1, 10, 9} { // header, footer, below the last item
		if cmd := click(y, time.Second); cmd.Kind != CmdNone || m.Selected != 2 {
			t.Errorf("click on row %d: %+v, selected %d", y, cmd, m.Selected)
		}
	}
	m.Update(Key{Kind: KeyMouse, Mouse: Mouse{Button: ButtonWheelDown, Press: true}})
	if m.Selected != 3 {
		t.Errorf("wheel down: selected %d", m.Selected)
	}
	m.Update(Key{Kind: KeyMouse, Mouse: Mouse{Button: ButtonLeft | 32, X: 5, Y: 2, Press: true}})
	if m.Selected != 3 {
		t.Error("a drag selected")
	}
}

func TestParserAcrossReads(t *testing.T) {
	var p Parser
	if got := p.Feed([]byte("j\x1b[")); fmt.Sprint(got) != fmt.Sprint([]Key{{Kind: KeyRune, Rune: 'j'}}) {
		t.Errorf("first read: %v", got)
	}
	if got := p.Feed([]byte("B")); fmt.Sprint(got) != fmt.Sprint([]Key{{Kind: KeyDown}}) {
		t.Errorf("a sequence cut by a read: %v", got)
	}
	// Pasted text is dropped, also across reads and with the markers cut.
	if got := p.Feed([]byte("k\x1b[200~dd x")); fmt.Sprint(got) != fmt.Sprint([]Key{{Kind: KeyRune, Rune: 'k'}}) {
		t.Errorf("paste start: %v", got)
	}
	if got := p.Feed([]byte("ddd\x1b[20")); len(got) != 0 {
		t.Errorf("pasting: %v", got)
	}
	if got := p.Feed([]byte("1~q")); fmt.Sprint(got) != fmt.Sprint([]Key{{Kind: KeyRune, Rune: 'q'}}) {
		t.Errorf("after the paste: %v", got)
	}
}

func TestAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "now", 5 * time.Minute: "5m", 3 * time.Hour: "3h", 50 * time.Hour: "2d", 200 * 24 * time.Hour: "28w",
	} {
		if got := Age(d); got != want {
			t.Errorf("Age(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestRender(t *testing.T) {
	var b bytes.Buffer
	render(&b, []Line{{Left: "├─┤"}, {Left: "  ✓  item", Right: "3m", Reverse: true}}, 12)
	out := b.String()
	for _, want := range []string{"\x1b[1;1H\x1b[2K├─┤", "\x1b[2;1H\x1b[2K\x1b[7m  ✓  item   \x1b[10G3m\x1b[0m"} {
		if !strings.Contains(out, want) {
			t.Errorf("render %q lacks %q", out, want)
		}
	}
}

func TestFallbackTextIsCleanedWhenDrawn(t *testing.T) {
	m := model(1, 40, 8)
	m.Items[0].Body = "evil \x1b]52;c;ZXZpbA==\x07 body"
	m.Update(Key{Kind: KeyEnter})
	for _, l := range m.Draw() {
		if strings.ContainsAny(l.Left, "\x1b\x07") {
			t.Errorf("control characters reached the screen: %q", l.Left)
		}
	}
}
