package event

import "time"

// TypeCommentPosted: vidan posted a run's review as a pull request comment.
// Its subject carries the run's repository (as the run recorded it), the pull
// request and the run ID.
const TypeCommentPosted Type = "comment.posted"

// CommentPosted is the payload of TypeCommentPosted.
type CommentPosted struct {
	HeadSHA   string    `json:"head_sha"`
	CommentID int64     `json:"comment_id"`
	URL       string    `json:"url"`
	PostedAt  time.Time `json:"posted_at"`
	// BodySHA256 is the SHA-256 of the body posted, so that what reached
	// GitHub can be checked against the recorded review.
	BodySHA256 string `json:"body_sha256"`
	Truncated  bool   `json:"truncated,omitempty"` // the body was cut to fit a comment
	Forced     bool   `json:"forced,omitempty"`    // posted with --force
	// Backfilled: the comment was found on GitHub with no event for it (a
	// crash, or a request that timed out after GitHub took it), and recorded
	// then; PostedAt is the comment's creation time.
	Backfilled bool `json:"backfilled,omitempty"`
}
