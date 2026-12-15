package event

// Events of review asks: an item of a source that links a pull request asks
// vidan to review that pull request once (docs/asks.md).
const (
	// TypeAskReceived records a pull request link in an item of the source
	// that review.asks reads, in the batch of the poll that saw it: one per
	// item and link, ever.
	TypeAskReceived Type = "ask.received"
	// TypeReviewAsked records an ask vidan accepted: the pull request waits
	// for one review. Its subject is the pull request.
	TypeReviewAsked Type = "pr.review_asked"
)

// AskReceived is the payload of TypeAskReceived.
type AskReceived struct {
	Source string `json:"source"`
	Key    string `json:"key"` // the item's
	// ItemURL is the item's own link, such as the message that asks.
	ItemURL string `json:"item_url,omitempty"`
	Repo    string `json:"repo"` // "owner/name", as the link spells it
	PR      int    `json:"pr"`
	// Seeded says the source's first poll saw it: it asks for nothing, so
	// that what was there before vidan read the source starts no review.
	Seeded bool `json:"seeded,omitempty"`
}

// ReviewAsked is the payload of TypeReviewAsked.
type ReviewAsked struct {
	Source  string `json:"source"`
	Key     string `json:"key"`
	ItemURL string `json:"item_url,omitempty"`
	// HeadSHA is the pull request's head on GitHub when vidan accepted the
	// ask: the journal's own can be minutes behind.
	HeadSHA string `json:"head_sha"`
}
