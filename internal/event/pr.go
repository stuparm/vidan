package event

import "time"

// Events about pull requests as GitHub shows them. For every event observed on
// GitHub, Actor is the GitHub login that caused the fact and Agent is
// AgentHuman, also when that login is a bot: AgentVidan is reserved for what
// vidan itself does. A deleted account appears as "ghost", as on GitHub.
const (
	// TypePRDiscovered records that vidan saw a pull request for the first
	// time. It is recorded once per pull request, ever, even if the pull
	// request leaves the discovery queries and comes back.
	TypePRDiscovered Type = "pr.discovered"

	TypeReviewRequested      Type = "pr.review_requested"
	TypeReviewRequestRemoved Type = "pr.review_request_removed"
	TypeConvertedToDraft     Type = "pr.converted_to_draft"
	TypeReadyForReview       Type = "pr.ready_for_review"
	TypeMerged               Type = "pr.merged"
	TypeClosed               Type = "pr.closed"
	TypeReopened             Type = "pr.reopened"
	TypeBaseChanged          Type = "pr.base_changed"
	TypeBaseForcePushed      Type = "pr.base_force_pushed"
	TypeReviewSubmitted      Type = "review.submitted"
	TypeReviewDismissed      Type = "review.dismissed"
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

// Reviewer is who a review was requested from.
type Reviewer struct {
	// Kind is user, team, bot or mannequin, or unknown when GitHub does not
	// show the reviewer (a team in an organization the token cannot see).
	Kind  string `json:"kind"`
	Login string `json:"login,omitempty"` // a login, or "org/team-slug" for a team
}

// ReviewRequest is the payload of TypeReviewRequested and
// TypeReviewRequestRemoved.
type ReviewRequest struct {
	Reviewer Reviewer `json:"reviewer"`
}

// Merged is the payload of TypeMerged.
type Merged struct {
	MergeCommitSHA string `json:"merge_commit_sha"`
}

// Closed is the payload of TypeClosed.
type Closed struct {
	StateReason string `json:"state_reason,omitempty"`
}

// BaseChanged is the payload of TypeBaseChanged.
type BaseChanged struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Automatic is set when GitHub retargeted the pull request because its
	// base branch was deleted, as happens in a stack.
	Automatic bool `json:"automatic"`
}

// BaseForcePushed is the payload of TypeBaseForcePushed: the base branch was
// rewritten, which changes what the pull request's diff is compared against.
type BaseForcePushed struct {
	Ref    string `json:"ref,omitempty"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// ReviewSubmitted is the payload of TypeReviewSubmitted.
type ReviewSubmitted struct {
	ReviewID int64 `json:"review_id"` // GitHub's database id of the review
	// State is APPROVED, CHANGES_REQUESTED or COMMENTED, or DISMISSED when
	// the review was dismissed before vidan saw it; the dismissal event then
	// carries the original state.
	State     string `json:"state"`
	CommitSHA string `json:"commit_sha"` // the head the review was made on
}

// ReviewDismissed is the payload of TypeReviewDismissed.
type ReviewDismissed struct {
	ReviewID      int64  `json:"review_id"`
	ReviewAuthor  string `json:"review_author"`
	PreviousState string `json:"previous_state"`
}
