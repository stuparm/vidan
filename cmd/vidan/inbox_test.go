package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// cli runs a vidan command on a scratch state directory and returns its
// output.
func cli(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	ctx := context.Background()
	var err error
	switch args[0] {
	case "notify":
		err = runNotify(ctx, args[1:], strings.NewReader(stdin), &out)
	case "inbox":
		err = runInbox(ctx, args[1:], &out)
	default:
		t.Fatalf("no such command %s", args[0])
	}
	return out.String(), err
}

func TestNotifyAndInbox(t *testing.T) {
	t.Setenv("VIDAN_STATE_DIR", t.TempDir())

	id, err := cli(t, "", "notify", "-kind", "ticket.answered", "-from", "triage", "-key", "t1", "-url", "https://example.com/t1", "TIC-1 answered")
	if err != nil || !strings.HasPrefix(id, "n") {
		t.Fatalf("notify: %q, %v", id, err)
	}
	again, err := cli(t, "", "notify", "-from", "triage", "-key", "t1", "TIC-1 answered again")
	if err != nil || again != id {
		t.Errorf("the same key printed %q, want %q (%v)", again, id, err)
	}
	// The key is the tool's: another tool's t1 is another notification.
	if other, _ := cli(t, "", "notify", "-from", "other", "-key", "t1", "TIC-1"); other == id {
		t.Error("two tools' keys collided")
	}
	if _, err := cli(t, "line one\n\tline two\n", "notify", "-body", "-", "from stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli(t, "", "notify", "a title", "-url", "https://example.com"); err == nil {
		t.Error("a flag after the title was taken for part of it")
	}
	if _, err := cli(t, "", "notify", "-url", "file:///etc/passwd", "x"); err == nil {
		t.Error("a file URL was accepted")
	}

	out, err := cli(t, "", "inbox", "-json")
	if err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var it map[string]any
		if err := json.Unmarshal([]byte(line), &it); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		items = append(items, it)
	}
	if len(items) != 3 || items[0]["body"] != "line one\n    line two" || items[2]["id"] != strings.TrimSpace(id) || items[2]["from"] != "triage" {
		t.Fatalf("inbox: %v", items)
	}

	if _, err := cli(t, "", "inbox", "clear", "nnope"); err == nil {
		t.Error("an unknown ID was cleared")
	}
	if out, err := cli(t, "", "inbox", "clear", strings.TrimSpace(id)); err != nil || out != "cleared 1\n" {
		t.Errorf("clear: %q, %v", out, err)
	}
	if out, err := cli(t, "", "inbox", "clear", "-all"); err != nil || out != "cleared 2\n" {
		t.Errorf("clear -all: %q, %v", out, err)
	}
	if _, err := cli(t, "", "inbox", "clear"); err == nil {
		t.Error("clear without IDs or -all")
	}
	if out, _ := cli(t, "", "inbox"); strings.Count(out, "\n") != 1 {
		t.Errorf("open after clearing all: %q", out)
	}
	if out, _ := cli(t, "", "inbox", "-all"); !strings.Contains(out, "(cleared)") {
		t.Errorf("inbox -all: %q", out)
	}
}
