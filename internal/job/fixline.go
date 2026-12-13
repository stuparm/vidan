package job

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/outbound"
)

// shadowLine is the fix line while publish is off: what would be pushed.
const shadowLine = "🔧 Fix ready, not pushed (publish is off): {title} · branch `{branch}`"

// FixLineText is the fix line for out, from the fix's line templates: where
// the fix went, the pull request the alert has, or why there is no fix (at
// most 400 characters of reason).
func FixLineText(f config.Fix, out FixOutcome) string {
	reason := strings.Join(strings.Fields(out.Reason), " ")
	if r := []rune(reason); len(r) > 400 {
		reason = string(r[:400]) + "…"
	}
	fill := func(tmpl string) string {
		return strings.NewReplacer("{title}", out.Title, "{url}", out.URL, "{branch}", out.Branch,
			"{number}", strconv.Itoa(out.Number), "{reason}", reason).Replace(tmpl)
	}
	switch out.Status {
	case FixPushed:
		return fill(f.Lines.Pushed)
	case FixExists:
		return fill(f.Lines.Exists)
	case FixWouldPublish:
		return fill(shadowLine)
	}
	return fill(f.Lines.None)
}

// DeliverFixLine posts the fix line where the report went: in the item's
// own thread in thread mode, otherwise as a reply to the report's message.
// It is recorded as a delivery of kind fix from n, in a session directory
// of its own; it returns the next n.
func (r *Runner) DeliverFixLine(ctx context.Context, j Job, d *Dir, out FixOutcome, report Delivered, thread string, n int) (int, Delivered, error) {
	p := j.Pipeline
	ref := thread
	if ref == "" {
		ref = report.Ref
	}
	if ref == "" {
		return n, Delivered{Status: event.DeliveryFailed, Reason: "the report was not posted: the fix line has nowhere to go"}, nil
	}
	text := outbound.Chat(Redact(p, FixLineText(*p.Fix, out)), p.LinkHosts, p.Delivery.MessageCap)
	if w, found := outbound.Forbidden(text, p.Forbidden...); found {
		return n, Delivered{Status: event.DeliveryRefused, Reason: fmt.Sprintf("the fix line holds %q, which is never posted", w)}, nil
	}
	sets, err := r.sets(p)
	if err != nil {
		return n, Delivered{}, err
	}
	started := event.DeliveryStarted{N: n, Kind: event.DeliverFix, Mode: event.DeliverySkill, Level: event.LevelOn, Attempt: 1, TextSHA: shaOf(text)}
	inserted, err := r.writeInserted(context.WithoutCancel(ctx), event.TypeDeliveryStarted, j.ID, n, started)
	if err != nil {
		return n, Delivered{}, err
	}
	if !inserted {
		return n, Delivered{}, fmt.Errorf("job %s: delivery.started %d was already recorded: not delivering", j.ID, n)
	}
	n++
	r.progress("job %s: posting the fix line", j.ID)
	stage, del, err := deliverIn(ctx, r.Env, d, p, sets.deliver, text, ref, "deliver-fix")
	if err != nil {
		return n, del, err
	}
	if err := r.write(context.WithoutCancel(ctx), event.TypeDeliveryFinished, j.ID, n, event.DeliveryFinished{
		N: n, Kind: event.DeliverFix, Mode: started.Mode, Level: started.Level, Attempt: 1, Status: del.Status, Ref: del.Ref, URL: del.URL,
		Thread: ref, Reason: del.Reason, AllowedWrites: del.AllowedWrites, CostUSD: stage.Session.TotalCostUSD, Turns: stage.Session.NumTurns,
		DurationMS: stage.Session.DurationMS,
	}); err != nil {
		return n, del, err
	}
	return n + 1, del, nil
}
