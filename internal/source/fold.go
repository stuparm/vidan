package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
)

// MissesToGone is how many complete polls in a row must miss an item before
// it is gone: one answer that leaves an item out (a source's hiccup) writes
// nothing.
const MissesToGone = 2

// State is what the journal says about one source's items: for each key, the
// number of its last event, its version and whether it is there. The miss
// counts are kept only in memory, since a poll that misses an item the first
// time writes no event: a restart starts them again from zero.
type State struct {
	source string
	items  map[string]*known
}

type known struct {
	n       int // the number of the item's last event
	version string
	present bool
	misses  int
}

// itemTypes are the event types of items.
var itemTypes = []event.Type{event.TypeItemSeen, event.TypeItemChanged, event.TypeItemGone}

// Load folds the journal's item events of the source into its State.
func Load(ctx context.Context, j *journal.Journal, source string) (*State, error) {
	evs, err := j.Read(ctx, journal.Query{Types: itemTypes})
	if err != nil {
		return nil, err
	}
	s := NewState(source)
	for _, e := range evs {
		if e.Source != event.TriggerSource(source) {
			continue
		}
		if err := s.apply(e); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// NewState is the State of a source with no events.
func NewState(source string) *State {
	return &State{source: source, items: map[string]*known{}}
}

// apply folds one item event of the source into s.
func (s *State) apply(e event.Event) error {
	var p struct {
		Key     string `json:"key"`
		N       int    `json:"n"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return fmt.Errorf("source %s: read %s (seq %d): %w", s.source, e.Type, e.Seq, err)
	}
	k := s.items[p.Key]
	if k == nil {
		k = &known{}
		s.items[p.Key] = k
	}
	k.n, k.version, k.misses = p.N, p.Version, 0
	k.present = e.Type != event.TypeItemGone
	return nil
}

// Changes are what one answer changes: the events to write, the items'
// data by SHA-256, and the miss counts to keep once the events are written.
type Changes struct {
	Events []event.Event
	Data   map[string][]byte
	// N is the number of each answered item's last event, counting Events.
	N      map[string]int
	misses map[string]int
}

// PresentKeys returns the keys of the items that are there: those not gone,
// which counts one missed fewer than MissesToGone times in a row.
func (s *State) PresentKeys() map[string]bool {
	out := map[string]bool{}
	for key, k := range s.items {
		if k.present {
			out[key] = true
		}
	}
	return out
}

// Changes compares a complete answer with s. An item that is new, or back
// after it was gone, is seen; one with another version is changed (nothing
// else counts: a new title, labels, tags or data under the same version write
// nothing); one the answer misses MissesToGone times in a row is gone. An
// item the answer has but dropped (Answer.Unreadable) is not missed. s is
// not changed: Commit applies the changes once they are in the journal.
func (s *State) Changes(a Answer, at time.Time) (Changes, error) {
	c := Changes{Data: map[string][]byte{}, N: make(map[string]int, len(a.Items)), misses: map[string]int{}}
	inAnswer := make(map[string]bool, len(a.Items))
	for _, it := range a.Items {
		inAnswer[it.Key] = true
		k := s.items[it.Key]
		var typ event.Type
		switch {
		case k == nil || !k.present:
			typ = event.TypeItemSeen
		case k.version != it.Version:
			typ = event.TypeItemChanged
		default:
			c.N[it.Key] = k.n
			continue
		}
		n := 1
		if k != nil {
			n = k.n + 1
		}
		c.N[it.Key] = n
		p := event.Item{
			Source: s.source, Key: it.Key, N: n, Version: it.Version, Group: it.Group, Title: it.Title,
			URL: it.URL, OccurredAt: it.OccurredAt, EndedAt: it.EndedAt, Labels: it.Labels,
			Tags: it.Tags, Brief: it.Brief, Skip: it.Skip, HeldBy: it.HeldBy,
		}
		if it.Data != nil {
			sum := sha256.Sum256(it.Data)
			p.DataSHA = hex.EncodeToString(sum[:])
			c.Data[p.DataSHA] = it.Data
		}
		e, err := s.event(typ, it.Key, n, p, at)
		if err != nil {
			return Changes{}, err
		}
		c.Events = append(c.Events, e)
	}
	for _, key := range sortedKeys(s.items) {
		k := s.items[key]
		if !k.present || inAnswer[key] || a.Unreadable[key] {
			continue
		}
		if k.misses+1 < MissesToGone {
			c.misses[key] = k.misses + 1
			continue
		}
		e, err := s.event(event.TypeItemGone, key, k.n+1,
			event.ItemGone{Source: s.source, Key: key, N: k.n + 1, Version: k.version}, at)
		if err != nil {
			return Changes{}, err
		}
		c.Events = append(c.Events, e)
	}
	return c, nil
}

// Commit applies changes whose events are all in the journal.
func (s *State) Commit(c Changes) error {
	for _, e := range c.Events {
		if err := s.apply(e); err != nil {
			return err
		}
	}
	for key, k := range s.items {
		if k.present {
			k.misses = c.misses[key] // present in the answer, or missed fewer times than MissesToGone
		}
	}
	return nil
}

// Present returns how many items are there.
func (s *State) Present() int {
	n := 0
	for _, k := range s.items {
		if k.present {
			n++
		}
	}
	return n
}

// event builds an item event of the source at the time of the poll.
func (s *State) event(typ event.Type, key string, n int, payload any, at time.Time) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		DedupKey:      event.ItemKey(s.source, key, n),
		Type:          typ,
		SchemaVersion: event.SchemaVersion(typ),
		OccurredAt:    at,
		Subject:       event.Subject{Item: event.ItemRef(s.source, key)},
		Source:        event.TriggerSource(s.source),
		Actor:         "vidan",
		Agent:         event.AgentVidan,
		Data:          data,
	}, nil
}

func sortedKeys(m map[string]*known) []string { return slices.Sorted(maps.Keys(m)) }
