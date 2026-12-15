package inbox

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
)

var at = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func openJournal(t *testing.T) (*journal.Journal, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vidan.db")
	j, err := journal.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j, path
}

// TestVerdict: a pipeline's notification keeps its verdict, which picks the
// line's symbol; one that is not a verdict name is refused.
func TestVerdict(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	if _, _, err := Add(ctx, j, Notification{Kind: "core.answered", Title: "G answered", Pipeline: "core", Group: "G", Verdict: "impact"}, Engine, at); err != nil {
		t.Fatal(err)
	}
	items, err := Load(ctx, j, false)
	if err != nil || len(items) != 1 || items[0].Verdict != "impact" || items[0].Pipeline != "core" {
		t.Fatalf("items %+v, %v", items, err)
	}
	if _, _, err := Add(ctx, j, Notification{Kind: "core.answered", Title: "x", Verdict: "Not One"}, Engine, at); err == nil {
		t.Error("a bad verdict was accepted")
	}
}

func TestAddLoadDismiss(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	user := User("me")

	first, added, err := Add(ctx, j, Notification{Kind: "ticket.answered", Title: "first", From: "triage", URL: "https://example.com/1"}, user, at)
	if err != nil || !added {
		t.Fatalf("add: %v, added %v", err, added)
	}
	second, _, err := Add(ctx, j, Notification{Title: "second", Repo: "acme/api", PR: 7, RunID: "run1"}, user, at.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	items, err := Load(ctx, j, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != second || items[1].ID != first {
		t.Fatalf("newest first: %+v", items)
	}
	if it := items[0]; it.Kind != DefaultKind || it.Repo != "acme/api" || it.PR != 7 || it.RunID != "run1" || it.Actor != "me" || it.Source != event.SourceCLI {
		t.Errorf("second: %+v", it)
	}
	if it := items[1]; it.Kind != "ticket.answered" || it.From != "triage" || it.URL != "https://example.com/1" || !it.At.Equal(at) {
		t.Errorf("first: %+v", it)
	}

	n, err := Dismiss(ctx, j, []string{first, first}, user, at)
	if err != nil || n != 1 {
		t.Fatalf("dismiss: %v, %d", err, n)
	}
	if n, err := Dismiss(ctx, j, []string{first}, user, at); err != nil || n != 0 {
		t.Errorf("dismissing again: %v, %d", err, n)
	}
	if _, err := Dismiss(ctx, j, []string{"nnope"}, user, at); err == nil {
		t.Error("an unknown ID was dismissed")
	}
	items, _ = Load(ctx, j, false)
	if len(items) != 1 || items[0].ID != second {
		t.Errorf("open after dismissing: %+v", items)
	}
	all, _ := Load(ctx, j, true)
	if len(all) != 2 || !all[1].Dismissed || all[0].Dismissed {
		t.Errorf("all: %+v", all)
	}

	if n, err := DismissAll(ctx, j, user, at); err != nil || n != 1 {
		t.Errorf("dismiss all: %v, %d", err, n)
	}
	if items, _ := Load(ctx, j, false); len(items) != 0 {
		t.Errorf("open after dismissing all: %+v", items)
	}
}

func TestKeyMakesAddIdempotent(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	n := Notification{Title: "fired", Key: "key:triage:alert-1"}
	id, added, err := Add(ctx, j, n, User("me"), at)
	if err != nil || !added {
		t.Fatal(err, added)
	}
	again, added, err := Add(ctx, j, n, User("me"), at)
	if err != nil || added || again != id {
		t.Errorf("same key: %s added %v err %v, want %s not added", again, added, err, id)
	}
	// A key names one notification forever, also after it was cleared.
	if _, err := Dismiss(ctx, j, []string{id}, User("me"), at); err != nil {
		t.Fatal(err)
	}
	if _, added, _ := Add(ctx, j, n, User("me"), at); added {
		t.Error("a cleared key came back")
	}
	if other, added, _ := Add(ctx, j, Notification{Title: "fired"}, User("me"), at); !added || other == id {
		t.Error("an unkeyed notification was not new")
	}
}

func TestValidation(t *testing.T) {
	long := strings.Repeat("é", MaxTitle+10)
	for name, tc := range map[string]struct {
		n       Notification
		wantErr string
	}{
		"empty title":   {Notification{Title: " \t\n"}, "title is empty"},
		"bad kind":      {Notification{Title: "x", Kind: "Review Posted"}, "kind"},
		"bad from":      {Notification{Title: "x", From: "-x"}, "from"},
		"javascript":    {Notification{Title: "x", URL: "javascript:alert(1)"}, "not an absolute http(s) URL"},
		"relative":      {Notification{Title: "x", URL: "/pull/7"}, "not an absolute http(s) URL"},
		"space in url":  {Notification{Title: "x", URL: "https://a.b/ c"}, "spaces"},
		"pr no repo":    {Notification{Title: "x", PR: 7}, "needs a repository"},
		"long is cut":   {Notification{Title: long}, ""},
		"https is fine": {Notification{Title: "x", URL: "https://github.com/a/b/pull/1#issuecomment-2"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := tc.n.payload()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if n := len([]rune(p.Title)); n > MaxTitle {
					t.Errorf("title of %d runes", n)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestTextIsCleaned(t *testing.T) {
	p, err := Notification{
		Title: "red\x1b[31m title\nsecond \u202eline",
		Body:  "one\n\ttwo\x07\x1b]8;;https://evil\x1b\\three",
	}.payload()
	if err != nil {
		t.Fatal(err)
	}
	if p.Title != "red[31m title second line" {
		t.Errorf("title %q", p.Title)
	}
	if strings.ContainsAny(p.Body, "\x1b\x07\t") || !strings.Contains(p.Body, "one\n    two") {
		t.Errorf("body %q", p.Body)
	}
}

func TestUnknownSchemaVersionIsSkipped(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	e, _, err := NewEvent(Notification{Title: "from a newer vidan"}, User("me"), at)
	if err != nil {
		t.Fatal(err)
	}
	e.SchemaVersion = 99
	if _, err := j.Append(ctx, e); err != nil {
		t.Fatal(err)
	}
	if items, err := Load(ctx, j, true); err != nil || len(items) != 0 {
		t.Errorf("load: %v, %+v", err, items)
	}
}

// TestTwoProcessesWrite opens the journal twice, as vidan watch or vidan
// notify do next to the daemon, and writes from both at once.
func TestTwoProcessesWrite(t *testing.T) {
	ctx := context.Background()
	daemon, path := openJournal(t)
	other, err := journal.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := StartCursor(ctx, daemon); err != nil {
		t.Fatal(err)
	}

	const each = 40
	var wg sync.WaitGroup
	errs := make(chan error, 3*each)
	for w, j := range []*journal.Journal{daemon, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if _, _, err := Add(ctx, j, Notification{Title: fmt.Sprintf("w%d-%d", w, i)}, User("me"), at); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Add(1)
	go func() { // the daemon's own writes: cursors, as its passes set them
		defer wg.Done()
		for i := range each {
			if _, err := daemon.Write(ctx, journal.Batch{Cursors: []journal.Cursor{{Key: "test:cursor", Value: fmt.Sprint(i)}}}); err != nil {
				errs <- err
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	items, err := Load(ctx, other, false)
	if err != nil || len(items) != 2*each {
		t.Fatalf("load: %v, %d items", err, len(items))
	}
	// Both clear everything at once: each notification is dismissed once.
	var cleared [2]int
	for i, j := range []*journal.Journal{daemon, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := DismissAll(ctx, j, User("me"), at)
			if err != nil {
				t.Error(err)
			}
			cleared[i] = n
		}()
	}
	wg.Wait()
	if cleared[0]+cleared[1] != 2*each {
		t.Errorf("cleared %v, want %d in all", cleared, 2*each)
	}
	if items, _ := Load(ctx, daemon, false); len(items) != 0 {
		t.Errorf("%d left open", len(items))
	}
}

func TestClearDaemonNotes(t *testing.T) {
	ctx := context.Background()
	j, _ := openJournal(t)
	halted, _, _ := Add(ctx, j, Notification{Kind: KindReviewsHalted, Title: "halted"}, Engine, at)
	done, _, _ := Add(ctx, j, Notification{Kind: KindReviewDone, Title: "done", Repo: "acme/api", PR: 7}, Engine, at)
	theirs, _, _ := Add(ctx, j, Notification{Kind: KindReviewsHalted, Title: "a tool's"}, User("me"), at)
	failing, _, _ := Add(ctx, j, Notification{Kind: KindSourcesFailing, Title: "source alerts is failing"}, Engine, at)
	if n, err := ClearDaemonNotes(ctx, j, at); err != nil || n != 2 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	items, _ := Load(ctx, j, false)
	if len(items) != 2 || items[0].ID != theirs || items[1].ID != done {
		t.Errorf("left %+v; want %s and %s, not %s or %s", items, theirs, done, halted, failing)
	}
}
