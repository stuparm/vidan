// Package event defines the envelope in which vidan records every fact: what
// GitHub showed, what a trigger said, what the engine decided, what a reviewer
// found. The journal stores events; all other state is derived from them.
package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Type names an event, such as "pr.head_changed". The payload schema of a type
// is versioned through Event.SchemaVersion.
type Type string

// Agent tells whether a human acted or vidan acted. vidan writes to GitHub under
// the user's own account, so the GitHub login alone cannot tell them apart.
type Agent string

const (
	AgentHuman Agent = "human"
	AgentVidan Agent = "vidan"
)

// Source tells which part of the system produced an event. Trigger and outcome
// plug-ins are named: see TriggerSource and OutcomeSource.
type Source string

const (
	SourceGitHub   Source = "github"
	SourceEngine   Source = "engine"
	SourceExecutor Source = "executor"
	SourceReviewer Source = "reviewer"
	SourceFeedback Source = "feedback"
	SourceTimer    Source = "timer"
	// SourceCLI: a command a person ran, such as a one-shot review.
	SourceCLI Source = "cli"
)

const (
	triggerPrefix = "trigger:"
	outcomePrefix = "outcome:"
)

// TriggerSource is the source of events produced by the named trigger plug-in.
func TriggerSource(name string) Source { return Source(triggerPrefix + name) }

// OutcomeSource is the source of events produced by the named outcome plug-in.
func OutcomeSource(name string) Source { return Source(outcomePrefix + name) }

func (s Source) valid() bool {
	switch s {
	case SourceGitHub, SourceEngine, SourceExecutor, SourceReviewer, SourceFeedback, SourceTimer, SourceCLI:
		return true
	}
	for _, prefix := range []string{triggerPrefix, outcomePrefix} {
		if name, ok := strings.CutPrefix(string(s), prefix); ok {
			return name != ""
		}
	}
	return false
}

// Subject is what an event is about. Repo and PR locate it on GitHub; the
// other fields point at vidan's own objects.
type Subject struct {
	Repo       string `json:"repo,omitempty"` // "owner/name"
	PR         int    `json:"pr,omitempty"`
	RevisionID string `json:"revision_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	CheckID    string `json:"check_id,omitempty"`
	FindingID  string `json:"finding_id,omitempty"`
	ActionID   string `json:"action_id,omitempty"`
	// Notification is the ID of a notification in vidan's inbox.
	Notification string `json:"notification,omitempty"`
	// Job is the ID of a pipeline's job (JobID).
	Job string `json:"job,omitempty"`
	// Item is a source's item (ItemRef).
	Item string `json:"item,omitempty"`
}

// Event is one fact in the journal.
type Event struct {
	// Assigned by the journal on append.
	Seq        int64     `json:"seq"`         // total order of the journal
	ID         string    `json:"id"`          // ULID
	ObservedAt time.Time `json:"observed_at"` // when vidan recorded the event

	// Set by the producer.
	DedupKey      string    `json:"dedup_key"` // see keys.go
	Type          Type      `json:"type"`
	SchemaVersion int       `json:"schema_version"`
	OccurredAt    time.Time `json:"occurred_at"` // on the source's clock; the journal defaults it to ObservedAt
	Subject       Subject   `json:"subject"`
	Source        Source    `json:"source"`
	Actor         string    `json:"actor"` // GitHub login, or "vidan"
	Agent         Agent     `json:"agent"`
	// PerformedByActionID is set when the GitHub object behind this event was
	// created by one of vidan's own actions.
	PerformedByActionID string          `json:"performed_by_action_id,omitempty"`
	CausationID         string          `json:"causation_id,omitempty"`   // ID of the event that caused this one
	CorrelationID       string          `json:"correlation_id,omitempty"` // groups the events of one revision
	Data                json.RawMessage `json:"data"`
}

// Validate checks the fields a producer must set, so that a malformed event
// fails when it is appended rather than when it is read back.
func (e Event) Validate() error {
	var errs []error
	if e.DedupKey == "" {
		errs = append(errs, errors.New("dedup_key is empty"))
	}
	if e.Type == "" {
		errs = append(errs, errors.New("type is empty"))
	}
	if e.SchemaVersion < 1 {
		errs = append(errs, fmt.Errorf("schema_version %d is below 1", e.SchemaVersion))
	}
	if !e.Source.valid() {
		errs = append(errs, fmt.Errorf("source %q is not valid", e.Source))
	}
	if e.Actor == "" {
		errs = append(errs, errors.New("actor is empty"))
	}
	if e.Agent != AgentHuman && e.Agent != AgentVidan {
		errs = append(errs, fmt.Errorf("agent %q is not valid", e.Agent))
	}
	if !json.Valid(e.Data) {
		errs = append(errs, errors.New("data is not valid JSON"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("event %q: %w", e.Type, err)
	}
	return nil
}
