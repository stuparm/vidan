package poller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// UnreachableAfter is how long GitHub must not answer, while the machine is
// awake, before the daemon adds a github.unreachable notification.
const UnreachableAfter = 15 * time.Minute

// StatusURL is GitHub's status page, the notification's link.
const StatusURL = "https://www.githubstatus.com"

// The passes an Outage follows.
const (
	DiscoveryPass = "discovery"
	TrackingPass  = "tracking"
)

// Outage follows the daemon's discovery and tracking passes, to tell a
// machine without a network from a failure in vidan. A pass that got no
// answer at all (github.Unreachable) is logged as a warning, not an error,
// and only an outage that lasts UnreachableAfter, the machine awake, adds a
// notification. Each kind of pass has its own outage, so that searches that
// succeed do not hide a tracking pass that keeps timing out; the note goes
// when every kind of pass has succeeded since.
//
// A laptop asleep with its lid closed wakes for a few seconds now and then,
// without a network: a pass that runs then gets no answer. So a gap of more
// than Gap since the previous pass, failed or not, starts every outage
// again: the machine slept, or the daemon was stopped, in between. Times are
// wall clock times: the monotonic clock stops while the machine sleeps.
//
// Outage is not safe for concurrent use.
type Outage struct {
	Journal *journal.Journal
	Log     *slog.Logger // nil logs nothing
	// After is how long an outage lasts before it is told; zero means
	// UnreachableAfter.
	After time.Duration
	// Gap is the longest time between the ends of two passes of an awake
	// daemon: the shortest pass interval plus the longest pass while GitHub
	// does not answer, each request of which can take the client's timeout.
	// A shorter Gap reads an outage as sleep, and never tells it.
	Gap time.Duration

	since  map[string]time.Time // per kind of pass: its first pass of the outage
	last   time.Time            // the previous pass, of any kind
	noteID string               // the open notification
}

// Pass records the outcome of a pass of kind pass (DiscoveryPass,
// TrackingPass) that ended at now, and reports whether err is GitHub not
// answering: the caller logs that as a warning. An error with any other
// failure in it (GitHub answered, or the journal failed) neither ends an
// outage nor extends it, and is the caller's to log.
func (o *Outage) Pass(ctx context.Context, pass string, err error, now time.Time) (noAnswer bool) {
	now = now.Round(0) // the wall clock
	if o.since == nil {
		o.since = map[string]time.Time{}
	}
	if !o.last.IsZero() && now.Sub(o.last) > o.Gap {
		for k := range o.since {
			o.since[k] = now // slept: every outage starts again
		}
	}
	o.last = now
	switch {
	case err == nil:
		delete(o.since, pass)
		if len(o.since) == 0 {
			o.answered(ctx, now)
		}
		return false
	case !github.Unreachable(err):
		return false
	}
	since, ok := o.since[pass]
	if !ok {
		since = now
		o.since[pass] = since
	}
	after := o.After
	if after <= 0 {
		after = UnreachableAfter
	}
	if o.noteID == "" && now.Sub(since) >= after {
		o.note(ctx, pass, since, err, now)
	}
	return true
}

// note adds the notification of pass's outage, which began at since.
func (o *Outage) note(ctx context.Context, pass string, since time.Time, err error, now time.Time) {
	minutes := int(now.Sub(since).Minutes())
	meanwhile := ""
	if pass == TrackingPass {
		meanwhile = " No review starts meanwhile: the queue decides on tracked events."
	}
	n := inbox.Notification{
		Kind:  inbox.KindGitHubUnreachable,
		Title: fmt.Sprintf("GitHub unreachable for %d min", minutes),
		Body: err.Error() + fmt.Sprintf("\n\nvidan's %s passes got no answer from GitHub for %d minutes, this machine awake: "+
			"the DNS lookup, the connection or the response failed or timed out.%s "+
			"vidan keeps polling, and clears this note when GitHub answers again. "+
			"Check the network or the VPN; the link is GitHub's status page.", pass, minutes, meanwhile),
		URL: StatusURL,
		// One note per outage: its kind of pass and its first pass tell
		// outages apart.
		Key: "github.unreachable:" + pass + ":" + since.UTC().Format(time.RFC3339Nano),
	}
	id, _, aerr := inbox.Add(context.WithoutCancel(ctx), o.Journal, n, inbox.Engine, now)
	if aerr != nil {
		o.log().Error("a notification could not be added to the inbox", "kind", n.Kind, "err", aerr)
		return
	}
	o.noteID = id
	o.log().Warn("GitHub unreachable", "minutes", minutes, "notification", id)
}

// answered dismisses the notification, once no outage is left.
func (o *Outage) answered(ctx context.Context, now time.Time) {
	if o.noteID == "" {
		return
	}
	e, err := inbox.DismissEvent(o.noteID, "GitHub answers again", inbox.Engine, now)
	if err == nil {
		_, err = o.Journal.Append(context.WithoutCancel(ctx), e)
	}
	if err != nil {
		o.log().Error("a notification could not be dismissed", "notification", o.noteID, "err", err)
		return
	}
	o.log().Info("GitHub answers again", "notification", o.noteID)
	o.noteID = ""
}

func (o *Outage) log() *slog.Logger {
	if o.Log != nil {
		return o.Log
	}
	return slog.New(slog.DiscardHandler)
}
