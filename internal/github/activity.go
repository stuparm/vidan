package github

import (
	"context"
	"net/url"
	"sort"
	"time"
)

// Push is a change to a branch, from the repository activity API: the only
// GitHub source with the time a normal push was received.
type Push struct {
	NodeID    string    `json:"node_id"`
	Before    string    `json:"before"`
	After     string    `json:"after"`
	Timestamp time.Time `json:"timestamp"`
	// Type is push, force_push, pr_merge (a pull request was merged into the
	// branch) or branch_creation.
	Type  string   `json:"activity_type"`
	Actor *Account `json:"actor"`
}

// BranchPushes returns the latest 100 changes to branch in repo
// ("owner/name"), newest first. Deletions of the branch are left out.
func (c *Client) BranchPushes(ctx context.Context, repo, branch string) ([]Push, error) {
	var all []Push
	params := url.Values{"ref": {"refs/heads/" + branch}, "per_page": {"100"}, "direction": {"desc"}}
	if err := c.get(ctx, "/repos/"+repo+"/activity", params, &all); err != nil {
		return nil, err
	}
	pushes := all[:0]
	for _, p := range all {
		if p.Type != "branch_deletion" {
			pushes = append(pushes, p)
		}
	}
	sort.SliceStable(pushes, func(i, j int) bool { return pushes[i].Timestamp.After(pushes[j].Timestamp) })
	return pushes, nil
}
