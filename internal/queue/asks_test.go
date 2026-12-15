package queue

import (
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/event"
)

// askRules: only my own pull requests wait, so a colleague's waits only when
// asked; the reviewer "claude" answers asks.
func askRules() Rules {
	r := rules()
	r.OwnPRs, r.Authors, r.Reviewer = true, []string{"me"}, "claude"
	return r
}

func (j *journal) asked(head string, when time.Time) *journal {
	return j.add(event.TypeReviewAsked, when, "vidan", event.ReviewAsked{Source: "asks", Key: "m1", HeadSHA: head})
}

// run records a run of head started at start and, unless status is empty,
// finished an hour later.
func (j *journal) run(id, head, reviewer string, start time.Time, status, kind string, turns int) *journal {
	j.add(event.TypeRunStarted, start, "vidan", event.RunStarted{HeadSHA: head, Reviewer: reviewer})
	j.events[len(j.events)-1].Subject.RunID = id
	if status != "" {
		j.add(event.TypeRunFinished, start.Add(time.Hour), "vidan", event.RunFinished{HeadSHA: head, Status: status, ErrorKind: kind, Turns: turns})
		j.events[len(j.events)-1].Subject.RunID = id
	}
	return j
}

func (j *journal) closed(when time.Time) *journal {
	return j.add(event.TypeClosed, when, "alice", struct{}{})
}

func TestAsks(t *testing.T) {
	ok, failed := event.RunSucceeded, event.RunFailed
	tests := []struct {
		name     string
		journal  func(j *journal)
		rules    func(r *Rules)
		waits    bool
		wantEnd  AskEnd
		wantRun  string
		noReason Reason // the reason it does not wait, when it does not
	}{
		{"a colleague's pull request waits once asked", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60))
		}, nil, true, "", "", ""},
		{"a draft waits once asked", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").add(event.TypeConvertedToDraft, at(1), "alice", struct{}{}).asked("h1", at(60))
		}, nil, true, "", "", ""},
		{"an approved one waits once asked", func(j *journal) {
			j.discovered("me", at(0)).pushedTo("", "h1", at(0), "").reviewed(1, "me", "APPROVED", at(1)).asked("h1", at(60))
		}, nil, true, "", "", ""},
		{"an idle one waits once asked", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(70))
		}, nil, true, "", "", ""},
		{"a run after the ask answers it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).run("r1", "h1", "claude", at(61), ok, "", 5)
		}, nil, false, AskReviewed, "r1", NotListed},
		{"a run of a newer head after the ask answers it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).
				pushedTo("h1", "h2", at(60.5), "").run("r1", "h2", "claude", at(61), ok, "", 5)
		}, nil, false, AskReviewed, "r1", NotListed},
		{"a run open at the ask, of its head, answers it", func(j *journal) {
			j.discovered("me", at(30)).pushedTo("", "h1", at(30), "").run("r1", "h1", "claude", at(59.5), "", "", 0).asked("h1", at(60))
			j.add(event.TypeRunFinished, at(60.5), "vidan", event.RunFinished{HeadSHA: "h1", Status: ok})
			j.events[len(j.events)-1].Subject.RunID = "r1"
		}, nil, true, AskReviewed, "r1", ""},
		{"a head reviewed before the ask: reused", func(j *journal) {
			j.discovered("me", at(30)).pushedTo("", "h1", at(30), "").run("r1", "h1", "claude", at(31), ok, "", 5).asked("h1", at(60))
		}, nil, true, AskReused, "r1", ""},
		{"the head moved: an older head's review does not answer it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").run("r1", "h1", "claude", at(1), ok, "", 5).asked("h2", at(60))
		}, nil, true, "", "", ""},
		{"a failed run leaves it open", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).run("r1", "h1", "claude", at(61), failed, event.ErrorReviewer, 3)
		}, nil, true, "", "", ""},
		{"its head failing too often ends it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).
				run("r1", "h1", "claude", at(61), failed, event.ErrorReviewer, 3).run("r2", "h1", "claude", at(63), failed, event.ErrorReviewer, 3)
		}, nil, false, AskFailed, "", NotListed},
		{"a head failed before the ask ends it at once", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").run("r1", "h1", "claude", at(1), failed, event.ErrorPrepare, 0).asked("h1", at(60))
		}, nil, false, AskFailed, "", NotListed},
		{"a newer head failing too often ends it, and a later push starts nothing", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).
				pushedTo("h1", "h2", at(60.2), "").run("r1", "h2", "claude", at(61), failed, event.ErrorTimeout, 1).
				pushedTo("h2", "h3", at(65), "")
		}, nil, false, AskFailed, "", NotListed},
		{"closed after the ask ends it, and a reopen does not revive it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).closed(at(61)).
				add(event.TypeReopened, at(62), "alice", struct{}{})
		}, nil, false, AskClosed, "", NotListed},
		{"a close from before the ask, recorded after it, ends nothing", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).closed(at(10)).
				add(event.TypeReopened, at(11), "alice", struct{}{})
		}, nil, true, "", "", ""},
		{"a one-shot review does not answer it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).run("r1", "h1", "claude", at(61), ok, "", 5)
			for i := range j.events {
				if j.events[i].Subject.RunID == "r1" {
					j.events[i].Source = event.SourceCLI
				}
			}
		}, nil, true, "", "", ""},
		{"another reviewer's run does not answer it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).run("r1", "h1", "noop", at(61), ok, "", 0)
		}, nil, true, "", "", ""},
		{"no reviewer known: no run answers it", func(j *journal) {
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60)).run("r1", "h1", "claude", at(61), ok, "", 5)
		}, func(r *Rules) { r.Reviewer = "" }, true, "", "", ""},
		{"a repository without review rules: an ask does not make it wait", func(j *journal) {
			j.repo = "acme/web"
			j.discovered("alice", at(0)).pushedTo("", "h1", at(0), "").asked("h1", at(60))
		}, nil, false, "", "", NoRules},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := newJournal(t)
			tt.journal(j)
			r := askRules()
			if tt.rules != nil {
				tt.rules(&r)
			}
			e := j.stand(r)
			if waits := e.Reason == ""; waits != tt.waits {
				t.Fatalf("waits = %v (reason %q), want %v", waits, e.Reason, tt.waits)
			}
			if !tt.waits && e.Reason != tt.noReason {
				t.Errorf("reason = %q, want %q", e.Reason, tt.noReason)
			}
			if len(e.Asks) != 1 {
				t.Fatalf("asks = %+v, want one", e.Asks)
			}
			if a := e.Asks[0]; a.End != tt.wantEnd || a.RunID != tt.wantRun {
				t.Errorf("ask end = %q run %q, want %q run %q", a.End, a.RunID, tt.wantEnd, tt.wantRun)
			}
			if open := e.Asks[0].End == ""; open == e.Asked.IsZero() {
				t.Errorf("Asked = %v with the ask's end %q", e.Asked, e.Asks[0].End)
			}
		})
	}
}

// TestAskedFirst: an asked pull request goes before the longest idle one.
func TestAskedFirst(t *testing.T) {
	idle := newJournal(t)
	idle.pr = 1
	idle.discovered("me", at(30)).pushedTo("", "a1", at(30), "")
	asked := newJournal(t)
	asked.pr = 2
	asked.discovered("alice", at(50)).pushedTo("", "b1", at(50), "").asked("b1", at(70))
	evs := append(idle.events, asked.events...)
	for i := range evs {
		evs[i].Seq = int64(i + 1)
	}
	q, err := Build(evs, askRules(), "me", now)
	if err != nil {
		t.Fatal(err)
	}
	var order []int
	for _, e := range q.Waiting {
		order = append(order, e.PR)
	}
	if len(order) != 2 || order[0] != 2 || order[1] != 1 {
		t.Fatalf("waiting = %v, want [2 1]", order)
	}
}
