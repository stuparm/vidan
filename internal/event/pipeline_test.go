package event

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDerivedKeyUnchangedWithNotification(t *testing.T) {
	// Pinned from before Subject.Job and Subject.Item existed.
	const want = "d:aa59a397c25ead989fa5538f519500442a73341c9423b5423d2a4c088656680c"
	s := Subject{Repo: "acme/api", PR: 7, RunID: "run1", Notification: "n1"}
	if got := DerivedKey(TypeNotificationCreated, s, "x"); got != want {
		t.Fatalf("DerivedKey changed for a notification subject: %s, want %s", got, want)
	}
	withJob, withItem := s, s
	withJob.Job, withItem.Item = "j1", "alerts/k1"
	if DerivedKey(TypeNotificationCreated, withJob, "x") == want || DerivedKey(TypeNotificationCreated, withItem, "x") == want {
		t.Error("a job or an item did not change the key")
	}
	// The same text as a job or as an item gives different keys.
	if DerivedKey("t", Subject{Job: "x"}) == DerivedKey("t", Subject{Item: "x"}) {
		t.Error("a job and an item with the same text share a key")
	}
}

func TestSeqKeys(t *testing.T) {
	k := ItemKey("alerts", "fp@2026", 1)
	if !strings.HasPrefix(k, "seq:") || k != ItemKey("alerts", "fp@2026", 1) {
		t.Fatalf("ItemKey = %s: not stable or not in its key space", k)
	}
	for name, other := range map[string]string{
		"next n":         ItemKey("alerts", "fp@2026", 2),
		"split moved":    ItemKey("alert", "sfp@2026", 1),
		"another source": ItemKey("tickets", "fp@2026", 1),
		"a job":          JobKey("alerts", 1),
	} {
		if other == k {
			t.Errorf("%s: same key", name)
		}
	}
	if JobKey("j", 1) == JobKey("j", 2) {
		t.Error("two events of a job share a key")
	}
}

var jobIDRE = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[a-z0-9-]{1,20}-[a-z0-9-]{1,24}-[0-9a-f]{6}$`)

func TestJobID(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 30, 5, 0, time.FixedZone("CET", 3600))
	id := JobID(at, "team-alerts", "ApiServerPanic{cluster=eu}", JobTriage)
	// The group's slug is cut to 24 characters.
	if !jobIDRE.MatchString(id) || !strings.HasPrefix(id, "20261207T113005Z-team-alerts-apiserverpanic-cluster-e-") {
		t.Errorf("JobID = %q: not the UTC time, the pipeline and the group", id)
	}
	if JobID(at, "p", "g", JobTriage) != JobID(at, "p", "g", JobTriage) {
		t.Error("JobID is not stable")
	}
	for _, group := range []string{
		"", " ", "a b; rm -rf /", "$(whoami)", "`id`", "../../etc", "a/b", "Ünïcödé ✓", "a\nb",
		strings.Repeat("x", 300), "--flag", "-", "a&&b|c>d",
	} {
		id := JobID(at, "pipe line", group, JobSkip)
		if !jobIDRE.MatchString(id) {
			t.Errorf("JobID(%q) = %q: not plain", group, id)
		}
		if strings.Contains(id, "..") || strings.Contains(id, "--") {
			t.Errorf("JobID(%q) = %q: a .. or a -- in it", group, id)
		}
	}
	// Groups that slug the same still get different IDs.
	if JobID(at, "p", "a b", JobTriage) == JobID(at, "p", "a-b", JobTriage) {
		t.Error("two groups with the same slug share an ID")
	}
	// One poll can queue a triage and a note of the same group.
	if JobID(at, "p", "g", JobTriage) == JobID(at, "p", "g", JobSkip) || JobID(at, "p", "g", JobRepeat) == JobID(at, "p", "g", JobSkip) {
		t.Error("two kinds of job of one group at one time share an ID")
	}
}

func TestPipelineSchemaAndSkips(t *testing.T) {
	for _, ty := range PipelineTypes {
		if SchemaVersion(ty) != 1 {
			t.Errorf("%s: schema version %d", ty, SchemaVersion(ty))
		}
		if !slices.Contains(ReviewLaneSkips, ty) {
			t.Errorf("%s is not skipped by the review lane", ty)
		}
	}
	for _, ty := range ReportTypes {
		if !slices.Contains(ReviewLaneSkips, ty) {
			t.Errorf("%s is not skipped by the review lane", ty)
		}
	}
	if len(ReportTypes) != 2 {
		t.Errorf("ReportTypes was changed: %v", ReportTypes)
	}
}
