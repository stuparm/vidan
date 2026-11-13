package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// graphQLServer answers /graphql with body and records the request.
func graphQLServer(t *testing.T, status int, body string, got *map[string]any) *Client {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			t.Errorf("%s %s, want POST /graphql", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("request body: %v", err)
		}
		if got != nil {
			*got = req.Variables
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	})
}

func TestTimelines(t *testing.T) {
	var vars map[string]any
	c := graphQLServer(t, http.StatusOK, `{"data": {
		"rateLimit": {"cost": 1, "remaining": 4990, "resetAt": "2026-11-07T13:00:00Z"},
		"pr0": {"state": "OPEN", "createdAt": "2026-11-07T08:00:00Z",
			"headRefOid": "h2", "headRefName": "feature/cache", "headRepository": {"nameWithOwner": "alice/api"},
			"mergeable": "MERGEABLE", "potentialMergeCommit": {"oid": "m2"},
			"commits": {"nodes": [{"commit": {"oid": "h2", "statusCheckRollup": {"state": "PENDING", "contexts": {
				"checkRunCountsByState": [{"state": "IN_PROGRESS", "count": 2}, {"state": "SUCCESS", "count": 3}, {"state": "FAILURE", "count": 0}],
				"statusContextCountsByState": [{"state": "PENDING", "count": 0}]}}}}]},
			"timelineItems": {"pageInfo": {"hasNextPage": true}, "nodes": [
				{"__typename": "ReviewRequestedEvent", "id": "RRE_1", "createdAt": "2026-11-07T10:00:00Z",
				 "actor": {"login": "alice"}, "requestedReviewer": {"__typename": "Team", "slug": "core", "organization": {"login": "acme"}}},
				{"__typename": "ReviewDismissedEvent", "id": "RDE_1", "createdAt": "2026-11-07T11:00:00Z",
				 "actor": null, "previousReviewState": "APPROVED", "review": {"databaseId": 42, "author": {"login": "bob"}}}
			]},
			"reviews": {"nodes": [
				{"id": "PRR_1", "databaseId": 42, "state": "DISMISSED", "submittedAt": "2026-11-07T10:30:00Z",
				 "author": {"login": "bob"}, "commit": {"oid": "abc"}}
			]},
			"latestOpinionatedReviews": {"nodes": [
				{"id": "PRR_1", "databaseId": 42, "state": "DISMISSED", "submittedAt": "2026-11-07T10:30:00Z",
				 "author": {"login": "bob"}, "commit": {"oid": "abc"}},
				{"id": "PRR_0", "databaseId": 41, "state": "APPROVED", "submittedAt": "2026-11-01T10:00:00Z",
				 "author": {"login": "carol"}, "commit": {"oid": "old"}}
			]}},
		"pr1": null
	}, "errors": [{"type": "NOT_FOUND", "path": ["pr1"], "message": "Could not resolve to a node"}]}`, &vars)

	since := time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)
	tls, limit, err := c.Timelines(context.Background(), []TimelineRequest{
		{NodeID: "PR_a", Since: since},
		{NodeID: "PR_gone"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if vars["id0"] != "PR_a" || vars["since0"] != "2026-11-07T09:00:00Z" || vars["id1"] != "PR_gone" {
		t.Errorf("variables = %v", vars)
	}
	if v, ok := vars["since1"]; !ok || v != nil {
		t.Errorf("since1 = %v (set %v), want null to read the whole timeline", v, ok)
	}
	if limit.Cost != 1 || limit.Remaining != 4990 {
		t.Errorf("rate limit = %+v", limit)
	}
	if len(tls) != 2 {
		t.Fatalf("got %d timelines, want 2", len(tls))
	}

	a := tls[0]
	if !a.Found || a.State != "OPEN" || !a.HasMore || len(a.Items) != 2 || len(a.Reviews) != 2 {
		t.Fatalf("timeline 0 = %+v", a)
	}
	req := a.Items[0]
	if req.Typename != ItemReviewRequested || req.RequestedReviewer.Typename != "Team" ||
		req.RequestedReviewer.Slug != "core" || req.RequestedReviewer.Organization.Login != "acme" {
		t.Errorf("review request = %+v", req)
	}
	dismissal := a.Items[1]
	if dismissal.Actor != nil || dismissal.PreviousReviewState != "APPROVED" || dismissal.Review.DatabaseID != 42 {
		t.Errorf("dismissal = %+v", dismissal)
	}
	if r := a.Reviews[0]; r.ID != "PRR_1" || r.Commit.OID != "abc" || !r.SubmittedAt.Equal(time.Date(2026, 11, 7, 10, 30, 0, 0, time.UTC)) {
		t.Errorf("review = %+v", r)
	}
	// The latest opinionated reviews add carol's older approval, and bob's
	// review, read twice, once.
	if r := a.Reviews[1]; r.ID != "PRR_0" || r.State != "APPROVED" || r.Author.Login != "carol" {
		t.Errorf("older approval = %+v", r)
	}

	if a.HeadSHA != "h2" || a.HeadRef != "feature/cache" || a.HeadRepo != "alice/api" ||
		a.Mergeable != "MERGEABLE" || a.MergeCommitSHA != "m2" || !a.CreatedAt.Equal(time.Date(2026, 11, 7, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("snapshot = %+v", a)
	}
	if a.CI == nil || a.CI.CommitSHA != "h2" || a.CI.State != "PENDING" ||
		fmt.Sprint(a.CI.CheckRuns) != "map[IN_PROGRESS:2 SUCCESS:3]" || a.CI.StatusContexts != nil {
		t.Errorf("CI = %+v, want counts without zeros", a.CI)
	}

	if tls[1].Found || tls[1].NodeID != "PR_gone" {
		t.Errorf("timeline 1 = %+v, want not found", tls[1])
	}
}

func TestTimelinesErrors(t *testing.T) {
	t.Run("rate limited", func(t *testing.T) {
		c := graphQLServer(t, http.StatusOK, `{"data": null, "errors": [{"type": "RATE_LIMITED", "message": "API rate limit exceeded"}]}`, nil)
		_, _, err := c.Timelines(context.Background(), []TimelineRequest{{NodeID: "PR_a"}})
		if wait, limited := RateLimitWait(err); !limited || wait != time.Minute {
			t.Errorf("err = %v, want a rate limit of a minute", err)
		}
	})
	t.Run("other error", func(t *testing.T) {
		c := graphQLServer(t, http.StatusOK, `{"data": null, "errors": [{"type": "INTERNAL", "message": "boom"}]}`, nil)
		_, _, err := c.Timelines(context.Background(), []TimelineRequest{{NodeID: "PR_a"}})
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("err = %v, want it to fail the call", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		c := graphQLServer(t, http.StatusBadGateway, `{"message": "Server Error"}`, nil)
		_, _, err := c.Timelines(context.Background(), []TimelineRequest{{NodeID: "PR_a"}})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway {
			t.Errorf("err = %v, want APIError 502", err)
		}
	})
	t.Run("too many", func(t *testing.T) {
		c := graphQLServer(t, http.StatusOK, `{}`, nil)
		if _, _, err := c.Timelines(context.Background(), make([]TimelineRequest, MaxTimelinesPerQuery+1)); err == nil {
			t.Error("accepted more than MaxTimelinesPerQuery")
		}
	})
}

func TestTimelineQueryShape(t *testing.T) {
	q := timelineQuery(3)
	for _, want := range []string{"$id2: ID!", "$since2: DateTime", "pr2: node(id: $id2)", "since: $since2", "fragment item on PullRequestTimelineItems"} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	for _, itemType := range []string{
		"REVIEW_REQUESTED_EVENT", "REVIEW_REQUEST_REMOVED_EVENT", "REVIEW_DISMISSED_EVENT",
		"READY_FOR_REVIEW_EVENT", "CONVERT_TO_DRAFT_EVENT", "MERGED_EVENT", "CLOSED_EVENT", "REOPENED_EVENT",
		"BASE_REF_CHANGED_EVENT", "AUTOMATIC_BASE_CHANGE_SUCCEEDED_EVENT", "BASE_REF_FORCE_PUSHED_EVENT",
	} {
		if !strings.Contains(q, itemType+",") && !strings.Contains(q, itemType+"]") {
			t.Errorf("the query does not read %s", itemType)
		}
	}
	for _, typename := range []string{
		ItemReviewRequested, ItemReviewRequestRemoved, ItemReviewDismissed, ItemReadyForReview, ItemConvertToDraft,
		ItemMerged, ItemClosed, ItemReopened, ItemBaseRefChanged, ItemAutomaticBaseChangeSucceeded, ItemBaseRefForcePushed,
	} {
		if !strings.Contains(q, "... on "+typename+" {") {
			t.Errorf("the item fragment has no fields for %s", typename)
		}
	}
	if !strings.Contains(q, "reviews(last: 50, states: [APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED])") {
		t.Error("submitted reviews are not read as the latest 50, pending ones excluded")
	}
	if !strings.Contains(q, "latestOpinionatedReviews(first: 100) { nodes { ...review } }") {
		t.Error("each reviewer's latest approval or change request is not read")
	}
	if strings.Contains(q, "onBehalfOf") {
		t.Error("the tracking query reads the teams of reviews, which cost a dozen times more there")
	}
	if strings.Contains(q, "HEAD_REF_FORCE_PUSHED_EVENT") || strings.Contains(q, "PULL_REQUEST_COMMIT") {
		t.Error("the query reads head changes, which come from the activity API")
	}
}

func TestReviewTeams(t *testing.T) {
	var vars map[string]any
	c := graphQLServer(t, http.StatusOK, `{"data": {
		"rateLimit": {"cost": 1, "remaining": 4980, "resetAt": "2026-11-07T13:00:00Z"},
		"r0": {"onBehalfOf": {"nodes": [{"slug": "core", "organization": {"login": "acme"}}, null, {"slug": "infra", "organization": {"login": "acme"}}]}},
		"r1": {"onBehalfOf": {"nodes": []}},
		"r2": null,
		"r3": {}
	}, "errors": [{"type": "NOT_FOUND", "path": ["r2"], "message": "Could not resolve to a node"}]}`, &vars)

	teams, limit, err := c.ReviewTeams(context.Background(), []string{"PRR_a", "PRR_b", "PRR_gone", "PR_other"})
	if err != nil {
		t.Fatal(err)
	}
	if vars["id0"] != "PRR_a" || vars["id3"] != "PR_other" {
		t.Errorf("variables = %v", vars)
	}
	if limit.Cost != 1 || limit.Remaining != 4980 {
		t.Errorf("rate limit = %+v", limit)
	}
	if got := fmt.Sprint(teams["PRR_a"]); got != "[acme/core acme/infra]" {
		t.Errorf("PRR_a teams = %s, want the visible teams as org/slug", got)
	}
	if got, ok := teams["PRR_b"]; !ok || got == nil || len(got) != 0 {
		t.Errorf("PRR_b teams = %#v (present %v), want an empty, non-nil list", got, ok)
	}
	for _, id := range []string{"PRR_gone", "PR_other"} {
		if got, ok := teams[id]; ok {
			t.Errorf("%s = %v; a review GitHub does not resolve must be absent, not taken for one without teams", id, got)
		}
	}

	if got, _, err := c.ReviewTeams(context.Background(), nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("no ids = %v, %v; want an empty map and no request", got, err)
	}
	if _, _, err := c.ReviewTeams(context.Background(), make([]string, MaxReviewTeamsPerQuery+1)); err == nil {
		t.Error("accepted more than MaxReviewTeamsPerQuery")
	}
}

func TestReviewTeamsQueryShape(t *testing.T) {
	q := reviewTeamsQuery(2)
	for _, want := range []string{"$id1: ID!", "r1: node(id: $id1)", "... on PullRequestReview", "onBehalfOf(first: 25) { nodes { slug organization { login } } }"} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %q", want)
		}
	}
}

func TestViewer(t *testing.T) {
	c := graphQLServer(t, http.StatusOK, `{"data": {"viewer": {"login": "alice", "id": "U_1"}}}`, nil)
	v, err := c.Viewer(context.Background())
	if err != nil || v.Login != "alice" || v.NodeID != "U_1" {
		t.Errorf("Viewer() = %+v, %v", v, err)
	}
	c = graphQLServer(t, http.StatusOK, `{"data": {"viewer": null}}`, nil)
	if _, err := c.Viewer(context.Background()); err == nil {
		t.Error("an answer without a viewer is accepted")
	}
}
