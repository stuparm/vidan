package job

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
)

// FixHandover is what a delivered triage hands its fix: the job, its
// directory (still held, its worktrees in place), what the fix line and
// the pull request link to, and the knowledge's history line, written once
// the fix says what came of it.
type FixHandover struct {
	Job       Job
	Dir       *Dir
	Inv       *Investigation
	Report    Delivered // the overview as it was posted
	Overview  string    // its text
	Thread    string    // the thread it replied in (thread mode); empty: a new message
	AlertLink string
	N         int // the job's next event
	learn     func(prState string)
}

// FixGate says whether a triage gets a fix run: the pipeline fixes, it
// delivers, and the investigation is not of low confidence (parity: the fix
// session decides the rest).
func FixGate(p config.Pipeline, inv *Investigation) bool {
	return p.Fix != nil && p.Deliver == "on" && inv != nil && inv.Confidence != "low"
}

// RunFixLine runs a delivered triage's fix to its end and records it: the
// alert's pull request if it has one, else the fix, its review and rework,
// and publishing; the fix line where the overview went; fix.finished; the
// knowledge's history line, naming the pull request; and, for a pushed fix,
// a notification. It owns h.Dir and removes its worktrees when it ends. A
// stop records the fix as abandoned.
func (r *Runner) RunFixLine(ctx context.Context, h *FixHandover) FixOutcome {
	defer h.Dir.Cleanup(context.WithoutCancel(ctx))
	j, n, f := h.Job, h.N, h.Job.Pipeline.Fix
	var out FixOutcome
	var line Delivered
	logErr := func(what string, err error) {
		if err != nil {
			r.progress("job %s: %s: %v", j.ID, what, err)
		}
	}
	branch, err := BranchName(f.Branch, j)
	if err := r.write(context.WithoutCancel(ctx), event.TypeFixStarted, j.ID, n,
		event.FixStarted{N: n, Pipeline: j.Pipeline.Name, Group: j.Group, Repo: f.Repo, Branch: branch}); err != nil {
		logErr("fix.started was not recorded", err)
		return FixOutcome{Status: FixFailed, Reason: err.Error()}
	}
	n++
	switch {
	case err != nil:
		out.Status, out.Reason = FixFailed, err.Error()
	case r.GitHub == nil:
		out.Status, out.Reason = FixFailed, "no GitHub client to check for the alert's pull request"
	default:
		r.progress("job %s: fixing %s on %s", j.ID, j.Group, branch)
		out = r.fix(ctx, h, branch, &n)
	}
	// The fix line goes where the overview went only when the fix
	// publishes: a shadow (publish off) posts nothing there, and says what
	// came of it in vidan watch instead.
	publish := f.Publish == "on"
	if ctx.Err() != nil && out.Status != FixPushed {
		out.Status, out.Reason = event.FixAbandoned, "the daemon stopped while the fix ran"
	} else if ctx.Err() == nil && out.Status != "" && publish {
		var err error
		n, line, err = r.DeliverFixLine(ctx, j, h.Dir, out, h.Report, h.Thread, n)
		if err != nil {
			line.Status = event.DeliveryFailed
			out.Reason = joinReason(out.Reason, "the fix line was not posted: "+err.Error())
		} else if line.Status != event.DeliveryPosted && line.Reason != "" {
			out.Reason = joinReason(out.Reason, "the fix line was not posted: "+line.Reason)
		}
	}
	logErr("fix.finished was not recorded", r.write(context.WithoutCancel(ctx), event.TypeFixFinished, j.ID, n, event.FixFinished{
		N: n, Pipeline: j.Pipeline.Name, Group: j.Group, Status: out.Status, Reason: out.Reason, Repo: f.Repo,
		Branch: out.Branch, URL: out.URL, Number: out.Number, Commits: out.Commits, CostUSD: out.CostUSD,
		Line: line.Status, LineURL: line.URL,
	}))
	if h.learn != nil {
		h.learn(prState(out))
	}
	if out.Status == FixPushed || (!publish && out.Status != event.FixAbandoned) {
		logErr("its notification was not added", r.notifyFix(ctx, j, h, out))
	}
	return out
}

// fix is RunFixLine's middle: the pull request the alert has, else the fix
// and its publishing. It advances *n past the events it records.
func (r *Runner) fix(ctx context.Context, h *FixHandover, branch string, n *int) FixOutcome {
	j, f := h.Job, h.Job.Pipeline.Fix
	pattern, err := BranchPattern(f.Branch, j)
	if err != nil {
		return FixOutcome{Status: FixFailed, Reason: err.Error()}
	}
	pr, err := ExistingPR(ctx, r.GitHub, f.Repo, branch, pattern)
	switch {
	case err != nil:
		return FixOutcome{Status: FixFailed, Reason: err.Error()}
	case pr != nil:
		return FixOutcome{Status: FixExists, Number: pr.Number, Title: pr.Title, URL: pr.HTMLURL, Branch: pr.Head.Ref}
	}
	out, next, err := r.RunFix(ctx, j, h.Dir, h.Inv, h.Overview, *n)
	*n = next
	if err != nil {
		return FixOutcome{Status: FixFailed, Reason: "the fix could not run: " + err.Error(), CostUSD: out.CostUSD}
	}
	if out.Status == FixCommitted {
		next, err := r.Publish(ctx, j, h.Dir, &out, branch, h.AlertLink, h.Report.URL, *n)
		*n = next
		if err != nil {
			out.Status, out.Reason = FixFailed, "the fix could not be published: "+err.Error()
		}
	}
	return out
}

// prState is the knowledge history line's pr: the pull request or where to
// open it, else what came of the fix.
func prState(out FixOutcome) string {
	switch {
	case out.URL != "" && (out.Status == FixExists || out.Status == FixPushed):
		return out.URL
	case out.Status == FixFailed, out.Status == FixSkipped:
		return "skipped"
	}
	return out.Status
}

// notifyFix adds the pipeline's fix line to the inbox: for a pushed fix (a
// person opens the pull request), and in a shadow for every fix (what it
// would have posted). Never for an on-demand job, nor unless the pipeline's
// notify lists fix.
func (r *Runner) notifyFix(ctx context.Context, j Job, h *FixHandover, out FixOutcome) error {
	if r.Producer.Source != inbox.Engine.Source {
		return nil
	}
	want := false
	for _, k := range j.Pipeline.Notify {
		want = want || k == NotifyFix
	}
	if !want {
		return nil
	}
	if out.Status == FixPushed {
		return r.addNote(ctx, j, NotifyFix, fmt.Sprintf("%s: a fix is pushed · %s", j.Group, out.Title),
			fmt.Sprintf("Branch %s. Open the pull request: %s", out.Branch, out.URL), out.URL, false)
	}
	what := out.Title
	if what == "" {
		what = out.Reason
	}
	body := fmt.Sprintf("Publish is off: nothing was posted or pushed.\nWould post: %s\n\nRun: %s", FixLineText(*j.Pipeline.Fix, out), h.Dir.Path)
	return r.addNote(ctx, j, NotifyFix, fmt.Sprintf("%s: fix %s (shadow) · %s", j.Group, out.Status, what), body, out.URL, false)
}

// DropFix ends a fix that will not run (the lane is busy, or the daemon is
// stopping before it started): fix.finished as skipped, the knowledge's
// history line, and the directory removed.
func (r *Runner) DropFix(ctx context.Context, h *FixHandover, reason string) {
	defer h.Dir.Cleanup(context.WithoutCancel(ctx))
	j := h.Job
	_ = r.write(context.WithoutCancel(ctx), event.TypeFixFinished, j.ID, h.N, event.FixFinished{
		N: h.N, Pipeline: j.Pipeline.Name, Group: j.Group, Status: FixSkipped, Reason: reason, Repo: j.Pipeline.Fix.Repo,
	})
	if h.learn != nil {
		h.learn("skipped")
	}
}

// AbandonFixes returns the events that end, as abandoned, every fix a
// daemon started and never finished (it was killed while the fix ran): at
// the daemon's start nothing runs them. The job's worktrees are removed by
// the next sweep (their directory's lock is free).
func AbandonFixes(ctx context.Context, j *journal.Journal, p inbox.Producer, now time.Time) ([]event.Event, error) {
	evs, err := j.Read(ctx, journal.Query{Types: event.PipelineTypes})
	if err != nil {
		return nil, err
	}
	type fix struct {
		started  *event.FixStarted
		finished bool
		n        int
	}
	fixes := map[string]*fix{}
	var order []string
	for _, e := range evs {
		id := e.Subject.Job
		if id == "" {
			continue
		}
		var nOf struct {
			N int `json:"n"`
		}
		_ = json.Unmarshal(e.Data, &nOf)
		f := fixes[id]
		if f == nil {
			f = &fix{}
			fixes[id] = f
			order = append(order, id)
		}
		f.n = max(f.n, nOf.N)
		switch e.Type {
		case event.TypeFixStarted:
			var s event.FixStarted
			if json.Unmarshal(e.Data, &s) == nil {
				f.started = &s
			}
		case event.TypeFixFinished:
			f.finished = true
		}
	}
	var out []event.Event
	for _, id := range order {
		f := fixes[id]
		if f.started == nil || f.finished {
			continue
		}
		n := f.n + 1
		e, err := Event(event.TypeFixFinished, id, n, event.FixFinished{
			N: n, Pipeline: f.started.Pipeline, Group: f.started.Group, Status: event.FixAbandoned, Repo: f.started.Repo,
			Branch: f.started.Branch, Reason: "the daemon stopped while the fix ran",
		}, p, now)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func joinReason(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
