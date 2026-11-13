package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/queue"
)

func TestQueueRules(t *testing.T) {
	cfg := config.Config{
		GitHub: config.GitHub{Repos: map[string]config.Repo{
			"acme/api": {Review: &config.RepoReview{UntilReviewedBy: []string{config.Me, "acme/core"}}},
			"acme/web": {},
		}},
		Review: config.Review{Window: config.Span(48 * time.Hour), OwnPRs: true, SkipAuthors: []string{"dependabot[bot]"}},
	}
	r := queueRules(cfg, "alice")
	if api := r.Repos["acme/api"]; api == nil || strings.Join(api.UntilReviewedBy, ",") != "alice,acme/core" {
		t.Errorf("acme/api rules = %+v", api)
	}
	if web, ok := r.Repos["acme/web"]; !ok || web != nil {
		t.Errorf("acme/web = %+v (present %v), want watched without rules", web, ok)
	}
	if r.Window != 48*time.Hour || !r.OwnPRs || strings.Join(r.SkipAuthors, ",") != "dependabot[bot]" {
		t.Errorf("rules = %+v", r)
	}
}

func TestPrintQueue(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	q := queue.Queue{
		Waiting: []queue.Entry{{Repo: "acme/api", PR: 7, Title: "Add cache", Author: "alice", LastActivity: now.Add(-72 * time.Hour)}},
		Others: []queue.Entry{
			{Repo: "acme/api", PR: 8, Author: "bob", Reason: queue.Reviewed,
				Verdict: &queue.Verdict{Author: "carol", State: "CHANGES_REQUESTED", For: "acme/core", At: now.Add(-5 * time.Hour)}},
			{Repo: "acme/api", PR: 9, Author: "bob", Reason: queue.Idle, LastActivity: now.Add(-20 * 24 * time.Hour)},
			{Repo: "acme/web", PR: 3, Author: "bob", Reason: queue.Draft},
		},
		Closed: []queue.Entry{{Repo: "acme/api", PR: 1, Author: "dave", Reason: queue.Closed}},
	}
	var out bytes.Buffer
	if err := printQueue(&out, q, "alice", config.Span(14*24*time.Hour), now, false); err != nil {
		t.Fatal(err)
	}
	// Column widths are tabwriter's business: compare words.
	got := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"Waiting for review: 1 (as alice, idle limit 14d)",
		"1 acme/api#7 3d alice Add cache",
		"acme/api#8 changes requested by carol for acme/core, 5h ago bob",
		"acme/api#9 idle 20d bob",
		"acme/web#3 draft bob",
		"1 closed (vidan queue -all lists them)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func TestAge(t *testing.T) {
	for d, want := range map[time.Duration]string{12 * time.Minute: "12m", 5 * time.Hour: "5h", 47 * time.Hour: "47h", 72 * time.Hour: "3d"} {
		if got := age(d); got != want {
			t.Errorf("age(%s) = %s, want %s", d, got, want)
		}
	}
}
