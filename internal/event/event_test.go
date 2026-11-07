package event

import (
	"encoding/json"
	"strings"
	"testing"
)

func validEvent() Event {
	return Event{
		DedupKey:      "gh:PRR_1",
		Type:          "review.submitted",
		SchemaVersion: 1,
		Source:        SourceGitHub,
		Actor:         "octocat",
		Agent:         AgentHuman,
		Data:          json.RawMessage(`{}`),
	}
}

func TestValidate(t *testing.T) {
	if err := validEvent().Validate(); err != nil {
		t.Fatalf("valid event: %v", err)
	}

	tests := []struct {
		name    string
		mutate  func(*Event)
		wantErr string
	}{
		{"no dedup key", func(e *Event) { e.DedupKey = "" }, "dedup_key is empty"},
		{"no type", func(e *Event) { e.Type = "" }, "type is empty"},
		{"schema version 0", func(e *Event) { e.SchemaVersion = 0 }, "schema_version 0"},
		{"unknown source", func(e *Event) { e.Source = "slack" }, `source "slack"`},
		{"unnamed trigger", func(e *Event) { e.Source = TriggerSource("") }, `source "trigger:"`},
		{"no actor", func(e *Event) { e.Actor = "" }, "actor is empty"},
		{"unknown agent", func(e *Event) { e.Agent = "bot" }, `agent "bot"`},
		{"no data", func(e *Event) { e.Data = nil }, "data is not valid JSON"},
		{"bad data", func(e *Event) { e.Data = json.RawMessage(`{`) }, "data is not valid JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := validEvent()
			tt.mutate(&e)
			err := e.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNamedSourcesAreValid(t *testing.T) {
	for _, s := range []Source{TriggerSource("slack"), TriggerSource("cli"), OutcomeSource("incidents")} {
		e := validEvent()
		e.Source = s
		if err := e.Validate(); err != nil {
			t.Errorf("source %q: %v", s, err)
		}
	}
}
