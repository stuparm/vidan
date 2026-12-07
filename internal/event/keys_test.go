package event

import (
	"strings"
	"testing"
	"time"
)

func TestDerivedKey(t *testing.T) {
	subject := Subject{Repo: "acme/api", PR: 7}
	base := DerivedKey("pr.mergeable_changed", subject, "sha1", "unknown", "true")

	if again := DerivedKey("pr.mergeable_changed", subject, "sha1", "unknown", "true"); again != base {
		t.Fatalf("same input gave different keys: %s vs %s", base, again)
	}

	different := map[string]string{
		"type":        DerivedKey("ci.changed", subject, "sha1", "unknown", "true"),
		"subject":     DerivedKey("pr.mergeable_changed", Subject{Repo: "acme/api", PR: 8}, "sha1", "unknown", "true"),
		"revision":    DerivedKey("pr.mergeable_changed", Subject{Repo: "acme/api", PR: 7, RevisionID: "r1"}, "sha1", "unknown", "true"),
		"parts":       DerivedKey("pr.mergeable_changed", subject, "sha2", "unknown", "true"),
		"parts order": DerivedKey("pr.mergeable_changed", subject, "sha1", "true", "unknown"),
	}
	for name, key := range different {
		if key == base {
			t.Errorf("changing %s did not change the key", name)
		}
	}

	if DerivedKey("t", Subject{}, "a", "bc") == DerivedKey("t", Subject{}, "ab", "c") {
		t.Error(`parts ("a", "bc") and ("ab", "c") collide`)
	}
}

func TestDerivedKeyUnchangedByNewSubjectFields(t *testing.T) {
	// Pinned from before Subject.Notification existed: a key that changes
	// would let the journal record an observed fact twice.
	const want = "d:b9c12ce77480ce607db8f5fad28bc3610b9c3fa00132ffe20b41b60221021ecf"
	got := DerivedKey("pr.mergeability_changed", Subject{Repo: "acme/api", PR: 7, RevisionID: "r1", RunID: "run1"}, "sha1", "UNKNOWN")
	if got != want {
		t.Fatalf("DerivedKey changed for an existing subject: %s, want %s", got, want)
	}
	withNotification := Subject{Repo: "acme/api", PR: 7, RevisionID: "r1", RunID: "run1", Notification: "n1"}
	if DerivedKey("pr.mergeability_changed", withNotification, "sha1", "UNKNOWN") == want {
		t.Error("a notification ID did not change the key")
	}
}

func TestTimerKey(t *testing.T) {
	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	if TimerKey("quiet_period", "r1", at) == TimerKey("quiet_period", "r1", at.Add(time.Nanosecond)) {
		t.Error("two schedules of the same timer share a key")
	}
	if TimerKey("quiet_period", "r1", at) != TimerKey("quiet_period", "r1", at.In(time.FixedZone("CET", 3600))) {
		t.Error("the same instant in another time zone gave another key")
	}
}

func TestKeySpacesDoNotOverlap(t *testing.T) {
	keys := []string{
		NodeKey("X"),
		DerivedKey("X", Subject{}),
		TimerKey("X", "X", time.Unix(0, 0)),
		TriggerKey(TriggerSource("X"), "X"),
		ItemKey("X", "X", 1),
	}
	prefixes := []string{"gh:", "d:", "timer:", "trigger:", "seq:"}
	for i, key := range keys {
		for j, prefix := range prefixes {
			has := strings.HasPrefix(key, prefix)
			if has != (i == j) {
				t.Errorf("key %q and prefix %q: has=%v", key, prefix, has)
			}
		}
	}
}
