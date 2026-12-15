package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
)

var t0 = time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

func openJournal(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

// succeeded is a report with every field set.
func succeeded(runID string) reviewer.Report {
	r := reviewer.Report{
		RunID: runID, Status: event.RunSucceeded, Reviewer: Reviewer, Repo: "Acme/API", Number: 7, Title: "fix: things",
		URL: "https://github.com/Acme/API/pull/7", Kind: "merged", HeadSHA: strings.Repeat("a", 40),
		MergeBase: strings.Repeat("b", 40), ReviewAt: t0.Add(-time.Hour), Skills: []string{"general", "radius"},
		SetHash: "abc123", MinSeverity: "P2", Model: "claude-opus", CLIVersion: "2.1.323", StartedAt: t0, DurationMS: 44_123,
		Turns: 11, CostUSD: 0.79, Tokens: event.Tokens{Input: 10, Output: 4124, CacheRead: 441699, CacheWrite: 77744},
		Summary: "It changes things.",
		Findings: []reviewer.Finding{
			{Rule: "general/G1", Severity: "P1", Path: "a.go", LineStart: 3, LineEnd: 5, Symbol: "Do", Title: "Bug",
				Body: "It breaks.", Evidence: []reviewer.Evidence{{Source: "a.go:4", Detail: "nil deref"}}},
			{Rule: "general/G2", Severity: "P3", Path: "b.go", LineStart: 1, LineEnd: 1, Title: "Nit", Body: "Minor.",
				Evidence: []reviewer.Evidence{}},
		},
		Sections: []reviewer.Section{
			{Skill: "radius", Title: "Blast radius", Markdown: "| a | b |",
				Tags: reviewer.Tags{Services: []string{"api"}, EntryPoints: []string{"GET /orders"}, Alerts: []string{}}},
			{Skill: "general", Title: "Context", Markdown: "Why."},
		},
		NotChecked: []string{"the retry path"},
		Rejected: []reviewer.Rejected{{Reason: "names a file the diff does not touch",
			Finding: reviewer.Finding{Rule: "general/G1", Severity: "P2", Path: "c.go", LineStart: 1, LineEnd: 2, Title: "Elsewhere"}}},
	}
	r.Normalize()
	return r
}

func failed(runID string) reviewer.Report {
	r := reviewer.Report{
		RunID: runID, Status: event.RunAbandoned, ErrorKind: event.ErrorStopped, Error: "the run was stopped: context canceled", Reviewer: Reviewer,
		Repo: "Acme/API", Number: 7, Title: "fix: things", URL: "https://github.com/Acme/API/pull/7", Kind: "open",
		HeadSHA: strings.Repeat("c", 40), MergeBase: strings.Repeat("b", 40), ReviewAt: t0, Skills: []string{"general"},
		SetHash: "abc123", CLIVersion: "2.1.323", StartedAt: t0.Add(time.Hour), DurationMS: 2_000,
	}
	r.Normalize()
	return r
}

func record(t *testing.T, j *journal.Journal, r reviewer.Report) {
	t.Helper()
	evs, err := Events(Record{Report: r, Model: "opus", Versions: map[string]string{"vidan": "test", "claude": "2.1.323"},
		FinishedAt: r.StartedAt.Add(time.Minute), Files: map[string]string{"review/result.json": "00ff"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.Write(context.Background(), journal.Batch{Events: evs}); err != nil {
		t.Fatal(err)
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func load(t *testing.T, j *journal.Journal, runID string) reviewer.Report {
	t.Helper()
	if err := Sync(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	r, err := Load(context.Background(), j, runID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoundTrip(t *testing.T) {
	j := openJournal(t)
	for _, want := range []reviewer.Report{succeeded("run1"), failed("run2")} {
		record(t, j, want)
		if got := load(t, j, want.RunID); asJSON(t, got) != asJSON(t, want) {
			t.Errorf("read back:\n%s\nrecorded:\n%s", asJSON(t, got), asJSON(t, want))
		}
	}
}

func TestEvents(t *testing.T) {
	r := succeeded("run1")
	evs, err := Events(Record{Report: r, FinishedAt: t0.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range evs {
		if err := e.Validate(); err != nil {
			t.Error(err)
		}
		got = append(got, string(e.Type)+" "+string(e.Source)+" "+e.Subject.FindingID)
	}
	want := []string{"run.started cli ", "finding.reported reviewer run1/f1", "finding.reported reviewer run1/f2",
		"section.reported reviewer ", "section.reported reviewer ", "run.finished cli "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("events = %q, want %q", got, want)
	}
	if evs[3].DedupKey == evs[4].DedupKey {
		t.Error("two sections share a dedup key")
	}
	if !evs[0].OccurredAt.Equal(t0) || !evs[5].OccurredAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("times %s, %s", evs[0].OccurredAt, evs[5].OccurredAt)
	}
}

func TestRecordingTwiceIsOneRun(t *testing.T) {
	j := openJournal(t)
	record(t, j, succeeded("run1"))
	record(t, j, succeeded("run1"))
	evs, err := j.Read(context.Background(), journal.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 6 {
		t.Errorf("%d events, want the 6 of one run", len(evs))
	}
}

// setVersion sets the version the tables say they were built with.
func setVersion(t *testing.T, j *journal.Journal, v int) {
	t.Helper()
	err := j.Update(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE review_sync SET version = ? WHERE id = 1`, v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, j *journal.Journal, query string) int {
	t.Helper()
	var n int
	err := j.View(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, query).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRebuildAndRefuse(t *testing.T) {
	j := openJournal(t)
	ctx := context.Background()
	want := succeeded("run1")
	record(t, j, want)
	load(t, j, "run1")

	// Built by an older vidan: the rows go and come back from the events.
	err := j.Update(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE review_findings SET finding = '{"rule":"stale"}'`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	setVersion(t, j, Version-1)
	if got := load(t, j, "run1"); asJSON(t, got) != asJSON(t, want) {
		t.Errorf("after a rebuild:\n%s", asJSON(t, got))
	}
	if n := count(t, j, `SELECT version FROM review_sync`); n != Version {
		t.Errorf("version %d after the rebuild, want %d", n, Version)
	}

	// Built by a newer vidan: refused, and nothing changes.
	setVersion(t, j, Version+1)
	if err := Sync(ctx, j); !errors.Is(err, ErrNewer) {
		t.Errorf("Sync = %v, want ErrNewer", err)
	}
	record(t, j, failed("run2"))
	if err := Sync(ctx, j); !errors.Is(err, ErrNewer) {
		t.Errorf("Sync with new events = %v, want ErrNewer", err)
	}
	if n := count(t, j, `SELECT count(*) FROM reviews`); n != 1 {
		t.Errorf("%d runs after a refused sync, want 1", n)
	}
	if n := count(t, j, `SELECT count(*) FROM events`); n != 6+2 {
		t.Errorf("%d events, want them untouched (8)", n)
	}
}

func TestSyncIsIncremental(t *testing.T) {
	j := openJournal(t)
	ctx := context.Background()
	record(t, j, succeeded("run1"))
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	mark := count(t, j, `SELECT seq FROM review_sync`)
	if mark != 6 {
		t.Errorf("mark %d, want 6", mark)
	}
	// Events of other types move nothing.
	other := event.Event{DedupKey: "x", Type: event.TypeHeadChanged, SchemaVersion: 1, Subject: event.Subject{Repo: "Acme/API", PR: 7},
		Source: event.SourceGitHub, Actor: "dev", Agent: event.AgentHuman, Data: json.RawMessage(`{}`)}
	if _, err := j.Append(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got := count(t, j, `SELECT seq FROM review_sync`); got != mark {
		t.Errorf("mark %d after other events, want %d", got, mark)
	}
	record(t, j, failed("run2"))
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	if n := count(t, j, `SELECT count(*) FROM reviews`); n != 2 {
		t.Errorf("%d runs, want 2", n)
	}
	if n := count(t, j, `SELECT count(*) FROM review_findings`); n != 2 {
		t.Errorf("%d findings, want 2", n)
	}
}

func TestDaemonRuns(t *testing.T) {
	j := openJournal(t)
	ctx := context.Background()
	mk := func(key string, t event.Type, version int, runID string, at time.Time, data string) event.Event {
		return event.Event{DedupKey: key, Type: t, SchemaVersion: version, OccurredAt: at,
			Subject: event.Subject{Repo: "acme/api", PR: 7, RunID: runID}, Source: event.SourceEngine, Actor: "me",
			Agent: event.AgentVidan, Data: json.RawMessage(data)}
	}
	// A version 1 noop run, abandoned and then finished again (the first
	// finish wins), and a version 2 run of another reviewer.
	if _, err := j.Append(ctx,
		mk("1", event.TypeRunStarted, 1, "d1", t0, `{"head_sha":"h1","reviewer":"noop","attempt":1,"position":1}`),
		mk("2", event.TypeRunFinished, 1, "d1", t0.Add(time.Minute), `{"head_sha":"h1","status":"abandoned"}`),
		mk("3", event.TypeRunFinished, 1, "d1", t0.Add(2*time.Minute), `{"head_sha":"h1","status":"succeeded"}`),
		mk("4", event.TypeRunStarted, 2, "d2", t0.Add(3*time.Minute), `{"head_sha":"h2","reviewer":"other","decision":{"attempt":1}}`),
	); err != nil {
		t.Fatal(err)
	}
	record(t, j, succeeded("run1"))
	r := load(t, j, "d1")
	if r.Status != event.RunAbandoned || r.HeadSHA != "h1" || r.Repo != "acme/api" || r.Reviewer != "noop" {
		t.Errorf("d1 = %+v, want abandoned", r)
	}
	if r := load(t, j, "d2"); r.Status != "" {
		t.Errorf("open run d2 has status %q", r.Status)
	}
	// The newest run that reviews: d2 (open) is older than run1.
	if id, err := Latest(ctx, j, "ACME/api", 7); err != nil || id != "run1" {
		t.Errorf("Latest = %q, %v; want run1", id, err)
	}
	// A later failed run does not hide the last good review.
	later := failed("run3")
	later.StartedAt = t0.Add(3 * time.Hour)
	record(t, j, later)
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	if id, err := Latest(ctx, j, "acme/api", 7); err != nil || id != "run1" {
		t.Errorf("Latest after a failed run = %q, %v; want run1", id, err)
	}
	if _, err := Latest(ctx, j, "acme/api", 8); !errors.Is(err, ErrNotFound) {
		t.Errorf("Latest of #8 = %v, want ErrNotFound", err)
	}
	if _, err := Load(ctx, j, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load(nope) = %v, want ErrNotFound", err)
	}
}

func TestUnknownVersionFails(t *testing.T) {
	j := openJournal(t)
	ctx := context.Background()
	// A version this vidan does not know cannot be appended through Events,
	// so write it as a future vidan would.
	ev := event.Event{DedupKey: "f", Type: event.TypeSectionReported, SchemaVersion: 9, Subject: event.Subject{Repo: "a/b", PR: 1, RunID: "r"},
		Source: event.SourceReviewer, Actor: "vidan", Agent: event.AgentVidan, Data: json.RawMessage(`{}`)}
	if _, err := j.Append(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if err := Sync(ctx, j); err == nil || !strings.Contains(err.Error(), "schema version 9") {
		t.Errorf("Sync = %v, want an unknown version error", err)
	}
}

func TestFingerprint(t *testing.T) {
	f := reviewer.Finding{Rule: "general/G1", Path: "a.go", Symbol: "Do", LineStart: 3, Title: "Bug"}
	moved := f
	moved.LineStart, moved.Title = 30, "A bug"
	if Fingerprint("Acme/API", f) != Fingerprint("acme/api", moved) {
		t.Error("lines, wording or the repo's case changed the fingerprint")
	}
	other := f
	other.Symbol = "Undo"
	if Fingerprint("acme/api", f) == Fingerprint("acme/api", other) {
		t.Error("another symbol has the same fingerprint")
	}
}

func TestLatestOfHead(t *testing.T) {
	ctx := context.Background()
	j := openJournal(t)
	// An older head succeeded; the current head (c…) only has a failed run.
	record(t, j, succeeded("run-old"))
	record(t, j, failed("run-new"))
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	if id, err := LatestOfHead(ctx, j, "acme/api", 7, strings.Repeat("a", 40)); err != nil || id != "run-old" {
		t.Errorf("LatestOfHead(old head) = %q, %v", id, err)
	}
	if _, err := LatestOfHead(ctx, j, "acme/api", 7, strings.Repeat("c", 40)); !errors.Is(err, ErrNotFound) {
		t.Errorf("LatestOfHead(head with only a failed run) = %v, want ErrNotFound", err)
	}
	if _, err := LatestOfHead(ctx, j, "acme/api", 7, strings.Repeat("d", 40)); !errors.Is(err, ErrNotFound) {
		t.Errorf("LatestOfHead(head with no run) = %v, want ErrNotFound", err)
	}
	// Latest, by contrast, falls back to the old head's run.
	if id, _ := Latest(ctx, j, "acme/api", 7); id != "run-old" {
		t.Errorf("Latest = %q", id)
	}
}

// TestAskedEngineRuns: a run answers an ask when its decision says so, or
// when an ask names its head, whatever the spelling of the repository; and
// LatestEngineOfHead finds only the daemon's runs of the reviewer.
func TestAskedEngineRuns(t *testing.T) {
	ctx := context.Background()
	j := openJournal(t)
	mk := func(key string, typ event.Type, runID string, data string) event.Event {
		return event.Event{DedupKey: key, Type: typ, SchemaVersion: event.SchemaVersion(typ), OccurredAt: t0,
			Subject: event.Subject{Repo: "acme/api", PR: 7, RunID: runID}, Source: event.SourceEngine, Actor: "me",
			Agent: event.AgentVidan, Data: json.RawMessage(data)}
	}
	run := func(id, head, decision string) []event.Event {
		return []event.Event{
			mk(id+"s", event.TypeRunStarted, id, `{"head_sha":"`+head+`","reviewer":"claude","decision":`+decision+`}`),
			mk(id+"f", event.TypeRunFinished, id, `{"head_sha":"`+head+`","status":"succeeded"}`),
		}
	}
	h := func(c string) string { return strings.Repeat(c, 40) }
	ask := mk("ask", event.TypeReviewAsked, "", `{"source":"asks","key":"m1","head_sha":"`+h("b")+`"}`)
	ask.Subject.Repo = "Acme/API" // as GitHub spells it
	evs := append(run("auto", h("a"), `{"attempt":1}`), run("decided", h("c"), `{"attempt":1,"asked":"`+t0.Format(time.RFC3339)+`"}`)...)
	evs = append(evs, ask)
	evs = append(evs, run("named", h("b"), `{"attempt":1}`)...)
	if _, err := j.Append(ctx, evs...); err != nil {
		t.Fatal(err)
	}
	cli := succeeded("cli") // a one-shot review of the asked head
	cli.Repo, cli.HeadSHA, cli.StartedAt = "acme/api", h("b"), t0.Add(time.Hour)
	record(t, j, cli)
	if err := Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	runs, err := SucceededEngineRuns(ctx, j, "acme/api", Reviewer, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range runs {
		got[r.RunID] = r.Asked
	}
	want := map[string]bool{"auto": false, "decided": true, "named": true}
	if len(got) != len(want) {
		t.Fatalf("runs = %v, want %v", got, want)
	}
	for id, asked := range want {
		if got[id] != asked {
			t.Errorf("%s asked = %v, want %v", id, got[id], asked)
		}
	}
	if id, err := LatestEngineOfHead(ctx, j, "ACME/api", 7, h("b"), Reviewer); err != nil || id != "named" {
		t.Errorf("LatestEngineOfHead = %q, %v; want named, not the newer one-shot run", id, err)
	}
	if _, err := LatestEngineOfHead(ctx, j, "acme/api", 7, h("b"), "noop"); !errors.Is(err, ErrNotFound) {
		t.Errorf("another reviewer: %v, want ErrNotFound", err)
	}
}
