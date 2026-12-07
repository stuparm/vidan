package source

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
)

var t0 = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func openJournal(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func item(key, version string) Item {
	return Item{Key: key, Version: version, Group: "g-" + key, Title: "t " + key, OccurredAt: t0}
}

func answer(items ...Item) Answer { return Answer{Items: items, Complete: true} }

// step is one poll in a fold test: the answer, and the events it must
// write, as "type key n".
type step struct {
	answer Answer
	want   []string
}

// runSteps applies each answer to s, committing every change, and checks
// the events.
func runSteps(t *testing.T, s *State, steps []step) []event.Event {
	t.Helper()
	var all []event.Event
	for i, st := range steps {
		c, err := s.Changes(st.answer, t0.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range c.Events {
			var p struct {
				Key string `json:"key"`
				N   int    `json:"n"`
			}
			if err := json.Unmarshal(e.Data, &p); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s %s %d", strings.TrimPrefix(string(e.Type), "item."), p.Key, p.N))
			if e.DedupKey != event.ItemKey("alerts", p.Key, p.N) || e.Subject.Item != "alerts/"+p.Key ||
				e.Source != event.TriggerSource("alerts") {
				t.Errorf("poll %d: event %+v", i, e)
			}
		}
		if strings.Join(got, ", ") != strings.Join(st.want, ", ") {
			t.Fatalf("poll %d: got [%s], want [%s]", i, strings.Join(got, ", "), strings.Join(st.want, ", "))
		}
		if err := s.Commit(c); err != nil {
			t.Fatal(err)
		}
		all = append(all, c.Events...)
	}
	return all
}

func TestFoldSeenChangedGone(t *testing.T) {
	runSteps(t, NewState("alerts"), []step{
		{answer(item("a", ""), item("b", "")), []string{"seen a 1", "seen b 1"}},
		{answer(item("a", ""), item("b", "")), nil},
		// A miss writes nothing; the second in a row is gone.
		{answer(item("a", "")), nil},
		{answer(item("a", "")), []string{"gone b 2"}},
		// Gone, then back: seen again, numbered on.
		{answer(item("a", ""), item("b", "")), []string{"seen b 3"}},
	})
}

func TestFoldMissResetsWhenBack(t *testing.T) {
	runSteps(t, NewState("alerts"), []step{
		{answer(item("a", "")), []string{"seen a 1"}},
		{answer(), nil},
		{answer(item("a", "")), nil},
		{answer(), nil}, // the count started again
		{answer(), []string{"gone a 2"}},
	})
}

// TestFoldVersions: A → B → A → B is four events with four keys (R43): a
// key of (type, version, generation) would drop the last two.
func TestFoldVersions(t *testing.T) {
	evs := runSteps(t, NewState("alerts"), []step{
		{answer(item("k", "A")), []string{"seen k 1"}},
		{answer(item("k", "B")), []string{"changed k 2"}},
		{answer(item("k", "A")), []string{"changed k 3"}},
		{answer(item("k", "B")), []string{"changed k 4"}},
	})
	keys := map[string]bool{}
	for _, e := range evs {
		keys[e.DedupKey] = true
	}
	if len(keys) != 4 {
		t.Errorf("%d distinct dedup keys, want 4", len(keys))
	}
}

// TestFoldSameVersionNewData: only the version tells a change. A new title,
// labels or data under the same version write nothing, not even a data file.
func TestFoldSameVersionNewData(t *testing.T) {
	s := NewState("alerts")
	first := item("k", "")
	first.Data = json.RawMessage(`{"v":1}`)
	runSteps(t, s, []step{{answer(first), []string{"seen k 1"}}})
	again := first
	again.Title, again.Labels, again.Data = "new title", map[string]string{"x": "y"}, json.RawMessage(`{"v":2}`)
	c, err := s.Changes(answer(again), t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Events) != 0 || len(c.Data) != 0 {
		t.Errorf("events %d, data %d, want none", len(c.Events), len(c.Data))
	}
}

// TestFoldUnreadable: an item the answer holds but had to drop (a wrong
// field, a valid key) is not missed, so one bad field is not gone + seen.
func TestFoldUnreadable(t *testing.T) {
	bad := Answer{Complete: true, Unreadable: map[string]bool{"a": true}}
	runSteps(t, NewState("alerts"), []step{
		{answer(item("a", "")), []string{"seen a 1"}},
		{bad, nil},
		{bad, nil},
		{bad, nil},
		{answer(item("a", "")), nil},
	})
}

func TestFoldEmptyPoll(t *testing.T) {
	runSteps(t, NewState("alerts"), []step{
		{answer(item("a", ""), item("b", "")), []string{"seen a 1", "seen b 1"}},
		{answer(), nil}, // one empty answer: nothing
		{answer(item("a", ""), item("b", "")), nil},
	})
}

// TestFoldUncommitted: Changes alone changes nothing; only Commit does.
func TestFoldUncommitted(t *testing.T) {
	s := NewState("alerts")
	for range 3 {
		c, err := s.Changes(answer(item("a", "")), t0)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Events) != 1 {
			t.Fatalf("events %d", len(c.Events))
		}
	}
}

// TestLoad: the state folded from the journal numbers on where the journal
// ends, and only from the source's own events; miss counts start at zero.
func TestLoad(t *testing.T) {
	ctx := context.Background()
	j := openJournal(t)
	s := NewState("alerts")
	evs := runSteps(t, s, []step{
		{answer(item("a", "A"), item("b", "")), []string{"seen a 1", "seen b 1"}},
		{answer(item("a", "B")), []string{"changed a 2"}}, // b missed once
		{answer(item("a", "B")), []string{"gone b 2"}},
		{answer(item("a", "B"), item("c", "")), []string{"seen c 1"}}, // c then missed once below
		{answer(item("a", "B")), nil},
	})
	other, err := NewState("tickets").Changes(answer(item("a", "Z")), t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.Append(ctx, append(evs, other.Events...)...); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(ctx, j, "alerts")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Present() != 2 {
		t.Errorf("present %d, want a and c", loaded.Present())
	}
	runSteps(t, loaded, []step{
		// c's miss before the restart is forgotten: without the restart,
		// this poll would make it gone.
		{answer(item("a", "C"), item("b", "")), []string{"changed a 3", "seen b 3"}},
		{answer(item("a", "C"), item("b", "")), []string{"gone c 2"}},
	})
}
