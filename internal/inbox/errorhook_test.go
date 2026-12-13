package inbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestErrorHandler: an error record becomes one vidan.error notification
// per message while it is open; other levels pass through only; a dismissed
// one lets the next occurrence notify again; the hour's cap holds.
func TestErrorHandler(t *testing.T) {
	j, _ := openJournal(t)
	var buf bytes.Buffer
	h := NewErrorHandler(slog.NewJSONHandler(&buf, nil), j)
	log := slog.New(h).With("lane", "pipelines")
	ctx := context.Background()

	log.Info("all fine")
	log.Warn("a warning")
	log.Error("pipeline worker", "pipeline", "core", "err", errors.New("disk full"))
	log.Error("pipeline worker", "pipeline", "core", "err", errors.New("disk still full"))
	open, err := Load(ctx, j, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != KindVidanError || open[0].Title != "vidan: pipeline worker: disk full" ||
		!strings.Contains(open[0].Body, "lane: pipelines") || !strings.Contains(open[0].Body, "pipeline: core") {
		t.Fatalf("open %+v", open)
	}
	if strings.Count(buf.String(), "\n") != 4 {
		t.Errorf("the inner handler got %q", buf.String())
	}
	if _, err := Dismiss(ctx, j, []string{open[0].ID}, User("me"), time.Now()); err != nil {
		t.Fatal(err)
	}
	log.Error("pipeline worker", "err", errors.New("again"))
	log.Error("source panicked")
	if open, _ := Load(ctx, j, false); len(open) != 2 {
		t.Errorf("after the dismissal: %d open", len(open))
	}
	for i := range MaxErrorNotes + 5 {
		log.Error("distinct " + strings.Repeat("x", i+1))
	}
	// The cap counts what was added this hour, the dismissed one too.
	if open, _ := Load(ctx, j, false); len(open) != MaxErrorNotes-1 {
		t.Errorf("the cap: %d open, want %d", len(open), MaxErrorNotes-1)
	}
}
