package oneshot

import (
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/github"
)

func TestDecide(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	created := now.Add(-60 * 24 * time.Hour)
	merged := now.Add(-28 * 24 * time.Hour)
	old := now.Add(-40 * 24 * time.Hour)
	closed := now.Add(-time.Hour)
	tests := []struct {
		name        string
		pr          github.PullRequest
		allowMerged bool
		asOf        time.Time
		kind, from  string
		at          time.Time
		old         bool
		wantErr     string
	}{
		{name: "open", pr: github.PullRequest{State: "open"}, kind: KindOpen, from: AtNow, at: now},
		{name: "draft", pr: github.PullRequest{State: "open", Draft: true}, kind: KindDraft, from: AtNow, at: now},
		{name: "merged refused", pr: github.PullRequest{Number: 7, State: "closed", Merged: true, MergedAt: &merged}, wantErr: "review it with --merged"},
		{name: "merged", pr: github.PullRequest{State: "closed", Merged: true, MergedAt: &merged}, allowMerged: true, kind: KindMerged, from: AtMergedAt, at: merged},
		{name: "merged long ago", pr: github.PullRequest{State: "closed", Merged: true, MergedAt: &old}, allowMerged: true, kind: KindMerged, from: AtMergedAt, at: old, old: true},
		{name: "closed", pr: github.PullRequest{Number: 7, State: "closed", ClosedAt: &closed}, allowMerged: true, wantErr: "closed without merge 2026-11-16 11:00 UTC"},
		{name: "as of", pr: github.PullRequest{State: "open", CreatedAt: created}, asOf: old, kind: KindOpen, from: AtAsOf, at: old, old: true},
		{name: "as of future", pr: github.PullRequest{State: "open"}, asOf: now.Add(time.Hour), wantErr: "in the future"},
		{name: "as of before open", pr: github.PullRequest{State: "open", CreatedAt: created}, asOf: created.Add(-time.Hour), wantErr: "before the pull request was opened"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decide(tt.pr, tt.allowMerged, now, tt.asOf)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Decide() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got.Kind != tt.kind || got.AtFrom != tt.from || !got.At.Equal(tt.at) || got.Old != tt.old {
				t.Errorf("Decide() = %+v, %v; want kind %s from %s at %s old %v", got, err, tt.kind, tt.from, tt.at, tt.old)
			}
		})
	}
}

func TestFindRepo(t *testing.T) {
	cfg := config.Config{GitHub: config.GitHub{Repos: map[string]config.Repo{
		"Acme/API": {Review: &config.RepoReview{Skills: []string{"x"}}, LocalDir: "/src/api"},
		"acme/web": {},
	}}}
	if name, r, err := FindRepo(cfg, "acme/api"); err != nil || name != "Acme/API" || r.LocalDir != "/src/api" {
		t.Errorf("FindRepo(acme/api) = %q, %+v, %v", name, r, err)
	}
	if _, _, err := FindRepo(cfg, "acme/web"); err == nil || !strings.Contains(err.Error(), "no review section") || !strings.Contains(err.Error(), "local_dir is required") {
		t.Errorf("FindRepo(acme/web) = %v", err)
	}
	if _, _, err := FindRepo(cfg, "other/repo"); err == nil || !strings.Contains(err.Error(), "not in github.repos") {
		t.Errorf("FindRepo(other/repo) = %v", err)
	}
}
