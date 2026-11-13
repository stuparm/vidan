package event

import "time"

// Run events record what vidan's reviewer does. They come from the engine
// (Source engine), and vidan is the agent; the actor is the account vidan
// watches GitHub as. A run's subject carries its run ID.
const (
	// TypeRunStarted: vidan started a review of a pull request's head.
	TypeRunStarted Type = "run.started"
	// TypeRunFinished: the run ended. Any run.finished ends a run; only
	// RunSucceeded marks the head as reviewed.
	TypeRunFinished Type = "run.finished"
)

// Run statuses.
const (
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	// RunAbandoned: the run was found open with no one running it, for
	// example after vidan was killed.
	RunAbandoned = "abandoned"
	// RunCancelled: the run was stopped because what it reviews changed.
	RunCancelled = "cancelled"
)

// RunStarted is the payload of TypeRunStarted. Besides what is reviewed, it
// records the inputs of the decision to start, so that the decision never
// has to be recomputed from configuration that may have changed since.
type RunStarted struct {
	HeadSHA  string `json:"head_sha"`
	Reviewer string `json:"reviewer"` // which reviewer runs, e.g. "noop"
	// Attempt is 1 for the reviewer's first run of this head.
	Attempt  int               `json:"attempt"`
	Versions map[string]string `json:"versions"` // e.g. {"vidan": "v0.1.0"}

	Position     int       `json:"position"` // place in the queue, from 1
	LastActivity time.Time `json:"last_activity"`
	LastPush     time.Time `json:"last_push"`
	Quiet        string    `json:"quiet"` // a Go duration

	// The review budget: at most ReviewCount runs per ReviewInterval, in
	// intervals counted from when vidan started (-1: no limit).
	ReviewCount    int       `json:"review_count"`
	ReviewInterval string    `json:"review_interval"` // a Go duration
	IntervalStart  time.Time `json:"interval_start"`
	RunsBefore     int       `json:"runs_before"` // runs already started in this interval
}

// RunFinished is the payload of TypeRunFinished.
type RunFinished struct {
	HeadSHA string `json:"head_sha"`
	Status  string `json:"status"` // RunSucceeded, RunFailed, RunAbandoned or RunCancelled
	// ErrorKind classifies a failure for machines; Error is for people only.
	ErrorKind string `json:"error_kind,omitempty"`
	Error     string `json:"error,omitempty"`
}
