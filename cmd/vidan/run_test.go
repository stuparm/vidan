package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/poller"
)

// TestFailedPassNotifies: a pass that got no answer from GitHub is no
// vidan.error, however often it repeats; a pass that failed otherwise is one.
func TestFailedPassNotifies(t *testing.T) {
	ctx := context.Background()
	j, err := journal.Open(ctx, filepath.Join(t.TempDir(), "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	log := slog.New(inbox.NewErrorHandler(slog.NewTextHandler(io.Discard, nil), j))
	outage := &poller.Outage{Journal: j, Log: log, Gap: 5 * time.Minute}

	noAnswer := fmt.Errorf("github: POST /graphql: %w", &github.NoAnswerError{Err: errors.New("read tcp: operation timed out")})
	t0 := time.Now()
	for m := range 10 {
		err := errors.Join(noAnswer, noAnswer)
		logFailedPass(log, outage.Pass(ctx, poller.TrackingPass, err, t0.Add(time.Duration(m)*time.Minute)), "tracking pass failed", "err", err)
	}
	if open := kinds(t, j); len(open) != 0 {
		t.Fatalf("after no answers: %v, want none", open)
	}

	mixed := errors.Join(noAnswer, fmt.Errorf("github: POST /graphql: %w", &github.APIError{Status: 401, Message: "Bad credentials"}))
	logFailedPass(log, outage.Pass(ctx, poller.TrackingPass, mixed, t0.Add(10*time.Minute)), "tracking pass failed", "err", mixed)
	if open := kinds(t, j); len(open) != 1 || open[0] != inbox.KindVidanError {
		t.Fatalf("after a real failure: %v, want one %s", open, inbox.KindVidanError)
	}
}

func kinds(t *testing.T, j *journal.Journal) []string {
	t.Helper()
	items, err := inbox.Load(context.Background(), j, false)
	if err != nil {
		t.Fatal(err)
	}
	var ks []string
	for _, it := range items {
		ks = append(ks, it.Kind)
	}
	return ks
}
