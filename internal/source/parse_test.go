package source

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseEnvelope(t *testing.T) {
	item := `{"key":"a","occurred_at":"2026-12-07T10:00:00Z"}`
	many := "[" + strings.TrimSuffix(strings.Repeat(item+",", MaxItems+1), ",") + "]"
	cases := []struct {
		name, answer, want string
	}{
		{"not json", `items`, "not a JSON object"},
		{"a list", `[]`, "not a JSON object"},
		{"null", `null`, "not a JSON object"},
		{"trailing text", `{"items":[],"complete":true} x`, "not a JSON object"},
		{"no complete", `{"items":[]}`, "has no complete"},
		{"complete a string", `{"items":[],"complete":"true"}`, "not true or false"},
		{"complete null", `{"items":[],"complete":null}`, "not true or false"},
		{"stream", `{"items":[],"complete":false}`, "complete: false"},
		{"no items", `{"complete":true}`, "has no items"},
		{"items null", `{"items":null,"complete":true}`, "not a list"},
		{"items an object", `{"items":{},"complete":true}`, "not a list"},
		{"cursor a number", `{"items":[],"complete":true,"cursor":5}`, "cursor is not a string"},
		{"cursor too long", `{"items":[],"complete":true,"cursor":"` + strings.Repeat("c", MaxCursor+1) + `"}`, "cursor is longer"},
		{"too many items", `{"complete":true,"items":` + many + `}`, fmt.Sprintf("%d items, more than %d", MaxItems+1, MaxItems)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.answer))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error with %q", err, c.want)
			}
		})
	}
	if _, err := Parse([]byte(`{"items":[],"complete":false}`)); !errors.Is(err, ErrStream) {
		t.Errorf("a stream answer: %v, want ErrStream", err)
	}
}

func TestParseAccepts(t *testing.T) {
	exactly := "[" + strings.TrimSuffix(strings.Repeat(`{"key":"k","occurred_at":"2026-12-07T10:00:00Z"},`, 1), ",") + "]"
	a, err := Parse([]byte(`{"items":` + exactly + `,"complete":true,"cursor":"c1","protocol":1,"later_field":{"x":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !a.Complete || a.Cursor != "c1" || len(a.Items) != 1 || len(a.Problems) != 0 {
		t.Fatalf("got %+v", a)
	}
	// Exactly MaxItems is fine.
	var b strings.Builder
	for i := range MaxItems {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"key":"k%d","occurred_at":"2026-12-07T10:00:00Z"}`, i)
	}
	if a, err := Parse([]byte(`{"complete":true,"items":[` + b.String() + `]}`)); err != nil || len(a.Items) != MaxItems {
		t.Errorf("%d items: %d, %v", MaxItems, len(a.Items), err)
	}
	if a, err := Parse([]byte(`{"complete":true,"items":[],"cursor":null}`)); err != nil || a.Cursor != "" {
		t.Errorf("a null cursor: %+v, %v", a, err)
	}
}

func TestParseItem(t *testing.T) {
	a, err := Parse([]byte(`{"complete":true,"items":[{
		"key": "fp1@2026-12-07T10:00:00Z", "version": "v1", "group": "ApiDown/prod",
		"title": "API down\nin prod", "url": "https://alerts.example/a/1",
		"occurred_at": "2026-12-07T10:00:00+01:00", "ended_at": "2026-12-07T11:00:00Z",
		"labels": {"alertname": "ApiDown", "Severity": "critical"},
		"brief": "API down in prod since 10:00", "skip": "", "held_by": "someone",
		"data": { "annotations": { "summary": "down" } },
		"held": true, "unknown": [1, 2]
	}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Items) != 1 {
		t.Fatalf("items %+v, problems %+v", a.Items, a.Problems)
	}
	it := a.Items[0]
	want := Item{
		Key: "fp1@2026-12-07T10:00:00Z", Version: "v1", Group: "ApiDown/prod", Title: "API down in prod",
		URL: "https://alerts.example/a/1", OccurredAt: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC),
		Labels: map[string]string{"alertname": "ApiDown", "Severity": "critical"},
		Brief:  "API down in prod since 10:00", HeldBy: "someone",
	}
	if it.Key != want.Key || it.Version != want.Version || it.Group != want.Group || it.Title != want.Title ||
		it.URL != want.URL || !it.OccurredAt.Equal(want.OccurredAt) || it.OccurredAt.Location() != time.UTC ||
		it.Brief != want.Brief || it.HeldBy != want.HeldBy || it.Skip != "" || len(it.Labels) != 2 ||
		it.Labels["Severity"] != "critical" || it.EndedAt == nil || !it.EndedAt.Equal(time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("got %+v", it)
	}
	if string(it.Data) != `{"annotations":{"summary":"down"}}` {
		t.Errorf("data %s, want it compacted", it.Data)
	}
	// The title's line break is a cut, reported.
	if len(a.Problems) != 1 || a.Problems[0].Field != "title" || a.Problems[0].Action != Cut {
		t.Errorf("problems %+v", a.Problems)
	}
}

// TestParseItemSpaces: spaces and a trailing line break are tidied without
// a problem; a line break inside is one.
func TestParseItemSpaces(t *testing.T) {
	a, err := Parse([]byte(`{"complete":true,"items":[{"key":"k","occurred_at":"2026-12-07T10:00:00Z",
		"title":"  API  down\n","brief":"\tsummary\r\n","skip":"one\ntwo"}]}`))
	if err != nil || len(a.Items) != 1 {
		t.Fatal(a, err)
	}
	if it := a.Items[0]; it.Title != "API down" || it.Brief != "summary" || it.Skip != "one two" {
		t.Errorf("got %+v", it)
	}
	if len(a.Problems) != 1 || a.Problems[0].Field != "skip" {
		t.Errorf("problems %+v, want only skip's inner line break", a.Problems)
	}
	// A brief keeps the spaces inside it (a note's columns).
	a, err = Parse([]byte(`{"complete":true,"items":[{"key":"k","occurred_at":"2026-12-07T10:00:00Z",
		"brief":"  10:00:00 UTC   pod=a1b2c   shard=3 "}]}`))
	if err != nil || len(a.Items) != 1 || a.Items[0].Brief != "10:00:00 UTC   pod=a1b2c   shard=3" {
		t.Errorf("brief %q, %v", a.Items[0].Brief, err)
	}
}

func TestParseItemDefaults(t *testing.T) {
	a, err := Parse([]byte(`{"complete":true,"items":[{"key":"k1","occurred_at":"2026-12-07T10:00:00Z","title":"  ","data":null,"labels":null}]}`))
	if err != nil || len(a.Items) != 1 {
		t.Fatal(a, err)
	}
	if it := a.Items[0]; it.Group != "k1" || it.Title != "k1" || it.Data != nil || it.Labels != nil {
		t.Errorf("got %+v: group and title default to the key", it)
	}
}

// TestParseItemDropped: an item with a wrong key, version, group, start or
// data is left out; with a valid key, its key is Unreadable (there, but not
// usable), so it is not taken for gone.
func TestParseItemDropped(t *testing.T) {
	long := strings.Repeat("x", maxIdentity+1)
	big := `{"b":"` + strings.Repeat("d", MaxData) + `"}`
	cases := []struct {
		name, item, field, reason string
		keyValid                  bool
	}{
		{"not an object", `"k"`, "", "not a JSON object", false},
		{"no key", `{"occurred_at":"2026-12-07T10:00:00Z"}`, "key", "key is missing", false},
		{"key a number", `{"key":5,"occurred_at":"2026-12-07T10:00:00Z"}`, "key", "not a string", false},
		{"key too long", `{"key":"` + long + `","occurred_at":"2026-12-07T10:00:00Z"}`, "key", "longer than 200", false},
		{"key with a line break", `{"key":"a\nb","occurred_at":"2026-12-07T10:00:00Z"}`, "key", "not printable", false},
		{"key with a zero-width space", `{"key":"a​b","occurred_at":"2026-12-07T10:00:00Z"}`, "key", "not printable", false},
		{"version with a tab", `{"key":"k","version":"v\t1","occurred_at":"2026-12-07T10:00:00Z"}`, "version", "not printable", true},
		{"group too long", `{"key":"k","group":"` + long + `","occurred_at":"2026-12-07T10:00:00Z"}`, "group", "longer than 200", true},
		{"no start", `{"key":"k"}`, "occurred_at", "missing", true},
		{"start not a time", `{"key":"k","occurred_at":"yesterday"}`, "occurred_at", "not an RFC 3339 time", true},
		{"data a list", `{"key":"k","occurred_at":"2026-12-07T10:00:00Z","data":[1]}`, "data", "not a JSON object", true},
		{"data a string", `{"key":"k","occurred_at":"2026-12-07T10:00:00Z","data":"{}"}`, "data", "not a JSON object", true},
		{"data too big", `{"key":"k","occurred_at":"2026-12-07T10:00:00Z","data":` + big + `}`, "data", "more than", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := Parse([]byte(`{"complete":true,"items":[` + c.item + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			if len(a.Items) != 0 || len(a.Problems) != 1 {
				t.Fatalf("items %+v, problems %+v", a.Items, a.Problems)
			}
			p := a.Problems[0]
			if p.Action != Dropped || p.Field != c.field || !strings.Contains(p.Reason, c.reason) {
				t.Errorf("problem %+v, want dropped %s: %s", p, c.field, c.reason)
			}
			if a.Unreadable["k"] != c.keyValid {
				t.Errorf("unreadable %v, want k there: %v", a.Unreadable, c.keyValid)
			}
		})
	}
}

func TestParseItemCutAndRemoved(t *testing.T) {
	labels := map[string]any{"ok": strings.Repeat("v", maxLine+5), "bad key!": "x", "num": 5, "ctl": "a\x1bb"}
	for i := range MaxLabels {
		labels[fmt.Sprintf("z%02d", i)] = "v"
	}
	lj, _ := json.Marshal(labels)
	a, err := Parse([]byte(`{"complete":true,"items":[{"key":"k","occurred_at":"2026-12-07T10:00:00Z",
		"title":"` + strings.Repeat("t", maxTitle+1) + `","url":"javascript:alert(1)","ended_at":"soon",
		"brief":"b\u0007","skip":7,"labels":` + string(lj) + `}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Items) != 1 {
		t.Fatalf("problems %+v", a.Problems)
	}
	it := a.Items[0]
	if n := len([]rune(it.Title)); n != maxTitle || !strings.HasSuffix(it.Title, "…") {
		t.Errorf("title of %d characters: %q", n, it.Title)
	}
	if it.URL != "" || it.EndedAt != nil || it.Skip != "" || it.Brief != "b" {
		t.Errorf("url %q, ended %v, skip %q, brief %q", it.URL, it.EndedAt, it.Skip, it.Brief)
	}
	if len(it.Labels) != MaxLabels {
		t.Errorf("%d labels, want %d", len(it.Labels), MaxLabels)
	}
	if v := it.Labels["ok"]; len([]rune(v)) != maxLine {
		t.Errorf("label ok of %d characters", len([]rune(v)))
	}
	if v := it.Labels["ctl"]; v != "ab" {
		t.Errorf("label ctl %q, want control characters removed", v)
	}
	if _, ok := it.Labels["bad key!"]; ok {
		t.Error("a bad label name was kept")
	}
	got := map[string]string{}
	for _, p := range a.Problems {
		got[p.Field] = p.Action
	}
	for field, action := range map[string]string{"title": Cut, "url": Removed, "ended_at": Removed, "brief": Cut,
		"skip": Removed, "labels.ok": Cut, "labels.num": Removed, "labels.ctl": Cut, "labels": Removed} {
		if got[field] != action {
			t.Errorf("%s: %q, want %q (all: %+v)", field, got[field], action, a.Problems)
		}
	}
	if d, c, r := a.Counts(); d != 0 || c == 0 || r == 0 {
		t.Errorf("counts %d %d %d", d, c, r)
	}
}

func TestParseDuplicateKeys(t *testing.T) {
	a, err := Parse([]byte(`{"complete":true,"items":[
		{"key":"k","title":"first","occurred_at":"2026-12-07T10:00:00Z"},
		{"key":"k","title":"second","occurred_at":"2026-12-07T10:00:00Z"},
		{"key":"k","title":"third"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Items) != 1 || a.Items[0].Title != "first" {
		t.Fatalf("items %+v", a.Items)
	}
	if len(a.Problems) != 2 || a.Problems[0].Index != 1 || !strings.Contains(a.Problems[0].Reason, "same key") ||
		a.Problems[1].Index != 2 {
		t.Errorf("problems %+v", a.Problems)
	}
}

// TestParseTags: tags are a list of strings, each tidied, cut and kept once,
// at most MaxTags; a wrong tag is removed, a wrong list too.
func TestParseTags(t *testing.T) {
	long := strings.Repeat("t", maxLine+5)
	many := make([]string, MaxTags+3)
	for i := range many {
		many[i] = fmt.Sprintf("tag %02d", i)
	}
	mj, _ := json.Marshal(many)
	a, err := Parse([]byte(`{"complete":true,"items":[
		{"key":"k","occurred_at":"2026-12-07T10:00:00Z","tags":["Area/Server"," bug ","bug","",7,"a\nb","` + long + `"]},
		{"key":"j","occurred_at":"2026-12-07T10:00:00Z","tags":"bug"},
		{"key":"m","occurred_at":"2026-12-07T10:00:00Z","tags":` + string(mj) + `}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Items) != 3 {
		t.Fatalf("problems %+v", a.Problems)
	}
	got := a.Items[0].Tags
	if len(got) != 4 || got[0] != "Area/Server" || got[1] != "bug" || got[2] != "a b" || len([]rune(got[3])) != maxLine {
		t.Errorf("tags %q", got)
	}
	if a.Items[1].Tags != nil {
		t.Errorf("tags that are not a list: %q", a.Items[1].Tags)
	}
	if n := len(a.Items[2].Tags); n != MaxTags {
		t.Errorf("%d tags, want %d", n, MaxTags)
	}
	problems := map[string]string{}
	for _, p := range a.Problems {
		problems[p.Key+" "+p.Field] = p.Action
	}
	for field, action := range map[string]string{"k tags[4]": Removed, "k tags[5]": Cut, "k tags[6]": Cut, "j tags": Removed,
		fmt.Sprintf("m tags[%d]", MaxTags): Removed} {
		if problems[field] != action {
			t.Errorf("%s: %q, want %q (all: %+v)", field, problems[field], action, a.Problems)
		}
	}
	if _, ok := problems["k tags[1]"]; ok {
		t.Error("spaces around a tag were reported")
	}
}
