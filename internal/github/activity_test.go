package github

import (
	"context"
	"net/http"
	"testing"
)

func TestBranchPushes(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/alice/api/activity" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if q := r.URL.Query(); q.Get("ref") != "refs/heads/feature/cache" || q.Get("per_page") != "100" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		// Out of order on purpose, with a deletion to drop.
		w.Write([]byte(`[
			{"node_id": "PSH_1", "before": "0000", "after": "h1", "timestamp": "2026-11-07T09:00:00Z", "activity_type": "branch_creation", "actor": {"login": "alice"}},
			{"node_id": "PSH_3", "before": "h2", "after": "0000", "timestamp": "2026-11-07T11:00:00Z", "activity_type": "branch_deletion", "actor": {"login": "alice"}},
			{"node_id": "PSH_2", "before": "h1", "after": "h2", "timestamp": "2026-11-07T10:00:00Z", "activity_type": "force_push", "actor": {"login": "alice"}}
		]`))
	})
	pushes, err := c.BranchPushes(context.Background(), "alice/api", "feature/cache")
	if err != nil {
		t.Fatal(err)
	}
	if len(pushes) != 2 || pushes[0].NodeID != "PSH_2" || pushes[1].NodeID != "PSH_1" {
		t.Fatalf("pushes = %+v, want PSH_2 then PSH_1, the deletion dropped", pushes)
	}
	if p := pushes[0]; p.Before != "h1" || p.After != "h2" || p.Type != "force_push" || p.Actor.Login != "alice" {
		t.Errorf("push = %+v", p)
	}
}
