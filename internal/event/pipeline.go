package event

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// Item events record what a source returned: a source is an executable vidan
// runs on a timer, and each thing it reports (an alert, a ticket) is an item.
// They come from the source (Source TriggerSource(name)) with actor "vidan",
// and their subject carries the item (ItemRef). Each item's events are
// numbered from 1 (N), so an item that leaves and comes back, or goes from
// version A to B and back to A, is recorded each time (ItemKey).
const (
	// TypeItemSeen: an item the source did not report before, or one that
	// came back after it was gone.
	TypeItemSeen Type = "item.seen"
	// TypeItemChanged: an item the source reports with another version.
	TypeItemChanged Type = "item.changed"
	// TypeItemGone: an item a source that returns its whole set no longer
	// reports.
	TypeItemGone Type = "item.gone"
)

// Item is the payload of TypeItemSeen and TypeItemChanged: the item as the
// source returned it. Its data (a JSON object the source attaches for the
// pipeline's runs) is stored apart, by its SHA-256.
type Item struct {
	Source string `json:"source"`
	Key    string `json:"key"`
	// N numbers the item's events, from 1.
	N          int               `json:"n"`
	Version    string            `json:"version,omitempty"`
	Group      string            `json:"group"`
	Title      string            `json:"title"`
	URL        string            `json:"url,omitempty"`
	OccurredAt time.Time         `json:"occurred_at"`
	EndedAt    *time.Time        `json:"ended_at,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	// Tags are names the item carries, without values (a ticket's labels).
	Tags []string `json:"tags,omitempty"`
	// Brief is the item's one-line description for notes about it.
	Brief string `json:"brief,omitempty"`
	// Skip is the source's reason to leave the item alone, if it has one.
	Skip string `json:"skip,omitempty"`
	// HeldBy names who holds the item at the source, such as the assignee
	// of a ticket.
	HeldBy  string `json:"held_by,omitempty"`
	DataSHA string `json:"data_sha,omitempty"`
}

// ItemGone is the payload of TypeItemGone.
type ItemGone struct {
	Source  string `json:"source"`
	Key     string `json:"key"`
	N       int    `json:"n"`
	Version string `json:"version,omitempty"`
}

// ItemRef is the subject's reference to an item: its source and key.
func ItemRef(source, key string) string { return source + "/" + key }

// Job events record what a pipeline does with a group of items: a job runs
// the pipeline's stages (investigate, deliver) for one group. The daemon's
// jobs come from the engine (Source engine); a job someone starts from the
// command line comes from there (Source cli), and the daemon's policy leaves
// it out of cooldowns, budgets and its queue. Their subject carries the job
// (Job). Each job's events are numbered from 1 (N, JobKey), across all the
// types below, so a job queued again after a usage limit, or a delivery
// tried again, is recorded each time.
const (
	// TypeJobQueued: a job entered its pipeline's queue, or a started job
	// went back to it (Requeue).
	TypeJobQueued Type = "job.queued"
	// TypeJobSkipped: the policy decided a group gets no job now (SkipReason).
	// It has no job; its subject carries the group's first item.
	TypeJobSkipped Type = "job.skipped"
	// TypeJobStarted: a worker started the job.
	TypeJobStarted Type = "job.started"
	// TypeJobFinished: the job ended. Any job.finished ends a job.
	TypeJobFinished Type = "job.finished"
	// TypeStageFinished: one stage of the job ended.
	TypeStageFinished Type = "stage.finished"
	// TypeDeliveryStarted: vidan is about to write outside the machine (a
	// chat post). A delivery started and never finished is never tried
	// again: it may have been written.
	TypeDeliveryStarted Type = "delivery.started"
	// TypeDeliveryFinished: the delivery ended.
	TypeDeliveryFinished Type = "delivery.finished"
	// TypeFixPushed: vidan pushed a fix's branch (a person opens the pull
	// request): the branch now holds the job's fix commits.
	TypeFixPushed Type = "fix.pushed"
	// TypeFixStarted: a delivered triage's fix began. Its job finished
	// before: the fix runs on in the pipeline's fix lane.
	TypeFixStarted Type = "fix.started"
	// TypeFixFinished: the fix ended. A fix.started without one was cut
	// short (it is ended as abandoned at the daemon's next start).
	TypeFixFinished Type = "fix.finished"
)

// FixAbandoned is the status of a fix the daemon stopped (or was killed)
// while it ran.
const FixAbandoned = "abandoned"

// FixStarted is the payload of TypeFixStarted.
type FixStarted struct {
	N        int    `json:"n"`
	Pipeline string `json:"pipeline"`
	Group    string `json:"group"`
	Repo     string `json:"repo"`
	Branch   string `json:"branch,omitempty"`
}

// FixFinished is the payload of TypeFixFinished.
type FixFinished struct {
	N        int      `json:"n"`
	Pipeline string   `json:"pipeline"`
	Group    string   `json:"group"`
	Status   string   `json:"status"` // committed, pushed, exists, held, would_publish, skipped, failed, abandoned
	Reason   string   `json:"reason,omitempty"`
	Repo     string   `json:"repo,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	URL      string   `json:"url,omitempty"` // where the pull request is opened, or the one that exists
	Number   int      `json:"number,omitempty"`
	Commits  []string `json:"commits,omitempty"`
	CostUSD  float64  `json:"cost_usd,omitempty"`
	// Line is what came of the fix line (a Delivery... status; empty: none
	// was posted), LineURL where it went.
	Line    string `json:"line,omitempty"`
	LineURL string `json:"line_url,omitempty"`
}

// PipelineTypes are the event types of sources and pipelines.
var PipelineTypes = []Type{
	TypeItemSeen, TypeItemChanged, TypeItemGone,
	TypeJobQueued, TypeJobSkipped, TypeJobStarted, TypeJobFinished,
	TypeStageFinished, TypeDeliveryStarted, TypeDeliveryFinished, TypeFixPushed, TypeFixStarted, TypeFixFinished,
	TypeAskReceived,
}

// ReviewLaneSkips are the event types the review lane's readers (the
// scheduler, vidan queue) never need: the large reports, and everything of
// sources and pipelines, which are many and about no pull request.
var ReviewLaneSkips = append(append([]Type{}, ReportTypes...), PipelineTypes...)

// Job kinds: what a job does.
const (
	JobTriage = "triage" // investigate the group and deliver the report
	JobRepeat = "repeat" // a note that the group fired again inside its cooldown
	JobSkip   = "skip"   // a note that an item is out of the pipeline's scope
)

// Reasons a group gets no job (JobSkipped).
const (
	SkipSeeded     = "seeded"       // present at the first poll, or older than max_age after a gap
	SkipHandsOff   = "hands_off"    // the source's own skip reason
	SkipUnrouted   = "unrouted"     // no pipeline matches the item
	SkipOutOfScope = "out_of_scope" // the pipeline's only rules leave it out
	SkipOverBudget = "over_budget"  // the pipeline's budget is spent for now
	SkipQueueFull  = "queue_full"   // the pipeline's queue is full
	SkipNoReport   = "no_report"    // a repeat note with no report of the group to refer to
)

// Stages of a job.
const (
	StageClaim       = "claim" // the write that makes the item the user's own, before the investigation
	StageInvestigate = "investigate"
	StageFind        = "find" // a note's search for the item's own message, in thread mode
	StageDeliver     = "deliver"
	StageFix         = "fix"    // a write-mode session fixes the cause in the job's worktree
	StageReview      = "review" // a read-only session reviews the fix
	StageRework      = "rework" // one more write-mode session on the review's findings
)

// Job and stage statuses.
const (
	JobDone         = "done"
	JobNotDelivered = "not_delivered" // done, but the report found no place to go
	JobFailed       = "failed"
	JobCancelled    = "cancelled" // e.g. queued longer than max_queue_age
	JobAbandoned    = "abandoned" // found open with no one running it

	StageSucceeded = "succeeded"
	StageFailed    = "failed"
	StageLimited   = "limited" // the account's usage limit stopped it; the job is queued again
)

// Error classes say whose a failure is, for the breaker and for the user:
// vidan's own (engine), the model's or the CLI's (model), or the machine's
// and the network's (environment).
const (
	ClassEngine      = "engine"
	ClassModel       = "model"
	ClassEnvironment = "environment"
)

// ErrorLimit: the account's usage limit was reached.
const ErrorLimit = "limit"

// Delivery kinds: what a delivery writes.
const (
	DeliverReport = "report" // a triage job's report
	DeliverRepeat = "repeat" // the note that a group fired again
	DeliverSkip   = "skip"   // the note that an item is out of scope
	DeliverFix    = "fix"    // the fix line, where the report went
)

// Delivery modes, levels and statuses.
const (
	DeliverySkill = "skill" // a Claude session with one pinned write tool
	DeliveryExec  = "exec"  // a script

	LevelOn  = "on"
	LevelDry = "dry" // the session has the read tools only, and says where it would write

	DeliveryPosted    = "posted"
	DeliveryWouldPost = "would_post"
	DeliveryNotFound  = "not_found" // no place to write, e.g. the alert's message never came
	DeliveryFailed    = "failed"    // nothing was written
	DeliveryUnknown   = "unknown"   // it may have been written: check by hand, never retried
	DeliveryRefused   = "refused"   // vidan refused the text, e.g. a forbidden word
)

// JobItem is an item as a job took it.
type JobItem struct {
	Key        string     `json:"key"`
	Version    string     `json:"version,omitempty"`
	N          int        `json:"n"` // the item event the job saw
	OccurredAt time.Time  `json:"occurred_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

// JobQueued is the payload of TypeJobQueued.
type JobQueued struct {
	N        int    `json:"n"`
	Pipeline string `json:"pipeline"`
	Group    string `json:"group"`
	Kind     string `json:"kind"` // JobTriage, JobRepeat or JobSkip
	// Items are the group's items when the job was queued.
	Items []JobItem `json:"items"`
	// Chronic is set for a group triaged again because it still fires after
	// its cooldown.
	Chronic bool `json:"chronic,omitempty"`
	// Requeue says why a started job is queued again, such as ErrorLimit.
	Requeue string `json:"requeue,omitempty"`
	// Of is the job whose report a note refers to.
	Of string `json:"of,omitempty"`
	// Reason says why a skip note's items are out of the pipeline's scope.
	Reason string `json:"reason,omitempty"`
}

// JobSkipped is the payload of TypeJobSkipped.
type JobSkipped struct {
	Pipeline string    `json:"pipeline"`
	Group    string    `json:"group"`
	Kind     string    `json:"kind"`
	Reason   string    `json:"reason"` // a Skip... reason
	Detail   string    `json:"detail,omitempty"`
	Items    []JobItem `json:"items"`
}

// JobStarted is the payload of TypeJobStarted.
type JobStarted struct {
	N        int    `json:"n"`
	Pipeline string `json:"pipeline"`
	Group    string `json:"group"`
	Kind     string `json:"kind"`
	// Attempt is 1 for the job's first start.
	Attempt  int               `json:"attempt"`
	SetHash  string            `json:"set_hash,omitempty"` // the skills the job runs with
	Versions map[string]string `json:"versions,omitempty"`
}

// JobFinished is the payload of TypeJobFinished.
type JobFinished struct {
	N        int    `json:"n"`
	Pipeline string `json:"pipeline"`
	Group    string `json:"group"`
	Kind     string `json:"kind"`
	Status   string `json:"status"` // a Job... status
	// Stage is the last stage the job reached.
	Stage string `json:"stage,omitempty"`
	// ErrorKind and ErrorClass classify a failure for machines; Error is for
	// people only.
	ErrorKind  string  `json:"error_kind,omitempty"`
	ErrorClass string  `json:"error_class,omitempty"`
	Error      string  `json:"error,omitempty"`
	Verdict    string  `json:"verdict,omitempty"`
	Confidence string  `json:"confidence,omitempty"`
	Title      string  `json:"title,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
	// URL is where the job's report went, if it went somewhere.
	URL string `json:"url,omitempty"`
}

// StageFinished is the payload of TypeStageFinished. It carries what a
// session cost and the small parts of what it returned; the rest stays in
// the stage's result file, named by its SHA-256.
type StageFinished struct {
	N       int    `json:"n"`
	Stage   string `json:"stage"`
	Attempt int    `json:"attempt"`
	Status  string `json:"status"` // a Stage... status

	ErrorKind  string `json:"error_kind,omitempty"`
	ErrorClass string `json:"error_class,omitempty"`
	Error      string `json:"error,omitempty"`

	Model      string  `json:"model,omitempty"`
	CLIVersion string  `json:"cli_version,omitempty"`
	Turns      int     `json:"turns,omitempty"`
	DurationMS int64   `json:"duration_ms,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
	Tokens     *Tokens `json:"tokens,omitempty"`
	// Utilization is the account's usage, 0 to 1, as the session last saw it;
	// LimitResetsAt is when a limit that stopped it ends.
	Utilization   *float64   `json:"utilization,omitempty"`
	LimitResetsAt *time.Time `json:"limit_resets_at,omitempty"`

	ResultSHA  string `json:"result_sha,omitempty"`
	Verdict    string `json:"verdict,omitempty"`
	Confidence string `json:"confidence,omitempty"`
	Title      string `json:"title,omitempty"`
	// FixWanted is whether an investigation would want a fix.
	FixWanted *bool `json:"fix_wanted,omitempty"`
}

// DeliveryStarted is the payload of TypeDeliveryStarted.
type DeliveryStarted struct {
	N       int    `json:"n"`
	Kind    string `json:"kind"`  // a Deliver... kind
	Mode    string `json:"mode"`  // DeliverySkill or DeliveryExec
	Level   string `json:"level"` // LevelOn or LevelDry
	Attempt int    `json:"attempt"`
	// TextSHA is the SHA-256 of the text to write.
	TextSHA string `json:"text_sha"`
}

// DeliveryFinished is the payload of TypeDeliveryFinished.
type DeliveryFinished struct {
	N       int    `json:"n"`
	Kind    string `json:"kind"`
	Mode    string `json:"mode"`
	Level   string `json:"level"`
	Attempt int    `json:"attempt"`
	Status  string `json:"status"` // a Delivery... status
	Ref     string `json:"ref,omitempty"`
	URL     string `json:"url,omitempty"`
	// Thread is the thread the text replied in (the item's own message in
	// thread mode, the overview for a note); empty for a new message.
	Thread string `json:"thread,omitempty"`
	Reason string `json:"reason,omitempty"`
	// AllowedWrites counts the write calls the guard let through.
	AllowedWrites int     `json:"allowed_writes"`
	CostUSD       float64 `json:"cost_usd,omitempty"`
	Turns         int     `json:"turns,omitempty"`
	DurationMS    int64   `json:"duration_ms,omitempty"`
}

// FixPushed is the payload of TypeFixPushed.
type FixPushed struct {
	N      int    `json:"n"`
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	SHA    string `json:"sha"` // the branch's head: the last fix commit
	URL    string `json:"url"` // where a person opens the pull request
}

// ItemKey keys the nth event of a source's item.
func ItemKey(source, key string, n int) string { return seqKey("item", n, source, key) }

// JobKey keys the nth event of a job.
func JobKey(jobID string, n int) string { return seqKey("job", n, jobID) }

// seqKey keys the nth event of an object vidan numbers itself, in a key
// space of its own; ids are length-prefixed, as in DerivedKey.
func seqKey(scope string, n int, ids ...string) string {
	h := sha256.New()
	for _, v := range append([]string{scope, strconv.Itoa(n)}, ids...) {
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(v)))
		h.Write(l[:])
		h.Write([]byte(v))
	}
	return "seq:" + hex.EncodeToString(h.Sum(nil))
}

// JobID names a job, like a run ID: the UTC time, the pipeline, the group,
// and six hex digits of a hash of these in full and the job's kind (one poll
// can queue a triage and a note of the same group). Only [a-z0-9-] and the
// time's T and Z: the ID is a directory name and goes into commands.
func JobID(at time.Time, pipeline, group, kind string) string {
	at = at.UTC()
	sum := sha256.Sum256([]byte(strconv.Itoa(len(pipeline)) + ":" + pipeline + "\x00" + strconv.Itoa(len(group)) + ":" + group +
		"\x00" + kind + "\x00" + strconv.FormatInt(at.UnixNano(), 10)))
	return at.Format("20060102T150405Z") + "-" + slug(pipeline, 20) + "-" + slug(group, 24) + "-" + hex.EncodeToString(sum[:3])
}

// slug keeps a-z and 0-9 (after lower-casing), turns every run of other
// characters into one hyphen, and cuts it to at most max characters; an
// empty result is "x".
func slug(s string, max int) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	out := b.String()
	if len(out) > max {
		out = strings.TrimRight(out[:max], "-")
	}
	if out == "" {
		return "x"
	}
	return out
}
