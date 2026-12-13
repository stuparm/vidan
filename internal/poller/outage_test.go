package poller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
)

// noAnswer is a tracking pass's error when the network is down.
func noAnswer() error {
	return fmt.Errorf("github: POST /graphql: %w", &github.NoAnswerError{Err: errors.New("dial tcp: lookup api.github.com: no such host")})
}

func openNotes(t *testing.T, o *Outage) []inbox.Item {
	t.Helper()
	items, err := inbox.Load(context.Background(), o.Journal, false)
	if err != nil {
		t.Fatal(err)
	}
	var notes []inbox.Item
	for _, it := range items {
		if it.Kind == inbox.KindGitHubUnreachable {
			notes = append(notes, it)
		}
	}
	return notes
}

func minute(t0 time.Time, m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

func TestOutageWhileAsleepNeverNotifies(t *testing.T) {
	// A night with the lid closed: the passes of the machine's short wakes,
	// some without a network, some with.
	o := &Outage{Journal: openJournal(t), Gap: 5 * time.Minute}
	ctx := context.Background()
	night := []struct {
		at   string
		pass string
		ok   bool
	}{
		{"00:08:30", TrackingPass, true}, {"00:56:39", TrackingPass, false}, {"00:57:31", DiscoveryPass, true},
		{"01:32:35", TrackingPass, false}, {"02:00:18", TrackingPass, true}, {"02:37:11", TrackingPass, true},
		{"06:37:59", TrackingPass, false}, {"06:57:10", TrackingPass, true}, {"07:15:50", DiscoveryPass, true},
		{"07:54:39", TrackingPass, false}, {"08:15:44", TrackingPass, true}, {"08:39:14", TrackingPass, false},
		// Failures only, half an hour apart: still a sleeping machine.
		{"09:10:00", TrackingPass, false}, {"09:40:00", DiscoveryPass, false}, {"10:10:00", TrackingPass, false},
		{"10:40:00", TrackingPass, false},
	}
	for _, p := range night {
		at, err := time.Parse(time.DateTime, "2026-12-12 "+p.at)
		if err != nil {
			t.Fatal(err)
		}
		var perr error
		if !p.ok {
			perr = noAnswer()
		}
		if got := o.Pass(ctx, p.pass, perr, at); got != !p.ok {
			t.Errorf("%s: Pass = %v, want %v", p.at, got, !p.ok)
		}
	}
	if notes := openNotes(t, o); len(notes) != 0 {
		t.Fatalf("notes = %+v, want none", notes)
	}
}

func TestOutageAwakeNotifiesOnceAndClears(t *testing.T) {
	o := &Outage{Journal: openJournal(t), Gap: 5 * time.Minute}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)

	outage := func(start time.Time) {
		for m := 0; m <= 20; m++ {
			// Both kinds of pass, as the daemon runs them.
			if !o.Pass(ctx, TrackingPass, noAnswer(), minute(start, m)) {
				t.Fatalf("minute %d: Pass = false, want true", m)
			}
			if m%5 == 0 {
				o.Pass(ctx, DiscoveryPass, noAnswer(), minute(start, m))
			}
			want := 0
			if m >= 15 {
				want = 1
			}
			if notes := openNotes(t, o); len(notes) != want {
				t.Fatalf("minute %d: %d notes, want %d", m, len(notes), want)
			}
		}
	}

	outage(t0)
	n := openNotes(t, o)[0]
	if n.Title != "GitHub unreachable for 15 min" || n.URL != StatusURL {
		t.Errorf("note = %q %q", n.Title, n.URL)
	}

	// The note stays until every kind of pass has an answer.
	if o.Pass(ctx, TrackingPass, nil, minute(t0, 21)) {
		t.Error("Pass(nil) = true")
	}
	if notes := openNotes(t, o); len(notes) != 1 {
		t.Fatalf("discovery still without an answer: %d notes, want 1", len(notes))
	}
	o.Pass(ctx, DiscoveryPass, nil, minute(t0, 22))
	if notes := openNotes(t, o); len(notes) != 0 {
		t.Fatalf("after an answer: %d notes, want none", len(notes))
	}

	// A later outage is told again.
	outage(t0.Add(time.Hour))
}

// TestOutageOfOneKindOfPass: searches that succeed do not hide a tracking
// pass that keeps timing out.
func TestOutageOfOneKindOfPass(t *testing.T) {
	o := &Outage{Journal: openJournal(t), Gap: 5 * time.Minute}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	for m := 0; m <= 16; m++ {
		if m%5 == 0 {
			o.Pass(ctx, DiscoveryPass, nil, minute(t0, m))
		}
		o.Pass(ctx, TrackingPass, noAnswer(), minute(t0, m))
	}
	if notes := openNotes(t, o); len(notes) != 1 {
		t.Fatalf("%d notes, want 1", len(notes))
	}
	o.Pass(ctx, TrackingPass, nil, minute(t0, 17))
	if notes := openNotes(t, o); len(notes) != 0 {
		t.Fatalf("after tracking answers: %d notes, want none", len(notes))
	}
}

func TestOutageRestartsAfterSleep(t *testing.T) {
	o := &Outage{Journal: openJournal(t), Gap: 5 * time.Minute}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	// Ten minutes without an answer, the lid closed for twenty, then ten
	// more: never fifteen in a row.
	for m := 0; m <= 10; m++ {
		o.Pass(ctx, TrackingPass, noAnswer(), minute(t0, m))
	}
	for m := 30; m <= 40; m++ {
		o.Pass(ctx, TrackingPass, noAnswer(), minute(t0, m))
	}
	if notes := openNotes(t, o); len(notes) != 0 {
		t.Fatalf("notes = %+v, want none", notes)
	}
}

func TestOutageOtherErrors(t *testing.T) {
	o := &Outage{Journal: openJournal(t), Gap: 5 * time.Minute}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	answered := fmt.Errorf("github: POST /graphql: %w", &github.APIError{Status: 502, Message: "Bad Gateway"})
	mixed := errors.Join(noAnswer(), answered)

	for m := 0; m <= 16; m++ {
		err := noAnswer()
		if m == 8 {
			err = mixed // GitHub answered one call: neither ends nor extends the outage
		}
		if got := o.Pass(ctx, TrackingPass, err, minute(t0, m)); got != (m != 8) {
			t.Errorf("minute %d: Pass = %v", m, got)
		}
	}
	if notes := openNotes(t, o); len(notes) != 1 {
		t.Fatalf("%d notes, want 1", len(notes))
	}
	// An error that is not GitHub's silence leaves the note open.
	if o.Pass(ctx, TrackingPass, errors.New("journal: disk full"), minute(t0, 17)) {
		t.Error("Pass(journal error) = true")
	}
	if notes := openNotes(t, o); len(notes) != 1 {
		t.Fatalf("%d notes, want 1", len(notes))
	}
}

// TestPassesWithoutNetwork: the errors of real passes, through the real
// client, on a port nothing listens on, are GitHub not answering.
func TestPassesWithoutNetwork(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGitHub{results: map[string][]github.SearchItem{"mine": {item("acme/api", 7)}}}
	p, j := newPoller(t, gh, "mine")
	if _, err := p.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	down := New(github.NewClient("http://"+addr, "secret-token", "vidan/test"), j,
		[]Repo{repo("acme/api", "mine"), repo("acme/web", "mine")}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := down.Discover(ctx); err == nil || !github.Unreachable(err) {
		t.Errorf("discovery: Unreachable(%v) = false", err)
	}
	if _, err := down.Track(ctx); err == nil || !github.Unreachable(err) {
		t.Errorf("tracking: Unreachable(%v) = false", err)
	}
}
