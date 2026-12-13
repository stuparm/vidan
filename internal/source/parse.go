package source

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/reviewer"
)

// ErrStream refuses an answer with complete false: a source that returns
// only changes since its cursor comes with a later version of vidan.
var ErrStream = errors.New("the source answered complete: false (changes only), and vidan takes only sources that return their whole set for now")

// Parse checks a source's answer. A wrong envelope (not a JSON object,
// items or complete missing or of the wrong type, complete false, more than
// MaxItems items, a cursor over MaxCursor) is an error: nothing of the
// answer is used. A wrong item is dropped and a wrong display field cut or
// removed, each recorded as a Problem. Fields vidan does not know are
// ignored, in the answer and in its items.
func Parse(answer []byte) (Answer, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(answer, &env); err != nil {
		return Answer{}, fmt.Errorf("the answer is not a JSON object: %w", err)
	}
	if env == nil {
		return Answer{}, errors.New("the answer is not a JSON object: null")
	}
	var a Answer
	rawComplete, ok := env["complete"]
	if !ok {
		return Answer{}, errors.New("the answer has no complete")
	}
	if err := json.Unmarshal(rawComplete, &a.Complete); err != nil || isNull(rawComplete) {
		return Answer{}, errors.New("the answer's complete is not true or false")
	}
	if !a.Complete {
		return Answer{}, ErrStream
	}
	if raw, ok := env["cursor"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &a.Cursor); err != nil {
			return Answer{}, errors.New("the answer's cursor is not a string")
		}
		if len(a.Cursor) > MaxCursor {
			return Answer{}, fmt.Errorf("the answer's cursor is longer than %d bytes", MaxCursor)
		}
	}
	rawItems, ok := env["items"]
	if !ok {
		return Answer{}, errors.New("the answer has no items")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawItems, &items); err != nil || isNull(rawItems) {
		return Answer{}, errors.New("the answer's items is not a list")
	}
	if len(items) > MaxItems {
		return Answer{}, fmt.Errorf("the answer has %d items, more than %d", len(items), MaxItems)
	}

	a.Items = make([]Item, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, raw := range items {
		it, problems, key := parseItem(i, raw)
		a.Problems = append(a.Problems, problems...)
		switch {
		case it == nil:
			if key != "" {
				if a.Unreadable == nil {
					a.Unreadable = map[string]bool{}
				}
				a.Unreadable[key] = true
			}
		case seen[key]:
			a.Problems = append(a.Problems, Problem{Index: i, Key: key, Action: Dropped, Reason: "an earlier item has the same key"})
		default:
			a.Items = append(a.Items, *it)
		}
		if key != "" {
			seen[key] = true
		}
	}
	return a, nil
}

// parseItem checks one item. It returns the item, or nil when it is dropped,
// with its problems, and its key when the key is valid (also for a dropped
// item, so that a known item with a wrong field is not taken for gone).
func parseItem(i int, raw json.RawMessage) (*Item, []Problem, string) {
	var f map[string]json.RawMessage
	if err := json.Unmarshal(raw, &f); err != nil || f == nil {
		return nil, []Problem{{Index: i, Action: Dropped, Reason: "the item is not a JSON object"}}, ""
	}
	var problems []Problem
	key, err := identity(f, "key", true)
	if err != nil {
		return nil, []Problem{{Index: i, Field: "key", Action: Dropped, Reason: err.Error()}}, ""
	}
	drop := func(field, reason string) (*Item, []Problem, string) {
		return nil, append(problems, Problem{Index: i, Key: key, Field: field, Action: Dropped, Reason: reason}), key
	}
	note := func(field, action, reason string) {
		problems = append(problems, Problem{Index: i, Key: key, Field: field, Action: action, Reason: reason})
	}

	it := Item{Key: key}
	// Identity: used as it is, never cleaned or cut, since two keys cut to
	// the same text would become one item.
	if it.Version, err = identity(f, "version", false); err != nil {
		return drop("version", err.Error())
	}
	if it.Group, err = identity(f, "group", false); err != nil {
		return drop("group", err.Error())
	}
	if it.Group == "" {
		it.Group = key
	}
	// Times decide what is new: without a valid start, the item is dropped.
	if it.OccurredAt, err = timeField(f, "occurred_at"); err != nil {
		return drop("occurred_at", err.Error())
	}
	if it.OccurredAt.IsZero() {
		return drop("occurred_at", "occurred_at is missing")
	}
	if it.Data, err = dataField(f); err != nil {
		return drop("data", err.Error())
	}

	// Display: cleaned and cut, or removed when wrong. A brief keeps the
	// spaces inside it: a note lines up its columns.
	text := func(field string, max int) string {
		s, err := stringField(f, field)
		if err != nil {
			note(field, Removed, err.Error())
			return ""
		}
		line := inbox.OneLine(s)
		if field == "brief" {
			line = strings.TrimSpace(strings.Map(func(r rune) rune {
				if r == '\n' || r == '\t' {
					return ' '
				}
				return r
			}, reviewer.Clean(s)))
		}
		// Spaces are tidied without a word; control characters and line
		// breaks inside the text are worth one.
		if t := strings.TrimSpace(s); reviewer.Clean(t) != t || strings.Contains(t, "\n") {
			note(field, Cut, "control characters or line breaks were removed")
		}
		if c := cut(line, max); c != line {
			note(field, Cut, fmt.Sprintf("longer than %d characters", max))
			line = c
		}
		return line
	}
	it.Title = text("title", maxTitle)
	if it.Title == "" {
		it.Title = key
	}
	it.Brief = text("brief", maxBrief)
	it.Skip = text("skip", maxLine)
	it.HeldBy = text("held_by", maxLine)
	if u, err := stringField(f, "url"); err != nil {
		note("url", Removed, err.Error())
	} else if u != "" {
		if err := inbox.CheckURL(u); err != nil {
			note("url", Removed, err.Error())
		} else {
			it.URL = u
		}
	}
	if end, err := timeField(f, "ended_at"); err != nil {
		note("ended_at", Removed, err.Error())
	} else if !end.IsZero() {
		it.EndedAt = &end
	}
	it.Labels = labels(f, func(field, action, reason string) { note(field, action, reason) })
	it.Tags = tags(f, func(field, action, reason string) { note(field, action, reason) })
	return &it, problems, key
}

// identity reads a key, version or group: a string of at most maxIdentity
// printable characters (spaces included, no control or formatting ones).
func identity(f map[string]json.RawMessage, field string, required bool) (string, error) {
	s, err := stringField(f, field)
	if err != nil {
		return "", err
	}
	switch {
	case s == "" && required:
		return "", fmt.Errorf("%s is missing", field)
	case utf8.RuneCountInString(s) > maxIdentity:
		return "", fmt.Errorf("%s is longer than %d characters", field, maxIdentity)
	case strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 || !utf8.ValidString(s):
		return "", fmt.Errorf("%s has characters that are not printable", field)
	}
	return s, nil
}

// stringField reads an optional string; absent and null are "".
func stringField(f map[string]json.RawMessage, field string) (string, error) {
	raw, ok := f[field]
	if !ok || isNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s is not a string", field)
	}
	return s, nil
}

// timeField reads an optional RFC 3339 time; absent, null and "" are zero.
func timeField(f map[string]json.RawMessage, field string) (time.Time, error) {
	s, err := stringField(f, field)
	if err != nil || s == "" {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s is not an RFC 3339 time", field)
	}
	return t.UTC(), nil
}

// dataField reads the optional data: a JSON object, compacted, at most
// MaxData bytes.
func dataField(f map[string]json.RawMessage) (json.RawMessage, error) {
	raw, ok := f["data"]
	if !ok || isNull(raw) {
		return nil, nil
	}
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, errors.New("data is not a JSON object")
	}
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return nil, fmt.Errorf("data does not parse: %w", err)
	}
	if b.Len() > MaxData {
		return nil, fmt.Errorf("data is %d bytes, more than %d", b.Len(), MaxData)
	}
	return json.RawMessage(b.Bytes()), nil
}

// labels reads the optional labels: at most MaxLabels (the first by name),
// names like config's label rules, values strings cut to maxLine characters.
// Wrong labels are removed one by one.
func labels(f map[string]json.RawMessage, note func(field, action, reason string)) map[string]string {
	raw, ok := f["labels"]
	if !ok || isNull(raw) {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		note("labels", Removed, "labels is not a JSON object")
		return nil
	}
	names := slices.Sorted(maps.Keys(m))
	out := make(map[string]string, min(len(m), MaxLabels))
	for _, name := range names {
		field := "labels." + name
		switch {
		case !labelName(name):
			note("labels", Removed, fmt.Sprintf("%q is not a label name", name))
			continue
		case len(out) == MaxLabels:
			note(field, Removed, fmt.Sprintf("more than %d labels", MaxLabels))
			continue
		}
		var v string
		if err := json.Unmarshal(m[name], &v); err != nil {
			note(field, Removed, "the value is not a string")
			continue
		}
		clean := reviewer.Clean(v)
		if clean != v {
			note(field, Cut, "control characters were removed")
		}
		if c := cut(clean, maxLine); c != clean {
			note(field, Cut, fmt.Sprintf("longer than %d characters", maxLine))
			clean = c
		}
		out[name] = clean
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// tags reads the optional tags: a list of strings, each cleaned, cut to
// maxLine characters and kept once, at most MaxTags. A wrong tag is removed;
// an empty one is left out without a word.
func tags(f map[string]json.RawMessage, note func(field, action, reason string)) []string {
	raw, ok := f["tags"]
	if !ok || isNull(raw) {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		note("tags", Removed, "tags is not a list")
		return nil
	}
	var out []string
	for i, r := range list {
		field := fmt.Sprintf("tags[%d]", i)
		var s string
		if err := json.Unmarshal(r, &s); err != nil {
			note(field, Removed, "the tag is not a string")
			continue
		}
		t := strings.TrimSpace(inbox.OneLine(s))
		if t != strings.TrimSpace(s) {
			note(field, Cut, "control characters or line breaks were removed")
		}
		if c := cut(t, maxLine); c != t {
			note(field, Cut, fmt.Sprintf("longer than %d characters", maxLine))
			t = c
		}
		switch {
		case t == "", slices.Contains(out, t):
			continue
		case len(out) == MaxTags:
			note(field, Removed, fmt.Sprintf("more than %d tags", MaxTags))
			continue
		}
		out = append(out, t)
	}
	return out
}

// labelName accepts what config's label rules accept: [A-Za-z0-9_.-], 1 to
// 63 characters.
func labelName(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return false
		}
	}
	return true
}

// cut shortens s to at most max runes, ending a cut text with "…".
func cut(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:max-1]), " ") + "…"
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }
