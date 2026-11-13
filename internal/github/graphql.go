package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// MaxTimelinesPerQuery is how many pull requests one Timelines call can read.
// GitHub priced 100 per query at a few points but timed out on them (HTTP 502
// and 504); 25 completed in seconds.
const MaxTimelinesPerQuery = 25

// Timeline item type names, as GitHub's GraphQL __typename reports them.
const (
	ItemReviewRequested              = "ReviewRequestedEvent"
	ItemReviewRequestRemoved         = "ReviewRequestRemovedEvent"
	ItemReviewDismissed              = "ReviewDismissedEvent"
	ItemReadyForReview               = "ReadyForReviewEvent"
	ItemConvertToDraft               = "ConvertToDraftEvent"
	ItemMerged                       = "MergedEvent"
	ItemClosed                       = "ClosedEvent"
	ItemReopened                     = "ReopenedEvent"
	ItemBaseRefChanged               = "BaseRefChangedEvent"
	ItemAutomaticBaseChangeSucceeded = "AutomaticBaseChangeSucceededEvent"
	ItemBaseRefForcePushed           = "BaseRefForcePushedEvent"
)

// TimelineRequest asks for a pull request's timeline from a moment on.
type TimelineRequest struct {
	NodeID string
	Since  time.Time // zero means from the beginning
}

// Timeline is what tracking reads about one pull request.
type Timeline struct {
	NodeID    string
	Found     bool   // false when GitHub no longer resolves the pull request
	State     string // OPEN, CLOSED or MERGED
	CreatedAt time.Time

	HeadSHA  string
	HeadRef  string // the head branch's name
	HeadRepo string // "owner/name" of the head branch; empty when a fork was deleted
	// Mergeable is MERGEABLE, CONFLICTING, or UNKNOWN while GitHub computes
	// it. MergeCommitSHA is GitHub's test merge of the head into the base.
	Mergeable      string
	MergeCommitSHA string
	CI             *CIStatus // nil when the pull request has no commits

	Items   []TimelineItem
	HasMore bool // more items follow the last of Items
	// Reviews are the latest 50 submitted reviews, plus each reviewer's latest
	// approval or change request when it is older than those (on a busy pull
	// request, an approval can fall out of the latest 50). They are read apart
	// from the timeline: a review's createdAt is when its author started it,
	// while it was still pending and invisible, so a since filter can skip it.
	Reviews []Review
}

// TimelineItem is one event in a pull request's timeline, oldest first. Which
// fields are set depends on Typename.
type TimelineItem struct {
	Typename  string    `json:"__typename"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Actor     *Account  `json:"actor"` // nil for a deleted account

	RequestedReviewer   *RequestedReviewer `json:"requestedReviewer"`   // review requested or removed
	Review              *DismissedReview   `json:"review"`              // review dismissed
	PreviousReviewState string             `json:"previousReviewState"` // review dismissed
	Commit              *Commit            `json:"commit"`              // merged: the merge commit
	StateReason         string             `json:"stateReason"`         // closed
	PreviousRefName     string             `json:"previousRefName"`     // base changed
	CurrentRefName      string             `json:"currentRefName"`      // base changed
	OldBase             string             `json:"oldBase"`             // base changed automatically
	NewBase             string             `json:"newBase"`             // base changed automatically
	BeforeCommit        *Commit            `json:"beforeCommit"`        // base force-pushed
	AfterCommit         *Commit            `json:"afterCommit"`         // base force-pushed
	Ref                 *GitRef            `json:"ref"`                 // base force-pushed
}

// Account is a user, bot or organization.
type Account struct {
	Login string `json:"login"`
}

// RequestedReviewer is who a review was requested from. GitHub returns nil
// for a team in an organization the token cannot see.
type RequestedReviewer struct {
	Typename     string   `json:"__typename"` // User, Team, Bot or Mannequin
	Login        string   `json:"login"`      // User, Bot, Mannequin
	Slug         string   `json:"slug"`       // Team
	Organization *Account `json:"organization"`
}

// TeamName is a team's name as vidan writes it everywhere: "org/slug". An
// organization GitHub does not return leaves the org part empty.
func TeamName(org *Account, slug string) string {
	name := ""
	if org != nil {
		name = org.Login
	}
	return name + "/" + slug
}

// DismissedReview is the review a dismissal refers to.
type DismissedReview struct {
	DatabaseID int64    `json:"databaseId"`
	Author     *Account `json:"author"`
}

// Commit identifies a commit.
type Commit struct {
	OID string `json:"oid"`
}

// GitRef names a branch.
type GitRef struct {
	Name string `json:"name"`
}

// Review is a submitted review.
type Review struct {
	ID          string    `json:"id"`
	DatabaseID  int64     `json:"databaseId"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
	Author      *Account  `json:"author"`
	Commit      *Commit   `json:"commit"`
}

// CIStatus is the combined state of the checks on a commit.
type CIStatus struct {
	CommitSHA string
	State     string // SUCCESS, FAILURE, ERROR, PENDING or EXPECTED; empty when there are no checks
	// Counts by state, zeros left out.
	CheckRuns, StatusContexts map[string]int
}

// RateLimit is GitHub's GraphQL budget after a query.
type RateLimit struct {
	Cost      int       `json:"cost"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"resetAt"`
}

const timelineFragments = `
fragment item on PullRequestTimelineItems {
  __typename
  ... on ReviewRequestedEvent { id createdAt actor { login } requestedReviewer { ...reviewer } }
  ... on ReviewRequestRemovedEvent { id createdAt actor { login } requestedReviewer { ...reviewer } }
  ... on ReviewDismissedEvent { id createdAt actor { login } previousReviewState review { databaseId author { login } } }
  ... on ReadyForReviewEvent { id createdAt actor { login } }
  ... on ConvertToDraftEvent { id createdAt actor { login } }
  ... on MergedEvent { id createdAt actor { login } commit { oid } }
  ... on ClosedEvent { id createdAt actor { login } stateReason }
  ... on ReopenedEvent { id createdAt actor { login } }
  ... on BaseRefChangedEvent { id createdAt actor { login } previousRefName currentRefName }
  ... on AutomaticBaseChangeSucceededEvent { id createdAt actor { login } oldBase newBase }
  ... on BaseRefForcePushedEvent { id createdAt actor { login } beforeCommit { oid } afterCommit { oid } ref { name } }
}
fragment reviewer on RequestedReviewer {
  __typename
  ... on User { login }
  ... on Bot { login }
  ... on Mannequin { login }
  ... on Team { slug organization { login } }
}
fragment review on PullRequestReview { id databaseId state submittedAt author { login } commit { oid } }
fragment snapshot on PullRequest {
  state createdAt headRefOid headRefName headRepository { nameWithOwner } mergeable potentialMergeCommit { oid }
  commits(last: 1) { nodes { commit { oid statusCheckRollup { state contexts(first: 0) {
    checkRunCountsByState { state count } statusContextCountsByState { state count } } } } } }
}
`

// Head changes (pushes and force-pushes) are not read here: they come from
// the repository activity API, which also has the time of normal pushes.
const timelineItemTypes = "REVIEW_REQUESTED_EVENT, REVIEW_REQUEST_REMOVED_EVENT, REVIEW_DISMISSED_EVENT, " +
	"READY_FOR_REVIEW_EVENT, CONVERT_TO_DRAFT_EVENT, MERGED_EVENT, CLOSED_EVENT, REOPENED_EVENT, " +
	"BASE_REF_CHANGED_EVENT, AUTOMATIC_BASE_CHANGE_SUCCEEDED_EVENT, BASE_REF_FORCE_PUSHED_EVENT"

// timelineQuery reads n pull requests, aliased pr0..pr<n-1>, each with its
// own node id and since variables.
func timelineQuery(n int) string {
	var b strings.Builder
	b.WriteString("query(")
	for i := range n {
		fmt.Fprintf(&b, "$id%d: ID!, $since%d: DateTime, ", i, i)
	}
	b.WriteString(") {\n  rateLimit { cost remaining resetAt }\n")
	for i := range n {
		fmt.Fprintf(&b, "  pr%[1]d: node(id: $id%[1]d) { ... on PullRequest { ...snapshot "+
			"timelineItems(since: $since%[1]d, first: 100, itemTypes: [%[2]s]) { pageInfo { hasNextPage } nodes { ...item } } "+
			"reviews(last: 50, states: [APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED]) { nodes { ...review } } "+
			"latestOpinionatedReviews(first: 100) { nodes { ...review } } } }\n",
			i, timelineItemTypes)
	}
	b.WriteString("}\n")
	b.WriteString(timelineFragments)
	return b.String()
}

// Timelines reads the timelines of up to MaxTimelinesPerQuery pull requests in
// one GraphQL query, and returns them in the order of reqs. A pull request
// GitHub no longer resolves comes back with Found false; it does not fail the
// others.
func (c *Client) Timelines(ctx context.Context, reqs []TimelineRequest) ([]Timeline, RateLimit, error) {
	if len(reqs) == 0 {
		return nil, RateLimit{}, nil
	}
	if len(reqs) > MaxTimelinesPerQuery {
		return nil, RateLimit{}, fmt.Errorf("github: %d timelines requested, at most %d per query", len(reqs), MaxTimelinesPerQuery)
	}

	vars := make(map[string]any, 2*len(reqs))
	for i, r := range reqs {
		vars[fmt.Sprintf("id%d", i)] = r.NodeID
		var since any // null reads the whole timeline
		if !r.Since.IsZero() {
			since = r.Since.UTC().Format(time.RFC3339)
		}
		vars[fmt.Sprintf("since%d", i)] = since
	}
	data, err := c.graphQL(ctx, timelineQuery(len(reqs)), vars)
	if err != nil {
		return nil, RateLimit{}, err
	}

	var limit RateLimit
	if raw := data.fields["rateLimit"]; raw != nil {
		if err := json.Unmarshal(raw, &limit); err != nil {
			return nil, RateLimit{}, fmt.Errorf("github: graphql: decode rateLimit: %w", err)
		}
	}
	timelines := make([]Timeline, len(reqs))
	for i, r := range reqs {
		alias := fmt.Sprintf("pr%d", i)
		tl := Timeline{NodeID: r.NodeID}
		raw := data.fields[alias]
		if data.notFound[alias] || raw == nil || string(raw) == "null" {
			timelines[i] = tl
			continue
		}
		var pr struct {
			State          string    `json:"state"`
			CreatedAt      time.Time `json:"createdAt"`
			HeadRefOid     string    `json:"headRefOid"`
			HeadRefName    string    `json:"headRefName"`
			HeadRepository *struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"headRepository"`
			Mergeable            string  `json:"mergeable"`
			PotentialMergeCommit *Commit `json:"potentialMergeCommit"`
			Commits              struct {
				Nodes []struct {
					Commit struct {
						OID               string `json:"oid"`
						StatusCheckRollup *struct {
							State    string `json:"state"`
							Contexts struct {
								CheckRunCountsByState      []stateCount `json:"checkRunCountsByState"`
								StatusContextCountsByState []stateCount `json:"statusContextCountsByState"`
							} `json:"contexts"`
						} `json:"statusCheckRollup"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
			TimelineItems struct {
				PageInfo struct {
					HasNextPage bool `json:"hasNextPage"`
				} `json:"pageInfo"`
				Nodes []TimelineItem `json:"nodes"`
			} `json:"timelineItems"`
			Reviews struct {
				Nodes []Review `json:"nodes"`
			} `json:"reviews"`
			LatestOpinionatedReviews struct {
				Nodes []Review `json:"nodes"`
			} `json:"latestOpinionatedReviews"`
		}
		if err := json.Unmarshal(raw, &pr); err != nil {
			return nil, RateLimit{}, fmt.Errorf("github: graphql: decode %s: %w", alias, err)
		}
		tl.Found = pr.State != "" // a node of another type decodes to no state
		tl.State = pr.State
		tl.CreatedAt = pr.CreatedAt
		tl.HeadSHA, tl.HeadRef = pr.HeadRefOid, pr.HeadRefName
		if pr.HeadRepository != nil {
			tl.HeadRepo = pr.HeadRepository.NameWithOwner
		}
		tl.Mergeable = pr.Mergeable
		if pr.PotentialMergeCommit != nil {
			tl.MergeCommitSHA = pr.PotentialMergeCommit.OID
		}
		if n := len(pr.Commits.Nodes); n > 0 {
			c := pr.Commits.Nodes[n-1].Commit
			tl.CI = &CIStatus{CommitSHA: c.OID}
			if r := c.StatusCheckRollup; r != nil {
				tl.CI.State = r.State
				tl.CI.CheckRuns = nonZero(r.Contexts.CheckRunCountsByState)
				tl.CI.StatusContexts = nonZero(r.Contexts.StatusContextCountsByState)
			}
		}
		tl.Items = pr.TimelineItems.Nodes
		tl.HasMore = pr.TimelineItems.PageInfo.HasNextPage
		tl.Reviews = mergeReviews(pr.Reviews.Nodes, pr.LatestOpinionatedReviews.Nodes)
		timelines[i] = tl
	}
	return timelines, limit, nil
}

// mergeReviews returns latest followed by the reviews of opinionated that it
// does not already hold, by node id.
func mergeReviews(latest, opinionated []Review) []Review {
	seen := make(map[string]bool, len(latest))
	for _, r := range latest {
		seen[r.ID] = true
	}
	for _, r := range opinionated {
		if !seen[r.ID] {
			seen[r.ID] = true
			latest = append(latest, r)
		}
	}
	return latest
}

// Viewer is the account the token belongs to.
type Viewer struct {
	Login  string `json:"login"`
	NodeID string `json:"id"`
}

// Viewer returns the account the token belongs to.
func (c *Client) Viewer(ctx context.Context) (Viewer, error) {
	data, err := c.graphQL(ctx, "query { viewer { login id } }", nil)
	if err != nil {
		return Viewer{}, err
	}
	var v Viewer
	if raw := data.fields["viewer"]; raw != nil {
		if err := json.Unmarshal(raw, &v); err != nil {
			return Viewer{}, fmt.Errorf("github: graphql: decode viewer: %w", err)
		}
	}
	if v.Login == "" {
		return Viewer{}, fmt.Errorf("github: graphql: no viewer in the answer")
	}
	return v, nil
}

// MaxReviewTeamsPerQuery is how many reviews one ReviewTeams call can read.
const MaxReviewTeamsPerQuery = 100

// reviewTeamsQuery reads n reviews, aliased r0..r<n-1>.
func reviewTeamsQuery(n int) string {
	var b strings.Builder
	b.WriteString("query(")
	for i := range n {
		fmt.Fprintf(&b, "$id%d: ID!, ", i)
	}
	b.WriteString(") {\n  rateLimit { cost remaining resetAt }\n")
	for i := range n {
		fmt.Fprintf(&b, "  r%[1]d: node(id: $id%[1]d) { ... on PullRequestReview { onBehalfOf(first: 25) { nodes { slug organization { login } } } } }\n", i)
	}
	b.WriteString("}\n")
	return b.String()
}

// ReviewTeams returns the teams each review was made on behalf of, by review
// node id, as TeamName writes them. It reads up to MaxReviewTeamsPerQuery
// reviews in one query. A review made on behalf of no team maps to an empty,
// non-nil slice; a review GitHub does not resolve is absent from the map, so
// that an absent review is never taken for one without teams.
//
// The teams are read apart from the timeline because they are expensive
// there: inside the latest 50 reviews of 25 pull requests they raised a
// tracking query from 1 point to 12, while 60 reviews read by id cost 1.
func (c *Client) ReviewTeams(ctx context.Context, ids []string) (map[string][]string, RateLimit, error) {
	if len(ids) == 0 {
		return map[string][]string{}, RateLimit{}, nil
	}
	if len(ids) > MaxReviewTeamsPerQuery {
		return nil, RateLimit{}, fmt.Errorf("github: teams of %d reviews requested, at most %d per query", len(ids), MaxReviewTeamsPerQuery)
	}
	vars := make(map[string]any, len(ids))
	for i, id := range ids {
		vars[fmt.Sprintf("id%d", i)] = id
	}
	data, err := c.graphQL(ctx, reviewTeamsQuery(len(ids)), vars)
	if err != nil {
		return nil, RateLimit{}, err
	}
	var limit RateLimit
	if raw := data.fields["rateLimit"]; raw != nil {
		if err := json.Unmarshal(raw, &limit); err != nil {
			return nil, RateLimit{}, fmt.Errorf("github: graphql: decode rateLimit: %w", err)
		}
	}
	teams := make(map[string][]string, len(ids))
	for i, id := range ids {
		alias := fmt.Sprintf("r%d", i)
		raw := data.fields[alias]
		if data.notFound[alias] || raw == nil || string(raw) == "null" {
			continue
		}
		var review struct {
			OnBehalfOf *struct {
				Nodes []*struct {
					Slug         string   `json:"slug"`
					Organization *Account `json:"organization"`
				} `json:"nodes"`
			} `json:"onBehalfOf"`
		}
		if err := json.Unmarshal(raw, &review); err != nil {
			return nil, RateLimit{}, fmt.Errorf("github: graphql: decode %s: %w", alias, err)
		}
		if review.OnBehalfOf == nil { // a node of another type
			continue
		}
		names := []string{}
		for _, t := range review.OnBehalfOf.Nodes {
			if t != nil { // a team the token cannot see
				names = append(names, TeamName(t.Organization, t.Slug))
			}
		}
		teams[id] = names
	}
	return teams, limit, nil
}

type stateCount struct {
	State string `json:"state"`
	Count int    `json:"count"`
}

// nonZero turns GitHub's per-state counts, which list every state, into a map
// of the states that occur.
func nonZero(counts []stateCount) map[string]int {
	var m map[string]int
	for _, c := range counts {
		if c.Count > 0 {
			if m == nil {
				m = make(map[string]int)
			}
			m[c.State] = c.Count
		}
	}
	return m
}

// graphQLData is a GraphQL response's data, by top-level field, and the
// fields GitHub reported as not found.
type graphQLData struct {
	fields   map[string]json.RawMessage
	notFound map[string]bool
}

// graphQL posts a query. GitHub answers most problems with HTTP 200 and an
// errors list: a rate limit becomes a RateLimitError, a field that resolves to
// nothing is reported in notFound, and any other error fails the call.
func (c *Client) graphQL(ctx context.Context, query string, vars map[string]any) (graphQLData, error) {
	reqBody, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return graphQLData{}, fmt.Errorf("github: graphql: %w", err)
	}
	body, err := c.do(ctx, http.MethodPost, "/graphql", nil, reqBody)
	if err != nil {
		return graphQLData{}, err
	}

	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Path    []any  `json:"path"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return graphQLData{}, fmt.Errorf("github: graphql: decode: %w", err)
	}
	data := graphQLData{fields: resp.Data, notFound: make(map[string]bool)}
	for _, e := range resp.Errors {
		switch {
		case e.Type == "RATE_LIMITED":
			return graphQLData{}, fmt.Errorf("github: graphql: %w", &RateLimitError{
				Resource: "graphql",
				Wait:     graphQLRateLimitWait(resp.Data, c.clock.now()),
				Message:  e.Message,
			})
		case e.Type == "NOT_FOUND" && len(e.Path) == 1:
			if field, ok := e.Path[0].(string); ok {
				data.notFound[field] = true
				continue
			}
			fallthrough
		default:
			return graphQLData{}, fmt.Errorf("github: graphql: %s: %s", e.Type, e.Message)
		}
	}
	return data, nil
}

// graphQLRateLimitWait is how long to wait after a GraphQL rate limit: until
// the reset the response reports, or a minute when it reports none.
func graphQLRateLimitWait(data map[string]json.RawMessage, now time.Time) time.Duration {
	var limit RateLimit
	if raw := data["rateLimit"]; raw != nil && json.Unmarshal(raw, &limit) == nil && !limit.ResetAt.IsZero() {
		return max(limit.ResetAt.Sub(now), 0)
	}
	return time.Minute
}
