package oneshot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/queue"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/scheduler"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// daemonFixture is a local clone with a feature branch, a GitHub that
// serves its pull request #42, a fake CLI, and a Daemon on all of them.
type daemonFixture struct {
	d          *Daemon
	head, base string
	pr         github.PullRequest
}

// newDaemonFixture's CLI prints its init, then runs body.
func newDaemonFixture(t *testing.T, body string) *daemonFixture {
	t.Helper()
	clone, base, head := newClone(t)
	f := &daemonFixture{head: head, base: base}
	f.pr = github.PullRequest{Number: 42, Title: "feat: change a", State: "open", HTMLURL: "https://github.com/acme/api/pull/42",
		CreatedAt: time.Now().Add(-3 * time.Hour), User: github.User{Login: "alice"},
		Head: github.Branch{Ref: "feature", SHA: head}, Base: github.Branch{Ref: "main", SHA: base}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/api/pulls/42" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(f.pr)
	}))
	t.Cleanup(srv.Close)

	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
case "$1" in
--version) echo "9.9.9 (Claude Code)"; exit 0 ;;
auth) echo '{"loggedIn":true,"email":"me@example.com","orgName":"Org"}'; exit 0 ;;
esac
echo '` + initLine + `'
` + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		GitHub: config.GitHub{Repos: map[string]config.Repo{
			"acme/api": {Review: &config.RepoReview{Skills: []string{"general"}}, LocalDir: clone},
		}},
		Review: config.Review{Claude: &config.Claude{Bin: bin, ConfigDir: t.TempDir(), ExpectOrg: "Org", MinVersion: "9.0.0",
			MaxVersion: "9.9.9", Model: "m", MaxBudgetUSD: 1, Timeout: config.Span(time.Minute)}},
	}
	set := skillset.Set{Skills: []skillset.Skill{{Name: "general", Rules: []skillset.Rule{{ID: "G1"}}}}, Text: "# general", Hash: "h1"}
	f.d = &Daemon{Config: cfg, GitHub: github.NewClient(srv.URL, "token", "test"), Token: "token", StateDir: t.TempDir(),
		Version: "test", Sets: map[string]skillset.Set{"acme/api": set}, Guard: "/usr/bin/true"}
	return f
}

const daemonAnswer = `echo '{"type":"result","subtype":"success","num_turns":3,"total_cost_usd":0.2,"structured_output":{"summary":"ok","findings":[{"rule":"general/G1","severity":"P2","path":"a.go","line_start":1,"line_end":1,"title":"Comment","body":"b","evidence":[]}],"sections":[],"not_checked":[]}}'`

func (f *daemonFixture) job() scheduler.Job {
	return scheduler.Job{RunID: "run-1", Repo: "acme/api", PR: 42, Head: f.head, StartedAt: time.Now().UTC().Truncate(time.Second)}
}

func TestDaemonPrepareNotNow(t *testing.T) {
	f := newDaemonFixture(t, daemonAnswer)
	ctx := context.Background()
	for name, change := range map[string]func(){
		"moved":  func() { f.pr.Head.SHA = f.base },
		"draft":  func() { f.pr.Draft = true },
		"closed": func() { f.pr.State = "closed" },
	} {
		saved := f.pr
		change()
		p := f.d.Prepare(ctx, f.job())
		if p.Status != scheduler.NotNow || p.Blocked || p.Err == nil {
			t.Errorf("%s: Prepare = %+v, want not now", name, p)
		}
		f.pr = saved
	}
	// A broken CLI blocks every pull request.
	f.d.Config.Review.Claude.ExpectOrg = "Other"
	if p := f.d.Prepare(ctx, f.job()); p.Status != scheduler.NotNow || !p.Blocked {
		t.Errorf("Prepare with the wrong login = %+v, want blocked", p)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.d.StateDir, "runs")); len(entries) != 0 {
		t.Errorf("not-now prepares left %d run directories", len(entries))
	}
}

// TestDaemonPrepareAskedDraft: a draft is prepared when someone asked for
// its review (docs/asks.md).
func TestDaemonPrepareAskedDraft(t *testing.T) {
	f := newDaemonFixture(t, daemonAnswer)
	f.pr.Draft = true
	job := f.job()
	job.Asked = true
	p := f.d.Prepare(context.Background(), job)
	if p.Status != scheduler.CanRun {
		t.Fatalf("Prepare of an asked draft = %+v, want can run", p)
	}
	f.d.Close(p)
}

// seed records pull request #42 of acme/api, pushed two hours ago, and
// returns a scheduler with the fixture's daemon on the journal.
func (f *daemonFixture) seed(t *testing.T, j *journal.Journal) (*scheduler.Scheduler, queue.Rules) {
	t.Helper()
	subject := event.Subject{Repo: "acme/api", PR: 42}
	pushed := time.Now().Add(-2 * time.Hour)
	d, _ := json.Marshal(event.PRDiscovered{Title: f.pr.Title, Author: "alice", State: "open", CreatedAt: pushed})
	h, _ := json.Marshal(event.HeadChanged{After: f.head, TimeSource: event.TimeSourceActivity})
	if _, err := j.Append(context.Background(),
		event.Event{DedupKey: "d", Type: event.TypePRDiscovered, SchemaVersion: 1, OccurredAt: pushed, Subject: subject,
			Source: event.SourceGitHub, Actor: "alice", Agent: event.AgentHuman, Data: d},
		event.Event{DedupKey: "h", Type: event.TypeHeadChanged, SchemaVersion: 1, OccurredAt: pushed, Subject: subject,
			Source: event.SourceGitHub, Actor: "alice", Agent: event.AgentHuman, Data: h},
	); err != nil {
		t.Fatal(err)
	}
	s := scheduler.New(j, f.d, scheduler.Settings{Budget: scheduler.Budget{Count: 4, Interval: time.Hour}, Quiet: 30 * time.Minute},
		map[string]string{"vidan": "test"}, time.Now,
		func(repo string, pr int, head string, at time.Time) string { return RunID(at, repo, pr, head) },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return s, queue.Rules{Repos: map[string]*queue.RepoRules{"acme/api": {UntilReviewedBy: []string{"me"}}}, Window: 48 * time.Hour}
}

func (f *daemonFixture) openJournal(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(context.Background(), filepath.Join(f.d.StateDir, "vidan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func TestDaemonTickStopped(t *testing.T) {
	f := newDaemonFixture(t, `trap 'echo "{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"num_turns\":2,\"total_cost_usd\":0.1}"; kill $p; exit 0' INT
sleep 30 >/dev/null & p=$!
wait`)
	j := f.openJournal(t)
	s, rules := f.seed(t, j)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	res, err := s.Tick(ctx, rules, "me")
	if err != nil {
		t.Fatal(err)
	}
	if res.Run == nil || res.Status != event.RunAbandoned || res.Outcome.Finished.ErrorKind != event.ErrorStopped ||
		res.Outcome.Finished.Turns != 2 {
		t.Fatalf("tick = %+v, outcome %+v", res, res.Outcome)
	}
	dir := filepath.Join(f.d.StateDir, "runs", res.Run.ID)
	if _, err := os.Stat(filepath.Join(dir, "checkout")); !os.IsNotExist(err) {
		t.Errorf("the worktree is still there: %v", err)
	}
	if session.Live(dir) {
		t.Error("the run still holds its lock")
	}
	evs, _ := j.Read(context.Background(), journal.Query{Types: []event.Type{event.TypeRunFinished}})
	if len(evs) != 1 || !strings.Contains(string(evs[0].Data), `"status":"abandoned","error_kind":"stopped"`) {
		t.Errorf("run.finished = %v", evs)
	}
}

// TestDaemonTick runs one tick of the scheduler with the daemon's reviewer:
// queue, prepare, review, record, then the review tables read it back as
// result.json has it.
func TestDaemonTick(t *testing.T) {
	f := newDaemonFixture(t, daemonAnswer)
	ctx := context.Background()
	j := f.openJournal(t)
	s, rules := f.seed(t, j)
	res, err := s.Tick(ctx, rules, "me")
	if err != nil {
		t.Fatal(err)
	}
	if res.Run == nil || res.Status != event.RunSucceeded || res.Outcome == nil || len(res.Outcome.Findings) != 1 {
		t.Fatalf("tick = %+v", res)
	}
	dir := filepath.Join(f.d.StateDir, "runs", res.Run.ID)
	if _, err := os.Stat(filepath.Join(dir, "checkout")); !os.IsNotExist(err) {
		t.Errorf("the worktree is still there: %v", err)
	}
	if session.Live(dir) {
		t.Error("the run still holds its lock")
	}
	if err := reviews.Sync(ctx, j); err != nil {
		t.Fatal(err)
	}
	got, err := reviews.Load(ctx, j, res.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "review", "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if mustJSON(t, got) != strings.TrimSpace(string(saved)) {
		t.Errorf("read back:\n%s\nresult.json:\n%s", mustJSON(t, got), saved)
	}
	// The next tick has nothing to do: the head is reviewed.
	res, err = s.Tick(ctx, rules, "me")
	if err != nil || res.Run != nil || len(res.Plan.Items) != 1 || res.Plan.Items[0].State != scheduler.Reviewed {
		t.Errorf("second tick = %+v, %v", res, err)
	}
	evs, _ := j.Read(ctx, journal.Query{Types: []event.Type{event.TypeRunStarted}})
	var sp event.RunStarted
	if len(evs) != 1 || json.Unmarshal(evs[0].Data, &sp) != nil || sp.Review == nil || sp.Decision == nil ||
		sp.Versions["claude"] != "9.9.9" || sp.Reviewer != "claude" {
		t.Errorf("run.started = %s", fmt.Sprint(evs))
	}
}
