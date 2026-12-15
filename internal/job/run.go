package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/skillset"
)

// Runner runs jobs to their end and records them: the investigation, the
// delivery, and each stage's, delivery's and job's events. The events of a
// job's end are written even after ctx ends, so a stopped job is recorded as
// such and never left open.
type Runner struct {
	Env      Env
	Config   config.Config
	Journal  *journal.Journal
	StateDir string
	// Token fetches the repositories' base commits (and pushes a fix's
	// branch); empty for public ones.
	Token string
	// GitHub reads what a fix needs to know (an existing pull request, a
	// branch); nil without fixes.
	GitHub GitHubReads
	// Fixes lets a delivered triage that passes the gate hand over to its
	// fix (Outcome.Fix): the daemon, or `pipeline run --fix`.
	Fixes bool
	// Producer writes the job's events: inbox.Engine for the daemon's jobs,
	// the user for an on-demand job.
	Producer inbox.Producer
	Now      func() time.Time
	Log      io.Writer // progress lines; nil for none
}

// Outcome is how a job ended.
type Outcome struct {
	Status        string // an event.Job* status
	Investigation *Investigation
	Delivered     Delivered
	Report        string // the job's report.md
	CostUSD       float64
	Err           error  // what failed, when Status is failed
	ErrorClass    string // whose failure it was: an event.Class* (engine = vidan's own)
	// Fix, when set, is the fix that follows the delivered triage: run it
	// with RunFixLine, which owns the job's directory from here on.
	Fix *FixHandover
}

// Run runs a job whose events up to n-1 are recorded (job.queued, and
// job.started as the (n-1)th): investigation, then delivery when the
// pipeline delivers, then job.finished.
func (r *Runner) Run(ctx context.Context, j Job, n int) (Outcome, error) {
	var out Outcome
	finish := func(f event.JobFinished) (Outcome, error) {
		f.Pipeline, f.Group, f.Kind, f.N = j.Pipeline.Name, j.Group, j.Kind, n
		f.CostUSD = out.CostUSD
		if out.Investigation != nil {
			f.Verdict, f.Confidence, f.Title = out.Investigation.Verdict, out.Investigation.Confidence, out.Investigation.RootCause
		}
		f.URL = out.Delivered.URL
		out.Status, out.ErrorClass = f.Status, f.ErrorClass
		if err := r.write(context.WithoutCancel(ctx), event.TypeJobFinished, j.ID, n, f); err != nil {
			return out, err
		}
		if err := r.notify(ctx, j, out); err != nil {
			r.progress("job %s: its notification was not added: %v", j.ID, err)
		}
		return out, nil
	}
	failed := func(stage string, err error, kind, class string) (Outcome, error) {
		out.Err = err
		return finish(event.JobFinished{Status: event.JobFailed, Stage: stage, Error: err.Error(), ErrorKind: kind, ErrorClass: class})
	}

	// Someone else took the item since it was queued: not ours to answer.
	if why := j.taken(); why != "" {
		out.Err = fmt.Errorf("the item is taken: %s", why)
		return finish(event.JobFinished{Status: event.JobNotDelivered, Stage: event.StageClaim, Error: out.Err.Error()})
	}
	sets, err := r.sets(j.Pipeline)
	if err != nil {
		return failed(event.StageInvestigate, err, event.ErrorVidan, event.ClassEngine)
	}
	repos, err := r.repos(j.Pipeline)
	if err != nil {
		return failed(event.StageInvestigate, err, event.ErrorVidan, event.ClassEngine)
	}
	r.progress("job %s: preparing %d checkout(s)", j.ID, len(repos))
	d, err := Prepare(ctx, r.StateDir, j.ID, repos)
	if err != nil {
		return failed(event.StageInvestigate, err, event.ErrorVidan, event.ClassEnvironment)
	}
	// A delivered triage that a fix follows hands its directory (and the
	// knowledge's history line, which then names the fix) to the fix lane.
	handed := false
	defer func() {
		if !handed {
			d.Cleanup(context.WithoutCancel(ctx))
		}
	}()
	out.Report = filepath.Join(d.Path, "report.md")

	jk, err := r.knowledgeOf(j)
	if err != nil {
		r.progress("job %s: %v: investigating without knowledge", j.ID, err)
	} else if jk != nil {
		j.Knowledge = &jk.k
	}
	var alertLink, rev string
	if len(d.Worktrees) > 0 {
		rev = d.Worktrees[0].SHA
	}
	learn := func() {
		if err := r.learn(jk, j, out.Investigation, out.Delivered, alertLink, rev, ""); err != nil {
			r.progress("job %s: the knowledge file was not written: %v", j.ID, err)
		}
	}
	// A fix that follows sets pr: on that line when it ends.
	setPR := func(prState string) {
		if err := r.setPR(jk, out.Delivered.URL, prState); err != nil {
			r.progress("job %s: the knowledge file's pr: was not set: %v", j.ID, err)
		}
	}
	// Claim an item nobody holds, right before its investigation. A failed
	// claim fails the job before anything else is written (it may be tried
	// again: no delivery started).
	if j.Pipeline.Claim != nil && j.Pipeline.Deliver == "on" && len(j.Items) > 0 && j.Items[0].HeldBy == "" {
		r.progress("job %s: claiming %s", j.ID, j.Items[0].Key)
		cstage, err := Claim(ctx, r.Env, d, j.Pipeline, sets.claim, TargetOf(j, ""))
		out.CostUSD += cstage.Session.TotalCostUSD
		if err != nil {
			return failed(event.StageClaim, err, event.ErrorVidan, event.ClassEngine)
		}
		if werr := r.write(context.WithoutCancel(ctx), event.TypeStageFinished, j.ID, n, cstage.Finished(n, j.Pipeline.Claim.Model)); werr != nil {
			return out, werr
		}
		n++
		if cstage.Status != event.StageSucceeded {
			out.Err = fmt.Errorf("%s", cstage.Error)
			return finish(event.JobFinished{Status: event.JobFailed, Stage: event.StageClaim, Error: cstage.Error,
				ErrorKind: cstage.ErrorKind, ErrorClass: cstage.ErrorClass})
		}
	}
	r.progress("job %s: investigating %s", j.ID, j.Group)
	stage, inv, err := Investigate(ctx, r.Env, d, j, sets.investigate, r.now())
	out.CostUSD += stage.Session.TotalCostUSD
	if err != nil {
		return failed(event.StageInvestigate, err, event.ErrorVidan, event.ClassEngine)
	}
	if werr := r.write(context.WithoutCancel(ctx), event.TypeStageFinished, j.ID, n, stage.Finished(n, j.Pipeline.Investigate.Model)); werr != nil {
		return out, werr
	}
	n++
	if inv == nil {
		out.Err = fmt.Errorf("%s", stage.Error)
		return finish(event.JobFinished{Status: event.JobFailed, Stage: event.StageInvestigate, Error: stage.Error,
			ErrorKind: stage.ErrorKind, ErrorClass: stage.ErrorClass})
	}
	out.Investigation = inv
	events := filepath.Join(stage.Dir, "events.jsonl")
	if len(j.Items) > 0 {
		if alertLink, err = MessageLink(j.Pipeline.Delivery, j.Items[0].Labels, inv, events); err != nil || alertLink == "" {
			alertLink = j.Items[0].URL
		}
	}
	defer learn()
	// dry (a delivery session with its read tools only, saying where it would
	// post) is not built yet: until it is, dry delivers nothing, like off.
	if j.Pipeline.Deliver != "on" {
		return finish(event.JobFinished{Status: event.JobDone, Stage: event.StageInvestigate})
	}
	// In thread mode the overview replies to the item's own message, which
	// the investigation must have found: without it nothing is posted.
	thread := ""
	if j.Pipeline.Delivery.Thread {
		if thread, err = MessageRef(j.Pipeline.Delivery, inv, events); err != nil {
			return failed(event.StageDeliver, err, event.ErrorVidan, event.ClassEngine)
		}
		if thread == "" {
			out.Err = errors.New(NoThread)
			return finish(event.JobFinished{Status: event.JobNotDelivered, Stage: event.StageDeliver, Error: NoThread})
		}
	}

	text, forbidden, err := Message(j.Pipeline, j, inv, events)
	if err != nil {
		return failed(event.StageDeliver, err, event.ErrorVidan, event.ClassEngine)
	}
	if forbidden != "" {
		r.progress("job %s: the overview holds %q: posting the title line only", j.ID, forbidden)
		if _, _, err := inbox.Add(context.WithoutCancel(ctx), r.Journal, inbox.Notification{
			Kind:  j.Pipeline.Name + ".failed",
			Title: fmt.Sprintf("%s: the overview of %s was withheld", j.Pipeline.Name, j.Group),
			Body:  fmt.Sprintf("It holds %q, which is never posted. The report: %s", forbidden, out.Report),
			Key:   "withheld:" + j.ID,
		}, r.Producer, r.now()); err != nil {
			return out, err
		}
	}
	// Re-checked right before the write: taken meanwhile, nothing is posted.
	if why := j.taken(); why != "" {
		out.Err = fmt.Errorf("the item is taken: %s", why)
		return finish(event.JobFinished{Status: event.JobNotDelivered, Stage: event.StageDeliver, Error: out.Err.Error()})
	}
	started := event.DeliveryStarted{N: n, Kind: event.DeliverReport, Mode: event.DeliverySkill, Level: event.LevelOn, Attempt: 1}
	started.TextSHA = shaOf(text)
	inserted, err := r.writeInserted(context.WithoutCancel(ctx), event.TypeDeliveryStarted, j.ID, n, started)
	if err != nil {
		return out, err
	}
	if !inserted {
		// Another writer took this delivery's place: it may be posting.
		return out, fmt.Errorf("job %s: delivery.started %d was already recorded: not delivering", j.ID, n)
	}
	n++
	r.progress("job %s: delivering", j.ID)
	// A new message, or in thread mode a reply to the item's message.
	dstage, del, err := Deliver(ctx, r.Env, d, j.Pipeline, sets.deliver, text, TargetOf(j, thread))
	out.CostUSD += dstage.Session.TotalCostUSD
	out.Delivered = del
	if err != nil {
		return failed(event.StageDeliver, err, event.ErrorVidan, event.ClassEngine)
	}
	if werr := r.write(context.WithoutCancel(ctx), event.TypeDeliveryFinished, j.ID, n, event.DeliveryFinished{
		N: n, Kind: started.Kind, Mode: started.Mode, Level: started.Level, Attempt: 1, Status: del.Status,
		Ref: del.Ref, URL: del.URL, Thread: thread, Reason: del.Reason, AllowedWrites: del.AllowedWrites,
		CostUSD: dstage.Session.TotalCostUSD, Turns: dstage.Session.NumTurns, DurationMS: dstage.Session.DurationMS,
	}); werr != nil {
		return out, werr
	}
	n++
	switch del.Status {
	case event.DeliveryPosted, event.DeliveryUnknown:
		o, err := finish(event.JobFinished{Status: event.JobDone, Stage: event.StageDeliver})
		if err == nil && r.Fixes && del.Status == event.DeliveryPosted && j.Pipeline.Fix != nil {
			h := &FixHandover{Job: j, Dir: d, Inv: inv, Report: del, Overview: text, Thread: thread,
				AlertLink: alertLink, N: n + 1, learn: setPR}
			switch {
			case FixGate(j.Pipeline, inv):
				handed, o.Fix = true, h
			case j.Pipeline.Fix.Publish == "on":
				// No fix session, but a fix that publishes always says
				// whether there is a pull request, and why not.
				h.Skip = SkipLowConfidence
				handed, o.Fix = true, h
			}
		}
		return o, err
	}
	out.Err = fmt.Errorf("not delivered: %s", del.Reason)
	return finish(event.JobFinished{Status: event.JobNotDelivered, Stage: event.StageDeliver, Error: del.Reason,
		ErrorKind: dstage.ErrorKind, ErrorClass: dstage.ErrorClass})
}

type stageSets struct{ claim, investigate, find, deliver skillset.Set }

// sets loads the stages' skills now, so a job runs with the skills on disk
// when it starts.
func (r *Runner) sets(p config.Pipeline) (stageSets, error) {
	lib, err := skillset.Load(r.Config.Review.SkillsDir)
	if err != nil {
		return stageSets{}, err
	}
	var s stageSets
	if s.investigate, err = lib.Set(p.Investigate.Skills); err != nil {
		return stageSets{}, err
	}
	if p.Deliver == "on" {
		if s.deliver, err = lib.Set(p.Delivery.Skills); err != nil {
			return stageSets{}, err
		}
		if f := p.Delivery.Find; f != nil {
			if s.find, err = lib.Set(f.Skills); err != nil {
				return stageSets{}, err
			}
		}
		if c := p.Claim; c != nil {
			if s.claim, err = lib.Set(c.Skills); err != nil {
				return stageSets{}, err
			}
		}
	}
	return s, nil
}

// repos resolves the pipeline's repositories from github.repos.
func (r *Runner) repos(p config.Pipeline) ([]Repo, error) {
	var out []Repo
	for _, name := range p.Repos {
		gr, ok := r.Config.GitHub.Repos[name]
		if !ok || gr.LocalDir == "" || gr.Base == "" {
			return nil, fmt.Errorf("pipeline %s: github.repos[%s] needs local_dir and base", p.Name, name)
		}
		out = append(out, Repo{Name: name, LocalDir: gr.LocalDir, Base: gr.Base, Token: r.Token})
	}
	return out, nil
}

// write records the job's nth event.
func (r *Runner) write(ctx context.Context, typ event.Type, job string, n int, payload any) error {
	_, err := r.writeInserted(ctx, typ, job, n, payload)
	return err
}

// writeInserted records the job's nth event and says whether the journal
// inserted it (false: an event with its key was there).
func (r *Runner) writeInserted(ctx context.Context, typ event.Type, job string, n int, payload any) (bool, error) {
	e, err := Event(typ, job, n, payload, r.Producer, r.now())
	if err != nil {
		return false, err
	}
	inserted, err := r.Journal.Append(ctx, e)
	if err != nil {
		return false, fmt.Errorf("record %s of job %s: %w", typ, job, err)
	}
	return len(inserted) == 1, nil
}

// Event builds a job's nth event.
func Event(typ event.Type, job string, n int, payload any, p inbox.Producer, at time.Time) (event.Event, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		DedupKey: event.JobKey(job, n), Type: typ, SchemaVersion: event.SchemaVersion(typ), OccurredAt: at,
		Subject: event.Subject{Job: job}, Source: p.Source, Actor: p.Actor, Agent: p.Agent, Data: data,
	}, nil
}

func (r *Runner) progress(format string, a ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, format+"\n", a...)
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func shaOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
