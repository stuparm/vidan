package job

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/outbound"
)

// RunNote runs a note job whose events up to n-1 are recorded: a repeat
// note replies in the thread of the overview its group's last triage
// posted (none posted: nothing to reply to, not delivered); a skip note is a
// new message. In thread mode both reply to the item's own message, which
// the delivery's find session finds first (not found: not delivered), and
// a repeat note still needs its group's last triage to have posted. The
// text comes from the pipeline's note templates.
func (r *Runner) RunNote(ctx context.Context, j Job, n int) (Outcome, error) {
	var out Outcome
	finish := func(f event.JobFinished) (Outcome, error) {
		f.Pipeline, f.Group, f.Kind, f.N = j.Pipeline.Name, j.Group, j.Kind, n
		f.CostUSD, f.URL = out.CostUSD, out.Delivered.URL
		out.Status = f.Status
		return out, r.write(context.WithoutCancel(ctx), event.TypeJobFinished, j.ID, n, f)
	}
	notDelivered := func(why string) (Outcome, error) {
		out.Err = fmt.Errorf("%s", why)
		return finish(event.JobFinished{Status: event.JobNotDelivered, Stage: event.StageDeliver, Error: why})
	}
	if j.Pipeline.Deliver != "on" {
		return finish(event.JobFinished{Status: event.JobDone})
	}
	thread := j.Pipeline.Delivery.Thread
	if thread && j.Pipeline.Delivery.Find == nil {
		// The earlier overview's reference is a reply, not a thread: only
		// the item's own message will do, and nothing here finds it.
		return notDelivered("in thread mode a note needs delivery.find to find the item's own message")
	}
	var text, ref, kind string
	switch j.Kind {
	case event.JobRepeat:
		earlier, err := r.posted(ctx, j.Of)
		if err != nil {
			return out, err
		}
		if earlier.Ref == "" {
			return notDelivered("the group's last triage posted nothing to reply to")
		}
		kind = event.DeliverRepeat
		if !thread {
			ref = earlier.Ref
		}
		text = repeatText(j.Pipeline, j, earlier.URL)
	case event.JobSkip:
		kind = event.DeliverSkip
		text = strings.NewReplacer("{reason}", j.Reason, "{scope}", ScopeText(j.Pipeline.Only)).Replace(j.Pipeline.Notes.Skip)
	default:
		return out, fmt.Errorf("job %s: %q is not a note", j.ID, j.Kind)
	}
	text = outbound.Chat(Redact(j.Pipeline, text), j.Pipeline.LinkHosts, j.Pipeline.Delivery.MessageCap)
	if w, found := outbound.Forbidden(text, j.Pipeline.Forbidden...); found {
		return notDelivered(fmt.Sprintf("the note holds %q, which is never posted", w))
	}
	sets, err := r.sets(j.Pipeline)
	if err != nil {
		return out, err
	}
	d, err := Prepare(ctx, r.StateDir, j.ID, nil)
	if err != nil {
		return out, err
	}
	defer d.Cleanup(context.WithoutCancel(ctx))

	if thread {
		r.progress("job %s: finding the message of %s", j.ID, j.Group)
		fstage, found, err := Find(ctx, r.Env, d, j, sets.find, r.now())
		out.CostUSD += fstage.Session.TotalCostUSD
		if err != nil {
			return out, err
		}
		if err := r.write(context.WithoutCancel(ctx), event.TypeStageFinished, j.ID, n, fstage.Finished(n, j.Pipeline.Delivery.Find.Model)); err != nil {
			return out, err
		}
		n++
		if found == "" {
			why := NoThread
			if fstage.Error != "" {
				why += " (the search failed: " + fstage.Error + ")"
			}
			return notDelivered(why)
		}
		ref = found
	}

	started := event.DeliveryStarted{N: n, Kind: kind, Mode: event.DeliverySkill, Level: event.LevelOn, Attempt: 1, TextSHA: shaOf(text)}
	inserted, err := r.writeInserted(context.WithoutCancel(ctx), event.TypeDeliveryStarted, j.ID, n, started)
	if err != nil {
		return out, err
	}
	if !inserted {
		return out, fmt.Errorf("job %s: delivery.started %d was already recorded: not delivering", j.ID, n)
	}
	n++
	r.progress("job %s: posting the %s note", j.ID, j.Kind)
	dstage, del, err := Deliver(ctx, r.Env, d, j.Pipeline, sets.deliver, text, TargetOf(j, ref))
	out.CostUSD += dstage.Session.TotalCostUSD
	out.Delivered = del
	if err != nil {
		return out, err
	}
	if err := r.write(context.WithoutCancel(ctx), event.TypeDeliveryFinished, j.ID, n, event.DeliveryFinished{
		N: n, Kind: kind, Mode: started.Mode, Level: started.Level, Attempt: 1, Status: del.Status, Ref: del.Ref, URL: del.URL, Thread: ref,
		Reason: del.Reason, AllowedWrites: del.AllowedWrites, CostUSD: dstage.Session.TotalCostUSD, Turns: dstage.Session.NumTurns,
		DurationMS: dstage.Session.DurationMS,
	}); err != nil {
		return out, err
	}
	n++
	if del.Status == event.DeliveryPosted || del.Status == event.DeliveryUnknown {
		return finish(event.JobFinished{Status: event.JobDone, Stage: event.StageDeliver})
	}
	return notDelivered("not delivered: " + del.Reason)
}

// posted is where job's overview went: its last delivery that posted.
func (r *Runner) posted(ctx context.Context, job string) (Delivered, error) {
	if job == "" {
		return Delivered{}, nil
	}
	evs, err := r.Journal.Read(ctx, journal.Query{Types: []event.Type{event.TypeDeliveryFinished}})
	if err != nil {
		return Delivered{}, err
	}
	var d Delivered
	for _, e := range evs {
		if e.Subject.Job != job {
			continue
		}
		var f event.DeliveryFinished
		if err := json.Unmarshal(e.Data, &f); err != nil {
			return Delivered{}, err
		}
		if f.Kind == event.DeliverReport && f.Status == event.DeliveryPosted {
			d = Delivered{Status: f.Status, Ref: f.Ref, URL: f.URL}
		}
	}
	return d, nil
}

// repeatText fills the repeat note's template: {cooldown} as minutes,
// {briefs} one indented row per new item, {earlier} the earlier overview's
// link.
func repeatText(p config.Pipeline, j Job, earlier string) string {
	var rows []string
	for _, it := range j.Items {
		row := it.Brief
		if row == "" {
			row = it.Title
		}
		rows = append(rows, "  "+row)
	}
	return strings.NewReplacer(
		"{cooldown}", fmt.Sprintf("%d min", int(time.Duration(p.Cooldown)/time.Minute)),
		"{briefs}", strings.Join(rows, "\n"),
		"{earlier}", earlier,
	).Replace(p.Notes.Repeat)
}

// ScopeText says what a pipeline's only rules let in: "name v1, v2 · name v3".
func ScopeText(rules []config.LabelRule) string {
	parts := make([]string, len(rules))
	for i, r := range rules {
		switch {
		case len(r.Tags) > 0:
			parts[i] = "tag " + strings.Join(r.Tags, ", ")
		case len(r.ExcludeTags) > 0:
			parts[i] = "no tag " + strings.Join(r.ExcludeTags, ", ")
		default:
			parts[i] = r.Name + " " + strings.Join(r.Values, ", ")
		}
	}
	return strings.Join(parts, " · ")
}
