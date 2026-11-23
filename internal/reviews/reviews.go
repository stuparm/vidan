// Package reviews is vidan's review knowledge base: what reviewers' runs
// reported, kept in the journal's database as tables derived from the run,
// finding and section events.
//
// The events are the truth. The tables are derived from them by Sync, which
// any command may call: it applies the events recorded since its last call,
// and rebuilds the tables from the whole journal when Version changes. A
// broken table therefore never costs a review: the events that recorded it
// are written first, in their own transaction.
package reviews

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/reviewer"
)

// Reviewer is the reviewer of one-shot runs.
const Reviewer = "claude"

// Actor is the actor of a one-shot run's events: vidan itself, as no GitHub
// account is involved.
const Actor = "vidan"

// Record is a finished one-shot run, as it is recorded.
type Record struct {
	Report     reviewer.Report   // as saved in the run's result.json
	Model      string            // the model configured; Report.Model is the session's
	Versions   map[string]string // e.g. {"vidan": "v0.1.0", "claude": "2.1.323"}
	FinishedAt time.Time
	Files      map[string]string // the run's files, relative to its directory, to their SHA-256
}

// Events returns the batch that records rec: run.started, a finding.reported
// for each accepted finding (numbered from 1 in the report's order), a
// section.reported for each section, and run.finished. Written in one batch,
// the run is never open in the journal, so a daemon cannot take it for one
// that was left by a crash.
func Events(rec Record) ([]event.Event, error) {
	r := rec.Report
	run := event.Subject{Repo: r.Repo, PR: r.Number, RunID: r.RunID}
	var evs []event.Event
	add := func(t event.Type, s event.Subject, source event.Source, at time.Time, payload any, parts ...string) error {
		ev, err := newEvent(t, s, source, at, payload, parts...)
		if err != nil {
			return err
		}
		evs = append(evs, ev)
		return nil
	}

	started := event.RunStarted{HeadSHA: r.HeadSHA, Reviewer: r.Reviewer, Versions: rec.Versions, Review: ReviewInfo(r, rec.Model)}
	if err := add(event.TypeRunStarted, run, event.SourceCLI, r.StartedAt, started); err != nil {
		return nil, err
	}
	for i, f := range r.Findings {
		s := run
		s.FindingID = event.FindingID(r.RunID, i+1)
		if err := add(event.TypeFindingReported, s, event.SourceReviewer, rec.FinishedAt,
			event.FindingReported{HeadSHA: r.HeadSHA, Finding: f}); err != nil {
			return nil, err
		}
	}
	for i, sec := range r.Sections {
		if err := add(event.TypeSectionReported, run, event.SourceReviewer, rec.FinishedAt, sec, strconv.Itoa(i+1)); err != nil {
			return nil, err
		}
	}
	if err := add(event.TypeRunFinished, run, event.SourceCLI, rec.FinishedAt, Finished(r, rec.Files)); err != nil {
		return nil, err
	}
	return evs, nil
}

// ReviewInfo is what run.started records of what a run reviews, and with
// what. model is the configured model.
func ReviewInfo(r reviewer.Report, model string) *event.RunReview {
	return &event.RunReview{
		Title: r.Title, URL: r.URL, Kind: r.Kind, MergeBase: r.MergeBase, ReviewAt: r.ReviewAt.UTC(),
		Skills: r.Skills, SetHash: r.SetHash, Model: model, MinSeverity: r.MinSeverity,
	}
}

// Finished is the run.finished of a run that ended with the report. files
// are the run's files and their SHA-256.
func Finished(r reviewer.Report, files map[string]string) event.RunFinished {
	f := event.RunFinished{
		HeadSHA: r.HeadSHA, Status: r.Status, ErrorKind: r.ErrorKind, Error: r.Error,
		Model: r.Model, CLIVersion: r.CLIVersion, Turns: r.Turns, DurationMS: r.DurationMS, CostUSD: r.CostUSD,
		Summary: r.Summary, NotChecked: r.NotChecked, Rejected: r.Rejected, Files: files,
	}
	if r.Tokens != (event.Tokens{}) {
		tokens := r.Tokens
		f.Tokens = &tokens
	}
	return f
}

func newEvent(t event.Type, s event.Subject, source event.Source, at time.Time, payload any, parts ...string) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, fmt.Errorf("%s: %w", t, err)
	}
	return event.Event{
		DedupKey: event.DerivedKey(t, s, parts...), Type: t, SchemaVersion: event.SchemaVersion(t),
		OccurredAt: at.UTC(), Subject: s, Source: source, Actor: Actor, Agent: event.AgentVidan, Data: data,
	}, nil
}
