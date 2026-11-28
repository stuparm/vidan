// Command roadmap draws docs/roadmap.yaml as a timeline: two SVG pictures,
// light and dark, that the README shows, and an HTML list in vidan.dev's
// page, which stays legible at phone width:
//
//	go run ./scripts/roadmap
//
// from the repository's root. Its test fails while either is stale.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Source is the roadmap, Out the directory of the pictures and Page the
// page the list goes in, all relative to the repository's root.
const (
	Source = "docs/roadmap.yaml"
	Out    = "site/assets"
	Page   = "site/index.html"
)

// The list goes in the page between these markers, each there once.
const (
	BeginMark = "<!-- roadmap: drawn by go run ./scripts/roadmap from docs/roadmap.yaml -->"
	EndMark   = "<!-- /roadmap -->"
)

// The states of an item, in the order the roadmap lists them.
const (
	Done = "done"
	Now  = "now"
	Next = "next"
)

const (
	maxTitle = 32
	maxText  = 64
)

// Item is one step of the roadmap.
type Item struct {
	State string `yaml:"state"`
	// Date is when a done item landed, as 2006-01-02; now and next have none.
	Date  string `yaml:"date"`
	Title string `yaml:"title"`
	Text  string `yaml:"text"`
}

// Theme is the colors of one picture.
type Theme struct {
	Name   string
	Text   string // titles
	Muted  string // dates, descriptions, what comes next
	Rail   string // the line of what comes next
	Accent string // what is done and what is being built
	OnPill string // the text on the accent
}

// Themes are the pictures drawn: the README picks one by the reader's color
// scheme. The colors are those of the README's animation.
var Themes = []Theme{
	{Name: "light", Text: "#1F1C18", Muted: "#6E675C", Rail: "#D6CFC2", Accent: "#E39A1B", OnPill: "#1F1C18"},
	{Name: "dark", Text: "#F1EBE0", Muted: "#9C9385", Rail: "#4A443B", Accent: "#F0A92E", OnPill: "#1F1C18"},
}

func main() {
	root := flag.String("root", ".", "the repository's root")
	flag.Parse()
	if err := run(*root); err != nil {
		fmt.Fprintln(os.Stderr, "roadmap:", err)
		os.Exit(1)
	}
}

func run(root string) error {
	items, err := Load(filepath.Join(root, Source))
	if err != nil {
		return err
	}
	for _, th := range Themes {
		path := filepath.Join(root, Out, "roadmap-"+th.Name+".svg")
		if err := os.WriteFile(path, Draw(items, th), 0o644); err != nil {
			return err
		}
		fmt.Println("wrote", path)
	}
	page := filepath.Join(root, Page)
	raw, err := os.ReadFile(page)
	if err != nil {
		return err
	}
	spliced, err := Splice(string(raw), HTML(items))
	if err != nil {
		return fmt.Errorf("%s: %w", page, err)
	}
	if err := os.WriteFile(page, []byte(spliced), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", page)
	return nil
}

// HTML is the roadmap as an ordered list, for the page; its look is the
// page's.
func HTML(items []Item) string {
	var b strings.Builder
	b.WriteString(`<ol class="roadmap">` + "\n")
	for _, it := range items {
		var when string
		switch it.State {
		case Done:
			d, _ := time.Parse(time.DateOnly, it.Date)
			when = `<time datetime="` + it.Date + `">` + d.Format("Jan 2") + `</time>`
		case Now:
			when = `<span class="pill">now</span>`
		case Next:
			when = "next"
		}
		fmt.Fprintf(&b, `  <li class="%s"><span class="when">%s</span><span class="node" aria-hidden="true"></span><div><h3>%s</h3><p>%s</p></div></li>`+"\n",
			it.State, when, esc(it.Title), esc(it.Text))
	}
	b.WriteString("</ol>\n")
	return b.String()
}

// Splice puts list into page between BeginMark and EndMark, replacing what
// was there.
func Splice(page, list string) (string, error) {
	if n, m := strings.Count(page, BeginMark), strings.Count(page, EndMark); n != 1 || m != 1 {
		return "", fmt.Errorf("the page must hold each roadmap marker once, not %d and %d times", n, m)
	}
	i := strings.Index(page, BeginMark) + len(BeginMark)
	j := strings.Index(page, EndMark)
	if j < i {
		return "", errors.New("the roadmap's end marker comes before its begin marker")
	}
	return page[:i] + "\n" + list + page[j:], nil
}

// Load reads and checks the roadmap.
func Load(path string) ([]Item, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []Item
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&items); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%s: no items", path)
	}
	order := map[string]int{Done: 0, Now: 1, Next: 2}
	var errs []error
	last := 0
	for i, it := range items {
		fail := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("%s: item %d (%q): %s", path, i+1, it.Title, fmt.Sprintf(format, a...)))
		}
		rank, ok := order[it.State]
		switch {
		case !ok:
			fail("state %q is not done, now or next", it.State)
		case rank < last:
			fail("a %s item after a later state: list done, then now, then next", it.State)
		default:
			last = rank
		}
		if it.State == Done {
			if _, err := time.Parse(time.DateOnly, it.Date); err != nil {
				fail("a done item needs its date as 2006-01-02")
			}
		} else if it.Date != "" {
			fail("only a done item has a date")
		}
		switch n := utf8.RuneCountInString(it.Title); {
		case strings.TrimSpace(it.Title) == "":
			fail("no title")
		case n > maxTitle:
			fail("the title is %d characters, over %d", n, maxTitle)
		}
		switch n := utf8.RuneCountInString(it.Text); {
		case strings.TrimSpace(it.Text) == "":
			fail("no text")
		case n > maxText || strings.ContainsAny(it.Text, "\n\r"):
			fail("the text is not one line of at most %d characters", maxText)
		}
	}
	return items, errors.Join(errs...)
}

// Layout, in the picture's units.
const (
	width   = 640
	top     = 30
	rowH    = 66
	dateX   = 92 // right edge of the date column
	railX   = 118
	textX   = 144
	nodeR   = 7
	haloR   = 14
	fontCSS = `-apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif`
)

// Draw is the roadmap as an SVG picture in th's colors.
func Draw(items []Item, th Theme) []byte {
	height := top + len(items)*rowH - rowH/2 + 8
	cy := func(i int) int { return top + i*rowH }
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	p(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-labelledby="t d">`+"\n",
		width, height, width, height)
	p(`<title id="t">vidan roadmap</title>` + "\n")
	var desc []string
	for _, it := range items {
		desc = append(desc, it.State+": "+it.Title+" - "+it.Text)
	}
	p(`<desc id="d">%s</desc>`+"\n", esc(strings.Join(desc, "; ")))
	p(`<g font-family="%s">`+"\n", esc(fontCSS))

	// The rail between the nodes: solid up to what is being built, dashed
	// after it.
	for i := 0; i+1 < len(items); i++ {
		y1, y2 := cy(i)+nodeR+4, cy(i+1)-nodeR-4
		if items[i+1].State == Next {
			p(`<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="%s" stroke-width="2" stroke-dasharray="3 5" stroke-linecap="round"/>`+"\n",
				railX, y1, railX, y2, th.Rail)
		} else {
			p(`<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="%s" stroke-width="2" stroke-linecap="round"/>`+"\n",
				railX, y1, railX, y2, th.Accent)
		}
	}

	for i, it := range items {
		y := cy(i)
		titleColor, textColor := th.Text, th.Muted
		switch it.State {
		case Done:
			d, _ := time.Parse(time.DateOnly, it.Date)
			p(`<text x="%d" y="%d" text-anchor="end" font-size="14" fill="%s">%s</text>`+"\n", dateX, y+5, th.Muted, d.Format("Jan 2"))
			p(`<circle cx="%d" cy="%d" r="%d" fill="%s"/>`+"\n", railX, y, nodeR, th.Accent)
			p(`<path d="M%d %d l2.5 2.5 l4.5 -5" fill="none" stroke="%s" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>`+"\n",
				railX-3, y, th.OnPill)
		case Now:
			p(`<rect x="%d" y="%d" width="40" height="20" rx="10" fill="%s"/>`+"\n", dateX-40, y-10, th.Accent)
			p(`<text x="%d" y="%d" text-anchor="middle" font-size="12" font-weight="700" fill="%s">now</text>`+"\n", dateX-20, y+4, th.OnPill)
			p(`<circle cx="%d" cy="%d" r="%d" fill="%s" opacity="0.25"/>`+"\n", railX, y, haloR, th.Accent)
			p(`<circle cx="%d" cy="%d" r="%d" fill="%s"/>`+"\n", railX, y, nodeR, th.Accent)
		case Next:
			titleColor = th.Muted
			p(`<text x="%d" y="%d" text-anchor="end" font-size="13" fill="%s">next</text>`+"\n", dateX, y+5, th.Muted)
			p(`<circle cx="%d" cy="%d" r="%d" fill="none" stroke="%s" stroke-width="2"/>`+"\n", railX, y, nodeR-1, th.Muted)
		}
		p(`<text x="%d" y="%d" font-size="17" font-weight="600" fill="%s">%s</text>`+"\n", textX, y+6, titleColor, esc(it.Title))
		p(`<text x="%d" y="%d" font-size="14.5" fill="%s">%s</text>`+"\n", textX, y+28, textColor, esc(it.Text))
	}
	p("</g>\n</svg>\n")
	return []byte(b.String())
}

func esc(s string) string { return html.EscapeString(s) }
