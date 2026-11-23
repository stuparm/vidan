package event

import "fmt"

// A reviewer's run reports findings and sections, one event each, in the
// batch that finishes the run. These types are also the reviewer's output
// types (package reviewer aliases them), so a change to them is a new schema
// version.
const (
	// TypeFindingReported: a run reported a finding vidan accepted. Its
	// subject carries the run ID and the finding ID, "<run>/f<n>", numbered
	// from 1 in severity order.
	TypeFindingReported Type = "finding.reported"
	// TypeSectionReported: a run reported a section, such as a blast radius.
	// Its subject carries the run ID; sections keep the order of the journal.
	TypeSectionReported Type = "section.reported"
)

// FindingID names the nth finding of a run, from 1.
func FindingID(runID string, n int) string { return fmt.Sprintf("%s/f%d", runID, n) }

// ReportTypes are the event types that carry what a reviewer wrote. They are
// large, and only readers of reviews need them.
var ReportTypes = []Type{TypeFindingReported, TypeSectionReported}

// Severities are a finding's severities, most severe first: P0 breaks
// production or loses data, P1 is a real bug that normal use hits, P2 a bug
// in an edge case or a risky gap, P3 minor.
var Severities = []string{"P0", "P1", "P2", "P3"}

// Evidence backs a finding: what was read or measured, and where.
type Evidence struct {
	Source string `json:"source"` // e.g. "pkg/core/x.go:12-20" or "metrics, 7 d to T"
	Detail string `json:"detail"`
}

// Finding is one problem the reviewer reports.
type Finding struct {
	Rule      string     `json:"rule"` // skill/ID
	Severity  string     `json:"severity"`
	Path      string     `json:"path"`
	LineStart int        `json:"line_start"`
	LineEnd   int        `json:"line_end"`
	Symbol    string     `json:"symbol,omitempty"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	Evidence  []Evidence `json:"evidence"`
}

// FindingReported is the payload of TypeFindingReported.
type FindingReported struct {
	HeadSHA string `json:"head_sha"`
	Finding
}

// Rejected is a finding vidan did not accept, and why. Rejected findings
// stay in run.finished, out of the findings.
type Rejected struct {
	Finding Finding `json:"finding"`
	Reason  string  `json:"reason"`
}

// Tags make a section findable later.
type Tags struct {
	Services    []string `json:"services,omitempty"`
	EntryPoints []string `json:"entry_points,omitempty"`
	Alerts      []string `json:"alerts,omitempty"`
	Tickets     []string `json:"tickets,omitempty"`
}

// Section is a part of a review that is not a finding, such as a blast
// radius or the reasons for the change. It is the payload of
// TypeSectionReported.
type Section struct {
	Skill    string `json:"skill"`
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
	Tags     Tags   `json:"tags"`
}
