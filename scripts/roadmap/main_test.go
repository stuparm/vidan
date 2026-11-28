package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// root is the repository's root, seen from this package's directory.
const root = "../.."

// The pictures in site/assets are what docs/roadmap.yaml draws.
func TestPicturesAreCurrent(t *testing.T) {
	items, err := Load(filepath.Join(root, Source))
	if err != nil {
		t.Fatal(err)
	}
	for _, th := range Themes {
		path := filepath.Join(root, Out, "roadmap-"+th.Name+".svg")
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v: run go run ./scripts/roadmap from the repository's root", err)
		}
		if !bytes.Equal(got, Draw(items, th)) {
			t.Errorf("%s is stale: run go run ./scripts/roadmap from the repository's root", path)
		}
	}
}

// The roadmap in site/index.html is what docs/roadmap.yaml draws.
func TestPageIsCurrent(t *testing.T) {
	items, err := Load(filepath.Join(root, Source))
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join(root, Page))
	if err != nil {
		t.Fatal(err)
	}
	spliced, err := Splice(string(page), HTML(items))
	if err != nil {
		t.Fatal(err)
	}
	if spliced != string(page) {
		t.Errorf("the roadmap in %s is stale: run go run ./scripts/roadmap from the repository's root", Page)
	}
}

func TestSplice(t *testing.T) {
	page := "a\n" + BeginMark + "\nold\n" + EndMark + "\nb\n"
	got, err := Splice(page, "new\n")
	if err != nil || got != "a\n"+BeginMark+"\nnew\n"+EndMark+"\nb\n" {
		t.Errorf("Splice = %q, %v", got, err)
	}
	for name, bad := range map[string]string{
		"no markers": "a\n",
		"no end":     BeginMark,
		"twice":      BeginMark + EndMark + BeginMark + EndMark,
		"end first":  EndMark + BeginMark,
	} {
		if _, err := Splice(bad, "x"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown state":      {"- {state: maybe, title: A, text: B}", `state "maybe"`},
		"done without date":  {"- {state: done, title: A, text: B}", "needs its date"},
		"next with date":     {"- {state: next, date: 2026-01-02, title: A, text: B}", "only a done item has a date"},
		"out of order":       {"- {state: next, title: A, text: B}\n- {state: done, date: 2026-01-02, title: C, text: D}", "after a later state"},
		"long title":         {"- {state: now, title: " + strings.Repeat("a", maxTitle+1) + ", text: B}", "the title is"},
		"long text":          {"- {state: now, title: A, text: " + strings.Repeat("b", maxText+1) + "}", "not one line"},
		"no text":            {"- {state: now, title: A}", "no text"},
		"unknown key":        {"- {state: now, title: A, text: B, owner: x}", "owner"},
		"empty":              {"[]", "no items"},
		"bad date":           {"- {state: done, date: 2026-13-01, title: A, text: B}", "needs its date"},
		"multi-line text":    {"- {state: now, title: A, text: \"b\\nc\"}", "not one line"},
		"blank title":        {"- {state: now, title: \" \", text: B}", "no title"},
		"now after next":     {"- {state: next, title: A, text: B}\n- {state: now, title: C, text: D}", "after a later state"},
		"done after now":     {"- {state: now, title: A, text: B}\n- {state: done, date: 2026-01-02, title: C, text: D}", "after a later state"},
		"date on a now item": {"- {state: now, date: 2026-01-02, title: A, text: B}", "only a done item has a date"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "roadmap.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDrawEscapes(t *testing.T) {
	items := []Item{{State: Now, Title: "a < b & c", Text: `"quoted"`}}
	for name, out := range map[string]string{"svg": string(Draw(items, Themes[0])), "html": HTML(items)} {
		if strings.Contains(out, "a < b") || !strings.Contains(out, "a &lt; b &amp; c") {
			t.Errorf("%s: not escaped:\n%s", name, out)
		}
	}
}
