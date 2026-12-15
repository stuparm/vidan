package event

import "time"

// Run events record what vidan's reviewer does. The daemon's runs come from
// the engine (Source engine), with the account vidan watches GitHub as for
// actor; a one-shot review comes from the command line (Source cli), with
// actor "vidan". vidan is the agent of both. A run's subject carries its run
// ID.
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
	// example after vidan was killed, or it was stopped from the terminal.
	RunAbandoned = "abandoned"
	// RunCancelled: the run was stopped because what it reviews changed.
	RunCancelled = "cancelled"
)

// RunStarted is the payload of TypeRunStarted.
//
// Version 1 had the fields of RunDecision at the top level, and no review.
type RunStarted struct {
	HeadSHA  string            `json:"head_sha"`
	Reviewer string            `json:"reviewer"` // which reviewer runs, e.g. "noop" or "claude"
	Versions map[string]string `json:"versions"` // e.g. {"vidan": "v0.1.0"}

	// Decision is set by the engine: the inputs of its decision to start,
	// so that the decision never has to be recomputed from configuration
	// that may have changed since.
	Decision *RunDecision `json:"decision,omitempty"`
	// Review is set by a one-shot review: what it reviews, and with what.
	Review *RunReview `json:"review,omitempty"`
}

// RunDecision is why the engine started a run.
type RunDecision struct {
	// Attempt is 1 for the reviewer's first run of this head.
	Attempt int `json:"attempt"`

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

	// Asked is when the open ask that made the pull request wait was
	// accepted (it skips the quiet period); zero for none.
	Asked time.Time `json:"asked,omitzero"`
}

// RunReview is what a one-shot review reviews, and with what.
type RunReview struct {
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	Kind      string    `json:"kind"` // open, draft or merged
	MergeBase string    `json:"merge_base"`
	ReviewAt  time.Time `json:"review_at"`
	Skills    []string  `json:"skills"`
	SetHash   string    `json:"set_hash"`
	Model     string    `json:"model"` // as configured; RunFinished has the session's
	// MinSeverity is the least severe finding the run shows: a finding below
	// it is rejected. Empty in runs from before the threshold, which showed all.
	MinSeverity string `json:"min_severity,omitempty"`
}

// RunFinished is the payload of TypeRunFinished. Besides the status, a
// reviewer that ran records what its session cost and returned; the
// accepted findings and the sections are events of their own.
type RunFinished struct {
	HeadSHA string `json:"head_sha"`
	Status  string `json:"status"` // RunSucceeded, RunFailed, RunAbandoned or RunCancelled
	// ErrorKind classifies a failure for machines; Error is for people only.
	ErrorKind string `json:"error_kind,omitempty"`
	Error     string `json:"error,omitempty"`

	Model      string  `json:"model,omitempty"`
	CLIVersion string  `json:"cli_version,omitempty"`
	Turns      int     `json:"turns,omitempty"`
	DurationMS int64   `json:"duration_ms,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
	Tokens     *Tokens `json:"tokens,omitempty"`

	Summary    string     `json:"summary,omitempty"`
	NotChecked []string   `json:"not_checked,omitempty"`
	Rejected   []Rejected `json:"rejected,omitempty"`
	// Files maps each file of the run's directory, relative to it, to its
	// SHA-256, so that what the run saw and wrote can be checked later.
	Files map[string]string `json:"files,omitempty"`
}

// Error kinds of a run.
const (
	ErrorTimeout  = "timeout"   // the run did not finish in time
	ErrorBudget   = "budget"    // the session hit its spending limit
	ErrorInit     = "init"      // the session had more than a review may use
	ErrorNoOutput = "no_output" // the session ended without an answer
	ErrorSchema   = "schema"    // the answer did not match the schema
	ErrorCLI      = "cli"       // the CLI failed otherwise
	ErrorStopped  = "stopped"   // vidan was stopped, or the run was stopped from the terminal
	ErrorReviewer = "reviewer"  // the daemon's reviewer failed
	ErrorVidan    = "vidan"     // vidan failed around the session
	ErrorPrepare  = "prepare"   // the head could not be prepared, e.g. its diff is over the limit
)

// Tokens counts a session's tokens.
type Tokens struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}
