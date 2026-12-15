// Package watch is vidan watch: a terminal view of vidan's inbox that stays
// open, follows the journal live, opens what a notification leads to and
// clears it. The model and drawing here are pure functions of the state and
// the terminal's size; run.go owns the terminal.
package watch

import (
	"fmt"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/termtext"
)

// DefaultSymbols are the symbols of vidan's own kinds; a kind without one
// shows FallbackSymbol. The configuration overrides them.
var DefaultSymbols = map[string]string{
	inbox.KindReviewPosted:   "✓",
	inbox.KindReviewDone:     "✓",
	inbox.KindReviewFailed:   "✗",
	inbox.KindPostFailed:     "✗",
	inbox.KindReviewsHalted:  "⊘",
	inbox.KindReviewsBlocked: "⊘",
	inbox.KindVidan:          "!",
	inbox.KindSourcesFailing: "✗",
	inbox.KindReviewAsked:    "…",
	inbox.KindAskEnded:       "·",

	inbox.KindGitHubUnreachable:   "✗",
	inbox.KindPipelinesOverBudget: "$",
	inbox.KindVidanError:          "!",
}

// suffixSymbols are the symbols of a pipeline's kinds, <pipeline>.<suffix>.
var suffixSymbols = map[string]string{".answered": "✓", ".failed": "✗", ".unknown": "?"}

// FallbackSymbol is the symbol of a kind with none of its own.
const FallbackSymbol = "◆"

// Symbols resolves a kind's symbol: the configuration's, then vidan's own,
// then FallbackSymbol.
type Symbols map[string]string

// Of returns kind's symbol.
func (s Symbols) Of(kind string) string {
	if sym, ok := s[kind]; ok {
		return sym
	}
	if sym, ok := DefaultSymbols[kind]; ok {
		return sym
	}
	for suffix, sym := range suffixSymbols {
		if strings.HasSuffix(kind, suffix) {
			return sym
		}
	}
	return FallbackSymbol
}

// Verdicts are the pipelines' verdict symbols: pipeline → verdict → symbol.
type Verdicts map[string]map[string]string

// Of returns the symbol of the verdict a pipeline's notification tells of,
// on its answered line or the verdict's own line, or "" when the pipeline
// gives that verdict none.
func (v Verdicts) Of(it inbox.Item) string {
	if it.Pipeline == "" || it.Verdict == "" {
		return ""
	}
	if it.Kind != it.Pipeline+".answered" && it.Kind != it.Pipeline+"."+it.Verdict {
		return ""
	}
	return v[it.Pipeline][it.Verdict]
}

// View is what the screen shows.
type View int

const (
	ViewList View = iota
	ViewDetail
)

// Detail is the notification open in the detail view.
type Detail struct {
	Item    inbox.Item
	Text    string // what the view shows, cleaned; wrapped when drawn
	Loading bool
	Scroll  int // first line shown
}

// Model is the screen's state. The terminal loop changes it only through
// Update and the Set methods.
type Model struct {
	Items    []inbox.Item // open notifications, newest first
	Selected int
	Top      int // first item shown
	View     View
	Detail   Detail

	Width, Height int
	Symbols       Symbols
	Verdicts      Verdicts
	Now           time.Time

	// Flash is a short message in the footer, until FlashUntil.
	Flash      string
	FlashUntil time.Time
	// Err is the last failure to read the inbox, shown until a read works.
	Err string

	// The last click, for double clicks.
	clickAt   time.Time
	clickItem int
}

// doubleClick is the longest time between the two clicks of a double click.
const doubleClick = 400 * time.Millisecond

// CmdKind is something the terminal loop must do for the model.
type CmdKind int

const (
	CmdNone CmdKind = iota
	CmdQuit
	CmdOpen    // open URL
	CmdDismiss // clear Item
	CmdDetail  // load Item's detail text
	CmdCopy    // put Text on the clipboard
)

// Cmd is an effect Update asks for.
type Cmd struct {
	Kind CmdKind
	URL  string
	Item inbox.Item
	Text string
}

// SetItems replaces the notifications, keeping the selection on the same
// notification when it is still there, else at the same place.
func (m *Model) SetItems(items []inbox.Item) {
	var selectedID string
	if m.Selected >= 0 && m.Selected < len(m.Items) {
		selectedID = m.Items[m.Selected].ID
	}
	m.Items = items
	m.Err = ""
	for i, it := range items {
		if it.ID == selectedID {
			m.Selected = i
			m.scroll()
			return
		}
	}
	m.Selected = min(m.Selected, len(items)-1)
	m.scroll()
}

// SetFlash shows msg in the footer for a few seconds.
func (m *Model) SetFlash(msg string) {
	m.Flash, m.FlashUntil = msg, m.Now.Add(3*time.Second)
}

// rows is how many notifications the list shows.
func (m *Model) rows() int { return max(m.Height-2, 1) }

// scroll keeps the selection on screen and inside the list.
func (m *Model) scroll() {
	if m.Selected < 0 {
		m.Selected = 0
	}
	rows := m.rows()
	if m.Selected < m.Top {
		m.Top = m.Selected
	}
	if m.Selected >= m.Top+rows {
		m.Top = m.Selected - rows + 1
	}
	m.Top = max(0, min(m.Top, len(m.Items)-rows))
}

func (m *Model) selected() (inbox.Item, bool) {
	if m.Selected < 0 || m.Selected >= len(m.Items) {
		return inbox.Item{}, false
	}
	return m.Items[m.Selected], true
}

// Update applies one input event and returns the effect it asks for.
func (m *Model) Update(k Key) Cmd {
	if k.Kind == KeyCtrlC {
		return Cmd{Kind: CmdQuit}
	}
	if m.View == ViewDetail {
		return m.updateDetail(k)
	}
	return m.updateList(k)
}

func (m *Model) updateList(k Key) Cmd {
	move := func(by int) {
		m.Selected = max(0, min(m.Selected+by, len(m.Items)-1))
		m.scroll()
	}
	switch k.Kind {
	case KeyUp:
		move(-1)
	case KeyDown:
		move(1)
	case KeyPageUp:
		move(-m.rows())
	case KeyPageDown:
		move(m.rows())
	case KeyHome:
		move(-len(m.Items))
	case KeyEnd:
		move(len(m.Items))
	case KeyEnter, KeyRight:
		return m.open()
	case KeyMouse:
		return m.mouseList(k.Mouse)
	case KeyRune:
		switch k.Rune {
		case 'k':
			move(-1)
		case 'j':
			move(1)
		case 'g':
			move(-len(m.Items))
		case 'G':
			move(len(m.Items))
		case 'l':
			return m.open()
		case 'o':
			return m.link()
		case 'd', 'x':
			if it, ok := m.selected(); ok {
				return Cmd{Kind: CmdDismiss, Item: it}
			}
		case 'q':
			return Cmd{Kind: CmdQuit}
		}
	}
	return Cmd{}
}

// open shows the selected notification's detail.
func (m *Model) open() Cmd {
	it, ok := m.selected()
	if !ok {
		return Cmd{}
	}
	m.View = ViewDetail
	m.Detail = Detail{Item: it, Text: FallbackText(it), Loading: it.RunID != ""}
	return Cmd{Kind: CmdDetail, Item: it}
}

// link opens the selected notification's link.
func (m *Model) link() Cmd {
	it, ok := m.selected()
	if !ok {
		return Cmd{}
	}
	if it.URL == "" {
		m.SetFlash("no link")
		return Cmd{}
	}
	return Cmd{Kind: CmdOpen, URL: it.URL}
}

// mouseButton strips the modifier bits of an SGR button and reports whether
// the event is a drag.
func mouseButton(b int) (int, bool) {
	return b &^ (4 | 8 | 16 | 32), b&32 != 0
}

func (m *Model) mouseList(ms Mouse) Cmd {
	button, drag := mouseButton(ms.Button)
	if drag || !ms.Press {
		return Cmd{}
	}
	switch button {
	case ButtonWheelUp:
		return m.updateList(Key{Kind: KeyUp})
	case ButtonWheelDown:
		return m.updateList(Key{Kind: KeyDown})
	case ButtonLeft:
		// Row 1 is the header; the list starts on row 2.
		i := m.Top + ms.Y - 2
		if ms.Y < 2 || ms.Y > m.Height-1 || i < 0 || i >= len(m.Items) {
			return Cmd{}
		}
		// A click selects, a double click opens. A single click never
		// opens: in tmux, the click that focuses the pane is delivered too.
		double := i == m.clickItem && !m.clickAt.IsZero() && m.Now.Sub(m.clickAt) <= doubleClick
		m.Selected, m.clickItem, m.clickAt = i, i, m.Now
		m.scroll()
		if double {
			m.clickAt = time.Time{}
			return m.open()
		}
	}
	return Cmd{}
}

func (m *Model) updateDetail(k Key) Cmd {
	scroll := func(by int) { m.Detail.Scroll = max(0, m.Detail.Scroll+by) }
	switch k.Kind {
	case KeyUp:
		scroll(-1)
	case KeyDown:
		scroll(1)
	case KeyPageUp:
		scroll(-m.rows())
	case KeyPageDown:
		scroll(m.rows())
	case KeyHome:
		m.Detail.Scroll = 0
	case KeyEnd:
		m.Detail.Scroll = 1 << 30 // clamped when drawn
	case KeyEsc, KeyLeft, KeyBackspace:
		m.View = ViewList
	case KeyMouse:
		button, drag := mouseButton(k.Mouse.Button)
		if !drag && k.Mouse.Press {
			switch button {
			case ButtonWheelUp:
				scroll(-3)
			case ButtonWheelDown:
				scroll(3)
			}
		}
	case KeyRune:
		switch k.Rune {
		case 'k':
			scroll(-1)
		case 'j':
			scroll(1)
		case 'g':
			m.Detail.Scroll = 0
		case 'G':
			m.Detail.Scroll = 1 << 30
		case 'q', 'h':
			m.View = ViewList
		case 'o':
			if m.Detail.Item.URL == "" {
				m.SetFlash("no link")
				return Cmd{}
			}
			return Cmd{Kind: CmdOpen, URL: m.Detail.Item.URL}
		case 'd', 'x':
			m.View = ViewList
			return Cmd{Kind: CmdDismiss, Item: m.Detail.Item}
		case 'c':
			// The text as it is, not as wrapped for the pane: a path or a
			// link pastes on one line.
			return Cmd{Kind: CmdCopy, Text: cleanText(m.Detail.Text)}
		}
	}
	return Cmd{}
}

// SetDetail shows text as the detail of notification id, if it is still
// the one open.
func (m *Model) SetDetail(id, text string) {
	if m.View != ViewDetail || m.Detail.Item.ID != id {
		return
	}
	m.Detail.Text, m.Detail.Loading = text, false
}

// FallbackText is the detail of a notification from its own fields.
func FallbackText(it inbox.Item) string {
	var b strings.Builder
	b.WriteString(it.Title)
	b.WriteString("\n\n")
	var meta []string
	if it.From != "" {
		meta = append(meta, "from "+it.From)
	} else if it.Actor != "" {
		meta = append(meta, "by "+it.Actor)
	}
	if !it.At.IsZero() {
		meta = append(meta, it.At.Local().Format("2006-01-02 15:04"))
	}
	if it.Repo != "" && it.PR > 0 {
		meta = append(meta, fmt.Sprintf("%s#%d", it.Repo, it.PR))
	}
	b.WriteString(strings.Join(meta, " · "))
	if it.Body != "" {
		b.WriteString("\n\n")
		b.WriteString(it.Body)
	}
	if it.URL != "" {
		b.WriteString("\n\n")
		b.WriteString(it.URL)
	}
	return b.String()
}

// Line is one screen row: Left from the first column, Right ending one
// column before the last, placed by absolute column so that a misjudged
// width on the left only clips it.
type Line struct {
	Left, Right string
	Reverse     bool // the selected row
	Dim         bool
}

// minWidth and minHeight are the smallest pane the screen draws in.
const (
	minWidth  = 20
	minHeight = 3
)

// Draw returns the screen's rows, exactly Height of them.
func (m *Model) Draw() []Line {
	if m.Height < 1 {
		return nil
	}
	if m.Width < minWidth || m.Height < minHeight {
		lines := make([]Line, m.Height)
		lines[0] = Line{Left: termtext.Clip("vidan: pane too small", max(m.Width, 1))}
		return lines
	}
	if m.View == ViewDetail {
		return m.drawDetail()
	}
	return m.drawList()
}

// rule draws "├─ title ───┤" (or with └ ┘) across the width.
func (m *Model) rule(left, title, right string) string {
	head := left + "─"
	if title != "" {
		head += " " + title + " "
	}
	fill := m.Width - termtext.Width(head) - termtext.Width(right)
	if fill < 1 {
		head = termtext.Clip(head, m.Width-termtext.Width(right)-1)
		fill = m.Width - termtext.Width(head) - termtext.Width(right)
	}
	return head + strings.Repeat("─", max(fill, 0)) + right
}

// footer is the bottom rule: the flash message, the read error, or the keys
// that fit.
func (m *Model) footer(hints ...string) Line {
	switch {
	case m.Flash != "" && m.Now.Before(m.FlashUntil):
		return Line{Left: m.rule("└─", termtext.Clip(m.Flash, m.Width-6), "┘")}
	case m.Err != "":
		return Line{Left: m.rule("└─", termtext.Clip("error: "+m.Err, m.Width-6), "┘")}
	}
	for _, h := range hints {
		if termtext.Width(h)+6 <= m.Width {
			return Line{Left: m.rule("└─", h, "┘")}
		}
	}
	return Line{Left: m.rule("└", "", "┘")}
}

func (m *Model) drawList() []Line {
	lines := make([]Line, 0, m.Height)
	title := "vidan"
	if n := len(m.Items); n > 0 {
		title = fmt.Sprintf("vidan · %d", n)
	}
	lines = append(lines, Line{Left: m.rule("├", title, "┤")})

	rows := m.rows()
	if len(m.Items) == 0 {
		lines = append(lines, Line{Left: "  inbox is empty", Dim: true})
	}
	for i := m.Top; i < len(m.Items) && i < m.Top+rows; i++ {
		lines = append(lines, m.itemLine(m.Items[i], i == m.Selected))
	}
	for len(lines) < m.Height-1 {
		lines = append(lines, Line{})
	}
	return append(lines, m.footer("↑↓ · ↵ open · o link · d clear", "↵ open · o link · d clear", "↵ o d q"))
}

// itemLine draws "  ✓ title ……… 3m": the symbol in a two-cell slot.
func (m *Model) itemLine(it inbox.Item, selected bool) Line {
	age := Age(m.Now.Sub(it.At))
	sym := termtext.Clip(inbox.OneLine(m.symbol(it)), 2)
	// Two columns of margin, the symbol slot, a space, the title, a space
	// before the age and the age's own column at the end.
	room := m.Width - 2 - 2 - 1 - 1 - termtext.Width(age) - 1
	left := "  " + termtext.Pad(sym, 2) + " " + termtext.Clip(inbox.OneLine(it.Title), room)
	return Line{Left: left, Right: age, Reverse: selected}
}

// symbol is a notification's symbol: the one the configuration sets for its
// kind, else its verdict's when its pipeline gives the verdict one, else its
// kind's built-in one.
func (m *Model) symbol(it inbox.Item) string {
	if sym, ok := m.Symbols[it.Kind]; ok {
		return sym
	}
	if sym := m.Verdicts.Of(it); sym != "" {
		return sym
	}
	return m.Symbols.Of(it.Kind)
}

func (m *Model) drawDetail() []Line {
	it := m.Detail.Item
	head := m.symbol(it) + " " + it.Kind + " · " + Age(m.Now.Sub(it.At))
	lines := []Line{{Left: m.rule("├", inbox.OneLine(head), "┤")}}

	text := m.Detail.Text
	if m.Detail.Loading {
		text += "\n\nloading…"
	}
	var body []string
	for _, l := range termtext.Wrap(cleanText(text), m.Width-2) {
		body = append(body, " "+l)
	}
	rows := m.rows()
	m.Detail.Scroll = max(0, min(m.Detail.Scroll, len(body)-rows))
	for i := m.Detail.Scroll; i < len(body) && i < m.Detail.Scroll+rows; i++ {
		lines = append(lines, Line{Left: body[i]})
	}
	for len(lines) < m.Height-1 {
		lines = append(lines, Line{})
	}
	return append(lines, m.footer("↑↓ · c copy · o link · d clear · q back", "c copy · o link · d clear · q back", "c o d q"))
}

// cleanText keeps a detail's line breaks and drops every other control or
// formatting character, so that no notification can rewrite the terminal.
func cleanText(s string) string {
	lines := strings.Split(reviewer.Clean(s), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(strings.ReplaceAll(l, "\t", "    "), " ")
	}
	return strings.Join(lines, "\n")
}

// Age says how long ago d was, in at most four characters.
func Age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d < 100*24*time.Hour:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
	return fmt.Sprintf("%dw", int(d/(7*24*time.Hour)))
}
