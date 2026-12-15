package job

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// Notification kinds of a pipeline, as <pipeline>.<suffix>, each listed in
// the pipeline's notify to be used.
const (
	NotifyAnswered = "answered" // vidan answered an alert: its overview was posted
	NotifyFailed   = "failed"   // a job failed
	NotifyUnknown  = "unknown"  // a delivery may have been written: check it by hand
	NotifyFix      = "fix"      // a fix's branch is pushed: a person opens the pull request
)

// notify adds the job's notification, one line per alert group:
//   - answered: the first delivered overview of a group adds the line; later
//     ones (repeats, re-checks) add nothing unless the verdict changed, which
//     replaces the line; once the user dismissed it, the next answer adds a
//     new line;
//   - failed: one open line per group, also for an overview that was not
//     posted (a note not posted is no failure);
//   - unknown: always a line: each such delivery needs a look by hand;
//   - a verdict listed in notify: a delivered overview with that verdict
//     adds its own line, <pipeline>.<verdict>, one per group while it is
//     open, besides the answered line.
//
// The answered and verdict lines carry the verdict, whose symbol vidan
// watch shows.
//
// It is not for on-demand jobs: their user saw them run.
func (r *Runner) notify(ctx context.Context, j Job, out Outcome) error {
	if r.Producer.Source != inbox.Engine.Source {
		return nil
	}
	p := j.Pipeline
	want := func(k string) bool { return slices.Contains(p.Notify, k) }
	switch {
	case out.Delivered.Status == event.DeliveryUnknown && want(NotifyUnknown):
		return r.addNote(ctx, j, NotifyUnknown, fmt.Sprintf("%s: check by hand whether the overview of %s was posted", p.Name, j.Group),
			"The delivery's write was allowed but its result never came: it may have been posted. It is never retried.\n\nReport: "+out.Report, "", "", false)
	case out.Status == event.JobFailed && want(NotifyFailed):
		return r.addNote(ctx, j, NotifyFailed, fmt.Sprintf("%s: the job for %s failed", p.Name, j.Group),
			fmt.Sprintf("%v\n\nReport: %s", out.Err, out.Report), "", "", true)
	case out.Status == event.JobNotDelivered && j.Kind == event.JobTriage && want(NotifyFailed):
		// An investigation nobody would see otherwise.
		return r.addNote(ctx, j, NotifyFailed, fmt.Sprintf("%s: the overview of %s was not posted", p.Name, j.Group),
			fmt.Sprintf("%v\n\nReport: %s", out.Err, out.Report), "", "", true)
	case out.Status == event.JobDone && out.Delivered.Status == event.DeliveryPosted && out.Investigation != nil:
		inv := out.Investigation
		title := fmt.Sprintf("%s: answered · %s · %s", j.Group, inv.Verdict, inv.RootCause)
		body := fmt.Sprintf("Verdict %s, confidence %s.\n%s\n\nOverview: %s\nReport: %s", inv.Verdict, inv.Confidence, inv.RootCause, out.Delivered.URL, out.Report)
		if want(NotifyAnswered) {
			if err := r.answered(ctx, j, title, body, out.Delivered.URL, inv.Verdict); err != nil {
				return err
			}
		}
		if want(inv.Verdict) {
			return r.addNote(ctx, j, inv.Verdict, title, body, out.Delivered.URL, inv.Verdict, true)
		}
	}
	return nil
}

// answered keeps one answered line per group.
func (r *Runner) answered(ctx context.Context, j Job, title, body, url, verdict string) error {
	kind := j.Pipeline.Name + "." + NotifyAnswered
	open, err := r.openNote(ctx, j, kind)
	if err != nil || open == nil {
		if err != nil {
			return err
		}
		return r.addNote(ctx, j, NotifyAnswered, title, body, url, verdict, false)
	}
	prev, err := r.lastVerdict(ctx, j)
	if err != nil {
		return err
	}
	if prev == verdict {
		return nil // known: the line stands
	}
	d, err := inbox.DismissEvent(open.ID, "replaced by a newer answer with another verdict", inbox.Engine, r.now())
	if err != nil {
		return err
	}
	if _, err := r.Journal.Append(context.WithoutCancel(ctx), d); err != nil {
		return err
	}
	return r.addNote(ctx, j, NotifyAnswered, title, body, url, verdict, false)
}

// openNote is the group's open notification of kind, if any.
func (r *Runner) openNote(ctx context.Context, j Job, kind string) (*inbox.Item, error) {
	items, err := inbox.Load(ctx, r.Journal, false)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if it.Kind == kind && it.Pipeline == j.Pipeline.Name && it.Group == j.Group {
			return &it, nil
		}
	}
	return nil, nil
}

// lastVerdict is the verdict of the group's last delivered triage before
// this job.
func (r *Runner) lastVerdict(ctx context.Context, j Job) (string, error) {
	evs, err := r.Journal.Read(ctx, journal.Query{Types: []event.Type{event.TypeJobFinished}})
	if err != nil {
		return "", err
	}
	verdict := ""
	for _, e := range evs {
		if e.Subject.Job == j.ID {
			continue
		}
		var f event.JobFinished
		if json.Unmarshal(e.Data, &f) != nil || f.Pipeline != j.Pipeline.Name || f.Group != j.Group || f.Kind != event.JobTriage {
			continue
		}
		if f.Status == event.JobDone && f.URL != "" {
			verdict = f.Verdict
		}
	}
	return verdict, nil
}

// addNote adds a notification of the pipeline's kind <pipeline>.<suffix>,
// with the verdict it tells of, if any; with onePerGroup, not while the
// group has one open.
func (r *Runner) addNote(ctx context.Context, j Job, suffix, title, body, url, verdict string, onePerGroup bool) error {
	kind := j.Pipeline.Name + "." + suffix
	if onePerGroup {
		open, err := r.openNote(ctx, j, kind)
		if err != nil || open != nil {
			return err
		}
	}
	if url != "" && inbox.CheckURL(url) != nil {
		url = ""
	}
	_, _, err := inbox.Add(context.WithoutCancel(ctx), r.Journal, inbox.Notification{
		Kind: kind, Title: strings.TrimSpace(title), Body: body, URL: url, Key: suffix + ":" + j.ID,
		Pipeline: j.Pipeline.Name, Group: j.Group, Verdict: verdict,
	}, r.Producer, r.now())
	return err
}
