package event

import "time"

// Events about pull requests as GitHub shows them. For every event observed on
// GitHub, Actor is the GitHub login that caused the fact (for a pull request,
// its author) and Agent is AgentHuman: vidan only observes here.

// TypePRDiscovered records that vidan saw a pull request for the first time.
// It is recorded once per pull request, ever, even if the pull request leaves
// the discovery queries and comes back.
const (
	TypePRDiscovered          Type = "pr.discovered"
	PRDiscoveredSchemaVersion      = 1
)

// PRDiscovered is the payload of TypePRDiscovered: the pull request as it was
// when vidan first saw it.
type PRDiscovered struct {
	NodeID  string `json:"node_id"`
	Title   string `json:"title"`
	Author  string `json:"author"`
	URL     string `json:"url"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	BaseRef string `json:"base_ref"`
	BaseSHA string `json:"base_sha"`
	HeadRef string `json:"head_ref"`
	HeadSHA string `json:"head_sha"`
	// HeadRepo is "owner/name" of the head branch's repository. It differs
	// from the subject's repository for a fork, and is empty if the fork was
	// deleted.
	HeadRepo  string    `json:"head_repo,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Query     string    `json:"query"` // the discovery query that found it first
}
