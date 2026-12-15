// Package source runs sources and records what they return. A source is an
// executable vidan runs on a timer; each thing it reports (an alert, a
// ticket) is an item. vidan writes item.seen when an item appears or comes
// back, item.changed when its version changes, and item.gone when a source
// that returns its whole set stops reporting it (docs/sources.md).
//
// The protocol, version 1: vidan starts the source's command with one JSON
// request on stdin, {"op": "poll", "protocol": 1, "cursor": ..., "now": ...},
// and reads one JSON answer from stdout, {"items": [...], "cursor": ...,
// "complete": true}. complete true says the items are the whole current set,
// so a key that is missing is gone. A source that answers complete false
// returns only changes (a stream); vidan refuses those for now.
package source

import (
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// Protocol is the version of the source protocol vidan speaks.
const Protocol = 1

// Limits of the protocol. An answer over a limit of its own (its size, its
// item count, its cursor) fails the poll; an item over one is dropped, or the
// field is shortened (Problem).
const (
	MaxAnswer = 8 << 20  // bytes of stdout
	MaxStderr = 4 << 10  // bytes of stderr kept for the log
	MaxItems  = 2000     // items in one answer
	MaxCursor = 4 << 10  // bytes
	MaxData   = 64 << 10 // bytes of an item's data, compacted
	MaxLabels = 64
	MaxTags   = 64

	maxIdentity = 200 // runes of a key, version or group
	maxTitle    = 200 // runes
	maxBrief    = 300 // runes
	maxLine     = 200 // runes of skip, held_by, a label's value and a tag
)

// Request is what vidan writes to a source's stdin.
type Request struct {
	Op       string    `json:"op"` // "poll"
	Protocol int       `json:"protocol"`
	Cursor   string    `json:"cursor"` // what the source answered last time, "" the first time
	Now      time.Time `json:"now"`
}

// Item is an item as vidan accepted it from a source. Key, Version and Group
// are exactly as the source sent them; the other text is cleaned and cut.
type Item struct {
	Key        string            `json:"key"`
	Version    string            `json:"version,omitempty"`
	Group      string            `json:"group"`
	Title      string            `json:"title"`
	URL        string            `json:"url,omitempty"`
	OccurredAt time.Time         `json:"occurred_at"`
	EndedAt    *time.Time        `json:"ended_at,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	// Tags are names the item carries, without values, such as a ticket's
	// labels: as the source sent them, cleaned, without repeats.
	Tags   []string `json:"tags,omitempty"`
	Brief  string   `json:"brief,omitempty"`
	Skip   string   `json:"skip,omitempty"`
	HeldBy string   `json:"held_by,omitempty"`
	// Data is a JSON object the source attaches for the pipeline's runs,
	// compacted; nil when the source sent none.
	Data json.RawMessage `json:"data,omitempty"`
}

// Answer is a source's answer to a poll, checked.
type Answer struct {
	Items    []Item `json:"items"`
	Cursor   string `json:"cursor,omitempty"`
	Complete bool   `json:"complete"`
	// Problems are the items dropped and the fields cut or removed.
	Problems []Problem `json:"problems,omitempty"`
	// Unreadable are the keys of items that were dropped although their key
	// was valid: the item is there, only something else in it is wrong.
	Unreadable map[string]bool `json:"-"`
}

// What a problem did to an item.
const (
	Dropped = "dropped" // the item was left out
	Cut     = "cut"     // the field was shortened or cleaned
	Removed = "removed" // the field was left out
)

// Problem is something wrong in one item of an answer.
type Problem struct {
	Index  int    `json:"index"`         // the item's position in the answer, from 0
	Key    string `json:"key,omitempty"` // the item's key, when it has a valid one
	Field  string `json:"field,omitempty"`
	Action string `json:"action"` // Dropped, Cut or Removed
	Reason string `json:"reason"`
}

// Counts returns how many problems dropped, cut and removed something.
func (a Answer) Counts() (dropped, cut, removed int) {
	for _, p := range a.Problems {
		switch p.Action {
		case Dropped:
			dropped++
		case Cut:
			cut++
		case Removed:
			removed++
		}
	}
	return dropped, cut, removed
}

// Strings returns every string in the JSON value raw (an item's data, or a
// tool's result), object keys in order; none when raw is not JSON.
func Strings(raw []byte) []string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return stringsIn(v)
}

func stringsIn(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, stringsIn(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, k := range slices.Sorted(maps.Keys(v)) {
			out = append(out, stringsIn(v[k])...)
		}
		return out
	}
	return nil
}
