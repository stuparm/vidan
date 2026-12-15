package event

import "regexp"

// Notification events keep vidan's inbox: what vidan, or another tool through
// vidan notify, wants the user to see. Their subject carries the
// notification's ID, and, for a notification about a review, the run's
// repository, pull request and run ID. vidan's own notifications come from
// the engine with actor "vidan"; the ones other tools add, and every
// dismissal, come from the command line (Source cli) as the user's.
const (
	// TypeNotificationCreated: a notification entered the inbox.
	TypeNotificationCreated Type = "notification.created"
	// TypeNotificationDismissed: the user cleared a notification, or vidan
	// cleared one that a later fact made obsolete. A notification is
	// dismissed at most once.
	TypeNotificationDismissed Type = "notification.dismissed"
)

// NotificationCreated is the payload of TypeNotificationCreated.
type NotificationCreated struct {
	// Kind names what the notification is about, such as "review.posted";
	// the inbox shows one symbol per kind.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	URL   string `json:"url,omitempty"` // where the notification leads, http(s)
	// From names the tool that added it through vidan notify.
	From string `json:"from,omitempty"`
	// Pipeline and Group name the pipeline and the group of items a
	// pipeline's notification is about: a newer one of the same pipeline
	// and group replaces it.
	Pipeline string `json:"pipeline,omitempty"`
	Group    string `json:"group,omitempty"`
	// Verdict is the verdict of the investigation a pipeline's notification
	// tells of, which picks the symbol vidan watch shows for it. Missing
	// from notifications added before it was recorded: an older reader
	// ignores it.
	Verdict string `json:"verdict,omitempty"`
}

// NotificationDismissed is the payload of TypeNotificationDismissed.
type NotificationDismissed struct {
	// Reason says why vidan cleared it; empty when the user did.
	Reason string `json:"reason,omitempty"`
}

// NotificationName matches a notification's kind and the From of a tool that
// adds one: lower-case letters, digits, '.', '_' and '-', at most 40.
var NotificationName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)
