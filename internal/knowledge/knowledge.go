// Package knowledge keeps what a pipeline's runs learned about a kind of
// item (an alert name), one Markdown file per key, in a shape that other
// tools write too, so their files can be read as they are:
//
//	# <key>
//	## Notes     written by people; never rewritten
//	## Playbook  the lasting facts a run returns; replaced by the next one
//	## History   one line per occurrence, the newest HistoryMax kept
//
// Notes are orders to the runs, so a playbook a model wrote must never
// become Notes: on read, a Notes heading counts only before the Playbook,
// and on write the playbook's own headings are demoted below the file's.
package knowledge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// HistoryMax is how many history lines a file keeps.
const HistoryMax = 10

// MaxSize bounds a file read.
const MaxSize = 256 << 10

// DefaultNotes is the Notes of a new file.
const DefaultNotes = "_Your notes for the agent that investigates this. Runs never change this section._"

// FirstTime stands for the knowledge of a key with no playbook and no
// history yet.
const FirstTime = "This has not been investigated before: there is no playbook or history yet."

// Knowledge is one key's file.
type Knowledge struct {
	Notes    string
	Playbook string
	History  []string
}

var keyRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,200}$`)

// Path is the file of key in dir; the key must be a plain file name.
func Path(dir, key string) (string, error) {
	if !keyRE.MatchString(key) || key == "." || key == ".." {
		return "", fmt.Errorf("the knowledge key %q is not a plain file name (A-Z, a-z, 0-9, '_', '.', '-')", key)
	}
	return filepath.Join(dir, key+".md"), nil
}

// ErrUnreadable is returned for a file that is not text, too big, or that
// kept changing while it was read.
var ErrUnreadable = errors.New("the knowledge file cannot be read")

// Read reads the file at path; a file that does not exist is empty
// knowledge. Another tool may rewrite it in place (truncate, then write), so
// it is read until two reads agree.
func Read(path string) (Knowledge, error) {
	var last []byte
	for range 4 {
		b, err := readCapped(path)
		if errors.Is(err, os.ErrNotExist) {
			return Knowledge{Notes: DefaultNotes}, nil
		}
		if err != nil {
			return Knowledge{}, err
		}
		if last != nil && string(b) == string(last) {
			return Parse(string(b)), nil
		}
		last = b
		time.Sleep(50 * time.Millisecond)
	}
	return Knowledge{}, fmt.Errorf("%w: %s kept changing", ErrUnreadable, path)
}

func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, MaxSize+1)
	n, err := f.Read(b)
	for err == nil && n < len(b) {
		var m int
		m, err = f.Read(b[n:])
		n += m
	}
	if n > MaxSize {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrUnreadable, path, MaxSize)
	}
	if !utf8.Valid(b[:n]) {
		return nil, fmt.Errorf("%w: %s is not UTF-8 text", ErrUnreadable, path)
	}
	return b[:n], nil
}

// Parse reads a file's text: only the exact headings
// "## Notes", "## Playbook" and "## History" start a section, any other line
// belongs to the section it is in. One difference: "## Notes" starts Notes
// only before the Playbook, so a playbook cannot forge Notes.
func Parse(text string) Knowledge {
	sections := map[string][]string{}
	current := ""
	playbookSeen := false
	for _, line := range strings.Split(text, "\n") {
		heading := ""
		if rest, ok := strings.CutPrefix(line, "## "); ok {
			heading = strings.TrimSpace(rest)
		}
		switch {
		case heading == "Notes" && !playbookSeen, heading == "Playbook", heading == "History":
			current = heading
			sections[current] = nil
			if heading == "Playbook" {
				playbookSeen = true
			}
		case current != "":
			sections[current] = append(sections[current], line)
		}
	}
	get := func(name string) string { return strings.TrimSpace(strings.Join(sections[name], "\n")) }
	k := Knowledge{Notes: get("Notes"), Playbook: get("Playbook")}
	if k.Notes == "" {
		k.Notes = DefaultNotes
	}
	if k.Playbook == "_None yet._" {
		k.Playbook = ""
	}
	for _, line := range strings.Split(get("History"), "\n") {
		if strings.HasPrefix(line, "- ") {
			k.History = append(k.History, line)
		}
	}
	return k
}

// Empty reports whether there is nothing to learn from yet.
func (k Knowledge) Empty() bool { return k.Playbook == "" && len(k.History) == 0 }

// placeholderNotes are the Notes a new file holds, here and in the files
// another tool writes, which vidan reads as they are.
var placeholderNotes = []string{DefaultNotes, "_Your notes for the triage agent. The script never changes this section._"}

// HasNotes reports whether people wrote Notes.
func (k Knowledge) HasNotes() bool {
	return k.Notes != "" && !slices.Contains(placeholderNotes, k.Notes)
}

// Context is the playbook and the history for a run to read, oldest first,
// (without the Notes, which go to the instructions).
func (k Knowledge) Context() string {
	if k.Empty() {
		return FirstTime
	}
	history := strings.Join(k.History, "\n")
	if history == "" {
		history = "_No occurrences recorded._"
	}
	playbook := k.Playbook
	if playbook == "" {
		playbook = "_None yet._"
	}
	return "### Playbook\n\n" + playbook + "\n\n### History (oldest first)\n\n" + history + "\n"
}

// demote turns the playbook's # and ## headings, outside code fences, into
// ###: a model's playbook can open no section of the file.
func demote(playbook string) string {
	lines := strings.Split(playbook, "\n")
	fence := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		switch {
		case strings.HasPrefix(line, "## "), line == "##":
			lines[i] = "###" + line[2:]
		case strings.HasPrefix(line, "# "), line == "#":
			lines[i] = "###" + line[1:]
		}
	}
	return strings.Join(lines, "\n")
}

// Write writes k to path for key, atomically (a temporary file renamed
// over it) under a lock on path+".lock": Notes as read, the playbook with
// its headings demoted to ### or lower and the newest HistoryMax lines, each
// on one line.
func Write(path, key string, k Knowledge) error {
	unlock, err := lockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	return write(path, key, k)
}

// Update reads the file at path under its lock, lets change edit what it
// holds, and writes it back: a writer that read the file earlier (a job
// that started an hour ago) never overwrites what others wrote since, nor
// the Notes a person edited meanwhile.
func Update(path, key string, change func(*Knowledge)) error {
	unlock, err := lockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	k, err := Read(path)
	if err != nil {
		return err
	}
	change(&k)
	return write(path, key, k)
}

// SetPR sets the pr: field of the history line whose summary link is
// summaryLink (an occurrence vidan answered), keeping the rest of the line.
// No such line: nothing changes.
func SetPR(k *Knowledge, summaryLink, prState string) {
	mark := "[summary](" + oneLine(summaryLink) + ")"
	for i, h := range k.History {
		if !strings.Contains(h, mark) {
			continue
		}
		fields := strings.Split(h, " · ")
		at := -1
		for j, f := range fields {
			if strings.HasPrefix(f, "pr: ") {
				at = j
			}
		}
		pr := "pr: " + oneLine(prState)
		switch {
		case at >= 0:
			fields[at] = pr
		default:
			// Before "rev …", as HistoryLine places it.
			j := slices.IndexFunc(fields, func(f string) bool { return strings.HasPrefix(f, "rev ") })
			if j < 0 {
				j = len(fields)
			}
			fields = slices.Insert(fields, j, pr)
		}
		k.History[i] = strings.Join(fields, " · ")
	}
}

// lockFile takes the lock on path+".lock" and returns its release.
func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return func() { lock.Close() }, nil
}

// write writes k to path; the caller holds the lock.
func write(path, key string, k Knowledge) error {
	notes := k.Notes
	if notes == "" {
		notes = DefaultNotes
	}
	playbook := demote(strings.TrimSpace(k.Playbook))
	if playbook == "" {
		playbook = "_None yet._"
	}
	history := k.History
	if len(history) > HistoryMax {
		history = history[len(history)-HistoryMax:]
	}
	var lines []string
	for _, h := range history {
		lines = append(lines, oneLine(h))
	}
	body := strings.Join(append([]string{"# " + key, "", "## Notes", "", notes, "", "## Playbook", "", playbook, "", "## History", ""},
		append(lines, "")...), "\n")
	tmp, err := os.CreateTemp(filepath.Dir(path), ".knowledge-*")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(body)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// HistoryLine is an occurrence's history line (with no plan: field: vidan
// runs no plan stage), each field on one line:
//
//   - <YYYY-MM-DD HH:MM> UTC · [summary](<link>) · [alert](<link>) · pr: <state> · rev <sha> · <signature> · cause: <root cause>
func HistoryLine(firedAt time.Time, summaryLink, alertLink, prState, rev, signature, rootCause string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s UTC · [summary](%s)", firedAt.UTC().Format("2006-01-02 15:04"), oneLine(summaryLink))
	if alertLink != "" {
		fmt.Fprintf(&b, " · [alert](%s)", oneLine(alertLink))
	}
	if prState != "" {
		fmt.Fprintf(&b, " · pr: %s", oneLine(prState))
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if rev == "" {
		rev = "-"
	}
	fmt.Fprintf(&b, " · rev %s · %s · cause: %s", rev, oneLine(signature), oneLine(rootCause))
	return b.String()
}
