// Package inbox keeps vidan's notifications: what vidan, or another tool,
// wants the user to see. A notification is a notification.created event in
// the journal and leaves the inbox with a notification.dismissed event; the
// inbox itself is a fold over those events, so it needs no table of its own.
//
// Any process may add or dismiss notifications while the daemon runs: the
// journal serializes writers across processes.
package inbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
)

// Limits on what a notification holds. Longer titles and bodies are cut, not
// refused, so that a long pull request title never loses a notification.
const (
	MaxTitle = 200  // runes
	MaxBody  = 4000 // runes
	MaxURL   = 2000 // bytes
)

// DefaultKind is the kind of a notification added without one.
const DefaultKind = "note"

// ErrNotFound is returned when a notification ID is not in the inbox.
var ErrNotFound = errors.New("no such notification")

// Notification is what a producer adds.
type Notification struct {
	Kind  string
	Title string
	Body  string
	URL   string
	From  string // the tool that adds it, for vidan notify

	// Key makes adding idempotent: a notification with a key already used
	// is dropped, also after it was dismissed. Empty, every add is new.
	Key string

	// Repo, PR and RunID say which review the notification is about.
	Repo  string
	PR    int
	RunID string

	// Pipeline and Group say which group of a pipeline's items it is about.
	Pipeline, Group string
	// Verdict is the verdict of the investigation it tells of.
	Verdict string
}

// Producer says who adds or dismisses: the journal's source, actor and
// agent for the events.
type Producer struct {
	Source event.Source
	Actor  string
	Agent  event.Agent
}

// Engine is vidan's daemon as a producer.
var Engine = Producer{Source: event.SourceEngine, Actor: "vidan", Agent: event.AgentVidan}

// User is a person or their tool at the command line, by OS login.
func User(login string) Producer {
	if login == "" {
		login = "user"
	}
	return Producer{Source: event.SourceCLI, Actor: login, Agent: event.AgentHuman}
}

// NewEvent builds the notification.created event of n and returns it with
// the notification's ID, which is derived from its dedup key: adding the
// same keyed notification twice yields the same ID.
func NewEvent(n Notification, p Producer, at time.Time) (event.Event, string, error) {
	payload, err := n.payload()
	if err != nil {
		return event.Event{}, "", err
	}
	key := n.Key
	if key == "" {
		key = ulid.Make().String()
	}
	dedup := "notification:" + key
	id := idOf(dedup)
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, "", err
	}
	return event.Event{
		DedupKey:      dedup,
		Type:          event.TypeNotificationCreated,
		SchemaVersion: event.SchemaVersion(event.TypeNotificationCreated),
		OccurredAt:    at,
		Subject:       event.Subject{Repo: n.Repo, PR: n.PR, RunID: n.RunID, Notification: id},
		Source:        p.Source,
		Actor:         p.Actor,
		Agent:         p.Agent,
		Data:          data,
	}, id, nil
}

// idOf derives a notification's ID from its dedup key.
func idOf(dedup string) string {
	sum := sha256.Sum256([]byte(dedup))
	return "n" + hex.EncodeToString(sum[:10])
}

// payload checks n and returns what is recorded: text cleaned of control
// characters, titles on one line, both cut to their limits.
func (n Notification) payload() (event.NotificationCreated, error) {
	var errs []error
	kind := n.Kind
	if kind == "" {
		kind = DefaultKind
	}
	if !event.NotificationName.MatchString(kind) {
		errs = append(errs, fmt.Errorf("kind %q is not lower-case letters, digits, '.', '_' or '-' (at most 40)", kind))
	}
	if n.From != "" && !event.NotificationName.MatchString(n.From) {
		errs = append(errs, fmt.Errorf("from %q is not lower-case letters, digits, '.', '_' or '-' (at most 40)", n.From))
	}
	title := cut(OneLine(n.Title), MaxTitle)
	if title == "" {
		errs = append(errs, errors.New("the title is empty"))
	}
	body := cut(strings.TrimSpace(strings.ReplaceAll(reviewer.Clean(n.Body), "\t", "    ")), MaxBody)
	if n.URL != "" {
		if err := CheckURL(n.URL); err != nil {
			errs = append(errs, err)
		}
	}
	if n.Verdict != "" && !event.NotificationName.MatchString(n.Verdict) {
		errs = append(errs, fmt.Errorf("verdict %q is not lower-case letters, digits, '.', '_' or '-' (at most 40)", n.Verdict))
	}
	if n.PR < 0 || (n.PR > 0 && n.Repo == "") {
		errs = append(errs, fmt.Errorf("pull request %d needs a repository", n.PR))
	}
	if err := errors.Join(errs...); err != nil {
		return event.NotificationCreated{}, fmt.Errorf("notification: %w", err)
	}
	return event.NotificationCreated{Kind: kind, Title: title, Body: body, URL: n.URL, From: n.From, Pipeline: n.Pipeline, Group: n.Group,
		Verdict: n.Verdict}, nil
}

// CheckURL accepts an absolute http or https URL with a host.
func CheckURL(raw string) error {
	if len(raw) > MaxURL {
		return fmt.Errorf("the URL is longer than %d bytes", MaxURL)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return errors.New("the URL has spaces or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("the URL does not parse: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the URL %q is not an absolute http(s) URL", raw)
	}
	return nil
}

// OneLine cleans s of control and formatting characters and joins its words
// with single spaces.
func OneLine(s string) string {
	return strings.Join(strings.Fields(reviewer.Clean(s)), " ")
}

// cut shortens s to at most max runes, ending a cut text with "…".
func cut(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:max-1]), " \n") + "…"
}

// Add adds n to the inbox and returns its ID, and whether it is new: a keyed
// notification added before returns its ID and false.
func Add(ctx context.Context, j *journal.Journal, n Notification, p Producer, at time.Time) (string, bool, error) {
	e, id, err := NewEvent(n, p, at)
	if err != nil {
		return "", false, err
	}
	inserted, err := j.Append(ctx, e)
	if err != nil {
		return "", false, err
	}
	return id, len(inserted) == 1, nil
}

// Item is a notification as the inbox shows it.
type Item struct {
	ID    string
	Seq   int64 // of its notification.created
	Kind  string
	Title string
	Body  string
	URL   string
	From  string

	Repo  string
	PR    int
	RunID string

	Pipeline, Group string
	Verdict         string

	At     time.Time // when it was added
	Source event.Source
	Actor  string

	Dismissed   bool
	DismissedAt time.Time
}

// Load returns the open notifications, newest first; with all, the
// dismissed ones too. Events of a schema version this build does not know
// are skipped, so that an older vidan watch keeps working next to a newer
// daemon.
func Load(ctx context.Context, j *journal.Journal, all bool) ([]Item, error) {
	var items []Item
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		items, err = load(ctx, tx, all)
		return err
	})
	return items, err
}

func load(ctx context.Context, tx *sql.Tx, all bool) ([]Item, error) {
	evs, err := journal.ReadTx(ctx, tx, journal.Query{Types: []event.Type{event.TypeNotificationCreated, event.TypeNotificationDismissed}})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*Item)
	var order []*Item
	for _, e := range evs {
		if e.SchemaVersion < 1 || e.SchemaVersion > event.SchemaVersion(e.Type) {
			continue
		}
		id := e.Subject.Notification
		switch e.Type {
		case event.TypeNotificationCreated:
			var c event.NotificationCreated
			if id == "" || byID[id] != nil || json.Unmarshal(e.Data, &c) != nil {
				continue
			}
			it := &Item{
				ID: id, Seq: e.Seq, Kind: c.Kind, Title: c.Title, Body: c.Body, URL: c.URL, From: c.From,
				Repo: e.Subject.Repo, PR: e.Subject.PR, RunID: e.Subject.RunID, Pipeline: c.Pipeline, Group: c.Group,
				Verdict: c.Verdict, At: e.OccurredAt, Source: e.Source, Actor: e.Actor,
			}
			byID[id] = it
			order = append(order, it)
		case event.TypeNotificationDismissed:
			if it := byID[id]; it != nil && !it.Dismissed {
				it.Dismissed, it.DismissedAt = true, e.OccurredAt
			}
		}
	}
	items := make([]Item, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		if all || !order[i].Dismissed {
			items = append(items, *order[i])
		}
	}
	return items, nil
}

// DismissEvent builds the event that dismisses the notification id.
func DismissEvent(id, reason string, p Producer, at time.Time) (event.Event, error) {
	data, err := json.Marshal(event.NotificationDismissed{Reason: reason})
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		DedupKey:      "notification-dismissed:" + id,
		Type:          event.TypeNotificationDismissed,
		SchemaVersion: event.SchemaVersion(event.TypeNotificationDismissed),
		OccurredAt:    at,
		Subject:       event.Subject{Notification: id},
		Source:        p.Source,
		Actor:         p.Actor,
		Agent:         p.Agent,
		Data:          data,
	}, nil
}

// Dismiss clears the notifications ids and returns how many it cleared. An
// ID that was never added is ErrNotFound, and nothing is cleared; one
// already cleared counts as done.
func Dismiss(ctx context.Context, j *journal.Journal, ids []string, p Producer, at time.Time) (int, error) {
	items, err := Load(ctx, j, true)
	if err != nil {
		return 0, err
	}
	known := make(map[string]Item, len(items))
	for _, it := range items {
		known[it.ID] = it
	}
	var evs []event.Event
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		it, ok := known[id]
		if !ok {
			return 0, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if it.Dismissed {
			continue
		}
		e, err := DismissEvent(id, "", p, at)
		if err != nil {
			return 0, err
		}
		evs = append(evs, e)
	}
	inserted, err := j.Append(ctx, evs...)
	return len(inserted), err
}

// DismissAll clears every open notification and returns how many it cleared.
func DismissAll(ctx context.Context, j *journal.Journal, p Producer, at time.Time) (int, error) {
	items, err := Load(ctx, j, false)
	if err != nil {
		return 0, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return Dismiss(ctx, j, ids, p, at)
}

// LastSeq returns the journal's last seq, 0 when it is empty. A reader that
// sees it change knows the journal has new events.
func LastSeq(ctx context.Context, j *journal.Journal) (int64, error) {
	var seq int64
	err := j.View(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&seq)
	})
	return seq, err
}
