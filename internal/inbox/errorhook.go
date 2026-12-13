package inbox

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/stuparm/vidan/internal/journal"
)

// MaxErrorNotes caps the vidan.error notifications one daemon adds per hour.
const MaxErrorNotes = 20

// ErrorHandler is the daemon's general hook for "something in vidan went
// wrong": a slog.Handler that passes every record on to inner, and for each
// record at Error level adds a vidan.error notification, whatever part of
// vidan logged it (a review, a source, a pipeline worker, a recovered
// panic). One open notification per distinct message: an error that repeats
// adds nothing until the user dismisses its notification; at most
// MaxErrorNotes per hour. A notification that cannot be added is logged by
// inner only.
type ErrorHandler struct {
	inner   slog.Handler
	journal *journal.Journal
	now     func() time.Time
	attrs   []slog.Attr
	state   *errorState
}

type errorState struct {
	mu    sync.Mutex
	added []time.Time
}

// NewErrorHandler wraps inner.
func NewErrorHandler(inner slog.Handler, j *journal.Journal) *ErrorHandler {
	return &ErrorHandler{inner: inner, journal: j, now: time.Now, state: &errorState{}}
}

// Enabled implements slog.Handler.
func (h *ErrorHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

// WithAttrs implements slog.Handler.
func (h *ErrorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.inner = h.inner.WithAttrs(attrs)
	c.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &c
}

// WithGroup implements slog.Handler.
func (h *ErrorHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.inner = h.inner.WithGroup(name)
	return &c
}

// Handle implements slog.Handler.
func (h *ErrorHandler) Handle(ctx context.Context, r slog.Record) error {
	err := h.inner.Handle(ctx, r)
	if r.Level >= slog.LevelError {
		if nerr := h.note(context.WithoutCancel(ctx), r); nerr != nil {
			rec := slog.NewRecord(h.now(), slog.LevelWarn, "a vidan.error notification could not be added", 0)
			rec.AddAttrs(slog.String("err", nerr.Error()), slog.String("message", r.Message))
			_ = h.inner.Handle(ctx, rec)
		}
	}
	return err
}

// note adds the notification of an error record, unless one for the same
// message is open or the hour's cap is reached.
func (h *ErrorHandler) note(ctx context.Context, r slog.Record) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	open, err := Load(ctx, h.journal, false)
	if err != nil {
		return err
	}
	for _, it := range open {
		if it.Kind == KindVidanError && it.Group == r.Message {
			return nil
		}
	}
	now := h.now()
	h.state.mu.Lock()
	recent := h.state.added[:0]
	for _, t := range h.state.added {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	h.state.added = recent
	if len(recent) >= MaxErrorNotes {
		h.state.mu.Unlock()
		return nil
	}
	h.state.added = append(h.state.added, now)
	h.state.mu.Unlock()

	var lines []string
	title, withErr := "vidan: "+r.Message, false
	add := func(a slog.Attr) bool {
		v := a.Value.Resolve().String()
		lines = append(lines, a.Key+": "+v)
		if a.Key == "err" && !withErr {
			title, withErr = title+": "+v, true
		}
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	body := strings.Join(lines, "\n") + fmt.Sprintf("\n\nLogged at %s. The daemon's log has the rest; this notification stays one line until you dismiss it, however often the error repeats.",
		r.Time.UTC().Format(time.RFC3339))
	_, _, err = Add(ctx, h.journal, Notification{Kind: KindVidanError, Title: title, Body: body, Group: r.Message}, Engine, now)
	return err
}
