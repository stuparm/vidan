package event

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"time"
)

// Dedup keys make appends idempotent. An event observed again on the next poll,
// or produced again after a crash, carries the same key, and the journal drops
// it. Each producer builds keys with one of the functions below; the prefixes
// keep the key spaces apart.

// NodeKey keys an event that GitHub already identifies with a stable node ID:
// timeline items, pushes from the activity API, reviews, check runs.
func NodeKey(nodeID string) string { return "gh:" + nodeID }

// DerivedKey keys an event that vidan derives itself, for example by comparing
// two snapshots of a pull request. parts must make the event unique in time: a
// value that can flip back and forth must include what it belongs to, such as
// the head SHA or the revision ID, next to its old and new value.
func DerivedKey(t Type, s Subject, parts ...string) string {
	h := sha256.New()
	write := func(v string) {
		// Length-prefixed, so that ("a", "bc") and ("ab", "c") differ.
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	write(string(t))
	write(s.Repo)
	write(strconv.Itoa(s.PR))
	write(s.RevisionID)
	write(s.RunID)
	write(s.CheckID)
	write(s.FindingID)
	write(s.ActionID)
	// Written only when set, so that every key derived before the field
	// existed stays the same.
	if s.Notification != "" {
		write("notification")
		write(s.Notification)
	}
	if s.Job != "" {
		write("job")
		write(s.Job)
	}
	if s.Item != "" {
		write("item")
		write(s.Item)
	}
	for _, p := range parts {
		write(p)
	}
	return "d:" + hex.EncodeToString(h.Sum(nil))
}

// TimerKey keys the firing of a timer, so a timer fires once per schedule even
// if it is fired again after the laptop wakes up.
func TimerKey(kind, revisionID string, scheduledAt time.Time) string {
	return "timer:" + kind + ":" + revisionID + ":" + strconv.FormatInt(scheduledAt.UnixNano(), 10)
}

// TriggerKey keys a trigger by the stable ID its source gave the item, such as
// a chat message ID, so a trigger re-read after a crash is not counted twice.
func TriggerKey(source Source, itemID string) string {
	return string(source) + "/" + itemID
}
