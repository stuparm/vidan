package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vidan.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	c, err := Load(writeConfig(t, `
github:
  repos:
    acme/web:
      discover:
        - "is:pr is:open user-review-requested:@me"
    acme/api:
      discover:
        - "is:pr is:open user-review-requested:@me"
        - "is:pr is:open team-review-requested:acme/core"
  discover_every: 2m30s
  track_every: 45s
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.GitHub.RepoNames(), ","); got != "acme/api,acme/web" {
		t.Errorf("RepoNames() = %s, want sorted acme/api,acme/web", got)
	}
	api := c.GitHub.Repos["acme/api"].Discover
	if len(api) != 2 || api[1] != "is:pr is:open team-review-requested:acme/core" {
		t.Errorf("acme/api discover = %q", api)
	}
	if c.GitHub.Queries() != 3 {
		t.Errorf("Queries() = %d, want 3", c.GitHub.Queries())
	}
	if c.GitHub.DiscoverEvery != 150*time.Second {
		t.Errorf("discover_every = %s, want 2m30s", c.GitHub.DiscoverEvery)
	}
	if c.GitHub.TrackEvery != 45*time.Second {
		t.Errorf("track_every = %s, want 45s", c.GitHub.TrackEvery)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, "github:\n  repos:\n    acme/api:\n      discover: [\"is:pr review-requested:@me\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.DiscoverEvery != 5*time.Minute || c.GitHub.TrackEvery != time.Minute {
		t.Errorf("defaults = %s / %s, want 5m / 1m", c.GitHub.DiscoverEvery, c.GitHub.TrackEvery)
	}
}

// repos returns a github.repos block with n repositories of one query each.
func repos(n int) string {
	var b strings.Builder
	b.WriteString("github:\n  repos:\n")
	for i := range n {
		fmt.Fprintf(&b, "    acme/r%d:\n      discover: [\"q\"]\n", i)
	}
	return b.String()
}

func TestLoadQueryLimit(t *testing.T) {
	if _, err := Load(writeConfig(t, repos(30))); err != nil {
		t.Errorf("30 queries: %v", err)
	}
	_, err := Load(writeConfig(t, repos(31)))
	if err == nil || !strings.Contains(err.Error(), "github.repos has 31 queries") {
		t.Errorf("31 queries: Load() = %v", err)
	}
}

func TestLoadErrors(t *testing.T) {
	const api = "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n"
	tests := []struct {
		name, content, wantErr string
	}{
		{"unknown key", api + "  discovr_every: 1m\n", "discovr_every"},
		{"unknown key in a repository", "github:\n  repos:\n    acme/api:\n      discovr: [\"q\"]\n", "discovr"},
		{"removed discover list", "github:\n  discover:\n    - \"q\"\n", "line 3: github.discover was removed"},
		{"removed discover, null", "github:\n  discover:\n", "github.discover was removed"},
		{"no repositories", "github:\n  repos: {}\n", "lists no repositories"},
		{"empty file", "", "lists no repositories"},
		{"owner only", "github:\n  repos:\n    acme:\n      discover: [\"q\"]\n", `"acme" is not owner/name`},
		{"wildcard", "github:\n  repos:\n    acme/*:\n      discover: [\"q\"]\n", `"acme/*" is not owner/name`},
		{"too deep", "github:\n  repos:\n    a/b/c:\n      discover: [\"q\"]\n", `"a/b/c" is not owner/name`},
		{"same repository twice", api + "    Acme/API:\n      discover: [\"q\"]\n", `lists "Acme/API" and "acme/api"`},
		{"repository without queries", "github:\n  repos:\n    acme/api:\n", "github.repos[acme/api].discover lists no queries"},
		{"blank query", "github:\n  repos:\n    acme/api:\n      discover: [\"q\", \"  \"]\n", "github.repos[acme/api].discover[1] is empty"},
		{"own repo qualifier", "github:\n  repos:\n    acme/api:\n      discover: [\"is:pr Repo:acme/web\"]\n", "discover[0] has its own repo: qualifier"},
		{"own org exclusion", "github:\n  repos:\n    acme/api:\n      discover: [\"is:pr -org:acme\"]\n", "discover[0] has its own org: qualifier"},
		{"too often", api + "  discover_every: 30s\n", "below 1m0s"},
		{"tracking too often", api + "  track_every: 10s\n", "track_every 10s is below 30s"},
		{"not a duration", api + "  discover_every: often\n", "often"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.content))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("Load of a missing file succeeded")
	}
}

func TestLoadRemovedDiscoverAlone(t *testing.T) {
	// The old key says where its queries go; it does not also complain that
	// no repositories are listed.
	_, err := Load(writeConfig(t, "github:\n  discover: [\"q\"]\n"))
	if err == nil || strings.Contains(err.Error(), "lists no repositories") {
		t.Errorf("Load() = %v, want only the removed-key error", err)
	}
}

func TestPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VIDAN_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if got, _ := Path(); got != filepath.Join(home, ".config", "vidan", "vidan.yaml") {
		t.Errorf("default Path() = %s", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got, _ := Path(); got != "/xdg/vidan/vidan.yaml" {
		t.Errorf("XDG Path() = %s", got)
	}
	t.Setenv("VIDAN_CONFIG", "/etc/vidan.yaml")
	if got, _ := Path(); got != "/etc/vidan.yaml" {
		t.Errorf("VIDAN_CONFIG Path() = %s", got)
	}
}

func TestJournalPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VIDAN_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	got, err := JournalPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".local", "state", "vidan", "vidan.db"); got != want {
		t.Errorf("default JournalPath() = %s, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Dir(got)); err != nil {
		t.Errorf("state directory was not created: %v", err)
	}

	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)
	if got, _ := JournalPath(); got != filepath.Join(xdg, "vidan", "vidan.db") {
		t.Errorf("XDG JournalPath() = %s", got)
	}
	state := t.TempDir()
	t.Setenv("VIDAN_STATE_DIR", state)
	if got, _ := JournalPath(); got != filepath.Join(state, "vidan.db") {
		t.Errorf("VIDAN_STATE_DIR JournalPath() = %s", got)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	if _, err := Load(filepath.Join("..", "..", "examples", "vidan.yaml")); err != nil {
		t.Fatalf("examples/vidan.yaml: %v", err)
	}
}

func TestLoadReview(t *testing.T) {
	c, err := Load(writeConfig(t, `
github:
  repos:
    acme/api:
      discover: ["q"]
      review:
        until_reviewed_by: ["@me", acme/core, bob, carol_ab12]
        skills: [review-general, api-product]
    acme/web:
      discover: ["q"]
review:
  window: 10d
  own_prs: true
  skills_dir: skills
  review_count: 3
  review_interval: 12h
`))
	if err != nil {
		t.Fatal(err)
	}
	api := c.GitHub.Repos["acme/api"].Review
	if api == nil || strings.Join(api.UntilReviewedBy, ",") != "@me,acme/core,bob,carol_ab12" || strings.Join(api.Skills, ",") != "review-general,api-product" {
		t.Errorf("acme/api review = %+v", api)
	}
	if c.GitHub.Repos["acme/web"].Review != nil {
		t.Error("acme/web has review rules it did not write")
	}
	if !c.GitHub.Reviewed() || time.Duration(c.Review.Window) != 240*time.Hour || !c.Review.OwnPRs {
		t.Errorf("review = %+v, reviewed %v", c.Review, c.GitHub.Reviewed())
	}

	c, err = Load(writeConfig(t, "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.Reviewed() || c.Review.Window.String() != "14d" || c.Review.OwnPRs {
		t.Errorf("defaults = %+v (window %s), reviewed %v; want no review, 14d, own_prs off", c.Review, c.Review.Window, c.GitHub.Reviewed())
	}
}

func TestSpan(t *testing.T) {
	for in, want := range map[string]time.Duration{"14d": 14 * 24 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute} {
		path := writeConfig(t, "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n  window: "+in+"\n")
		c, err := Load(path)
		if err != nil || time.Duration(c.Review.Window) != want {
			t.Errorf("window %s = %s, %v; want %s", in, time.Duration(c.Review.Window), err, want)
		}
	}
	for _, bad := range []string{"1d12h", "12h1d", "d", "two weeks", "0d", "-1d"} {
		path := writeConfig(t, "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n  window: "+bad+"\n")
		if _, err := Load(path); err == nil {
			t.Errorf("window %q accepted", bad)
		}
	}
	if s := Span(36 * time.Hour).String(); s != "36h0m0s" {
		t.Errorf("Span(36h) = %s", s)
	}
}

func TestLoadReviewErrors(t *testing.T) {
	repo := func(entries string) string {
		return "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        skills: [s]\n        until_reviewed_by: " + entries + "\n"
	}
	tests := []struct{ name, content, wantErr string }{
		{"no one", repo("[]"), "until_reviewed_by lists no one"},
		{"missing list", "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        skills: [s]\n", "until_reviewed_by lists no one"},
		{"at-login", repo(`["@alice"]`), `"@alice": write a login without @ (alice), or @me`},
		{"other org's team", repo(`[other/core]`), `team "other/core" is not of acme`},
		{"twice", repo(`[bob, Bob]`), `"Bob" is listed twice`},
		{"not a name", repo(`["a b"]`), `"a b" is neither @me, a login, nor a team`},
		{"unknown key", "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        until: [bob]\n", "until"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.content))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadSkipAuthors(t *testing.T) {
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n  skip_authors: "
	// A login with [bot] needs quotes inside [...], not in a block list.
	for _, list := range []string{
		`["dependabot[bot]", build-bot, carol_ab12]`,
		"\n    - dependabot[bot]\n    - build-bot\n    - carol_ab12",
	} {
		c, err := Load(writeConfig(t, base+list+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", list, err)
		}
		if got := strings.Join(c.Review.SkipAuthors, ","); got != "dependabot[bot],build-bot,carol_ab12" {
			t.Errorf("%s: skip_authors = %s", list, got)
		}
	}
	for list, wantErr := range map[string]string{
		`["@me"]`:         "use review.own_prs",
		`["@alice"]`:      `write the login without @ (alice)`,
		`[bob, Bob]`:      `"Bob" is listed twice`,
		`["a b"]`:         `"a b" is not a login`,
		`["acme/core"]`:   `"acme/core" is not a login`,
		`["x[bot]extra"]`: `is not a login`,
	} {
		_, err := Load(writeConfig(t, base+list+"\n"))
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("skip_authors %s: Load() = %v, want error containing %q", list, err, wantErr)
		}
	}
}

func TestLoadCommentHeader(t *testing.T) {
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n"
	c, err := Load(writeConfig(t, base+"  window: 14d\n"))
	if err != nil || c.Review.CommentHeader != "automated review of {head}" {
		t.Errorf("default comment_header: %v, %q", err, c.Review.CommentHeader)
	}
	if c, err := Load(writeConfig(t, base+"  comment_header: automated review of {head}\n")); err != nil || c.Review.CommentHeader != "automated review of {head}" {
		t.Errorf("custom comment_header: %v, %q", err, c.Review.CommentHeader)
	}
	for _, bad := range []string{`"see https://x"`, `"ping @team"`, `"[x](y)"`, `"www.x"`, `"{time}"`} {
		if _, err := Load(writeConfig(t, base+"  comment_header: "+bad+"\n")); err == nil || !strings.Contains(err.Error(), "review.comment_header") {
			t.Errorf("comment_header %s: Load() = %v, want an error", bad, err)
		}
	}
}

func TestLoadMinSeverity(t *testing.T) {
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n"
	c, err := Load(writeConfig(t, base+"  window: 14d\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Review.MinSeverity != "P3" {
		t.Errorf("default min_severity = %q, want P3", c.Review.MinSeverity)
	}
	if c, err := Load(writeConfig(t, base+"  min_severity: P2\n")); err != nil || c.Review.MinSeverity != "P2" {
		t.Errorf("min_severity P2: %v, %q", err, c.Review.MinSeverity)
	}
	for _, v := range []string{"P4", "p2", "high"} {
		if _, err := Load(writeConfig(t, base+"  min_severity: "+v+"\n")); err == nil || !strings.Contains(err.Error(), "review.min_severity") {
			t.Errorf("min_severity %s: Load() = %v, want an error", v, err)
		}
	}
}

func TestLoadAuthors(t *testing.T) {
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n"
	c, err := Load(writeConfig(t, base+"  own_prs: true\n  authors: [\"@me\", alice]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Review.Authors, ","); got != "@me,alice" {
		t.Errorf("authors = %s", got)
	}
	for body, wantErr := range map[string]string{
		`  authors: ["@me"]`:                          "@me needs review.own_prs: true",
		`  authors: ["@bob"]`:                         `write the login without @ (bob)`,
		`  authors: [bob, Bob]`:                       `"Bob" is listed twice`,
		`  authors: ["acme/core"]`:                    `"acme/core" is not a login`,
		"  skip_authors: [carol]\n  authors: [carol]": `"carol" is in review.skip_authors too`,
	} {
		_, err := Load(writeConfig(t, base+body+"\n"))
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: Load() = %v, want error containing %q", body, err, wantErr)
		}
	}
}

func TestLoadBudget(t *testing.T) {
	reviewed := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [s]\nreview:\n  skills_dir: skills\n"
	tracked := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n"

	for budget, want := range map[string]string{
		"  review_count: -1\n":                          "-1/0s",
		"  review_count: 0\n":                           "0/0s",
		"  review_count: 0\n  review_interval: 2h\n":    "0/2h0m0s",
		"  review_count: 5\n  review_interval: 1d\n":    "5/24h0m0s",
		"  review_count: 1\n  review_interval: 4h48m\n": "1/4h48m0s",
	} {
		c, err := Load(writeConfig(t, reviewed+budget))
		if err != nil {
			t.Errorf("%q: %v", budget, err)
			continue
		}
		if got := fmt.Sprintf("%d/%s", *c.Review.ReviewCount, time.Duration(c.Review.ReviewInterval)); got != want {
			t.Errorf("%q: budget %s, want %s", budget, got, want)
		}
		if time.Duration(c.Review.Quiet) != 30*time.Minute {
			t.Errorf("%q: quiet %s, want the 30m default", budget, time.Duration(c.Review.Quiet))
		}
	}
	if c, err := Load(writeConfig(t, tracked)); err != nil || c.Review.ReviewCount != nil {
		t.Errorf("a config that only tracks: %v, review_count %v; want it to load without a budget", err, c.Review.ReviewCount)
	}

	for budget, wantErr := range map[string]string{
		"":                        "review.review_count is required",
		"  review_interval: 2h\n": "review.review_count is required",
		"  review_count: -2\n":    "review.review_count -2",
		"  review_count: 5\n":     "review.review_interval is required with review_count 5",
		"  review_count: 5\n  review_interval: 59m\n":             "review.review_interval 59m0s is below 1h0m0s",
		"  review_count: -1\n  review_interval: 30m\n":            "below 1h0m0s",
		"  review_count: 5\n  review_interval: 0s\n":              "not positive",
		"  review_count: 5\n  review_interval: 2h\n  quiet: 0m\n": "not positive",
	} {
		_, err := Load(writeConfig(t, reviewed+budget))
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%q: Load() = %v, want error containing %q", budget, err, wantErr)
		}
	}
}

func TestLoadSkills(t *testing.T) {
	repo := func(review string) string {
		return "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n" + review + "review:\n  review_count: 0\n  skills_dir: skills\n"
	}
	for review, wantErr := range map[string]string{
		"        until_reviewed_by: [\"@me\"]\n":                             "github.repos[acme/api].review.skills is required",
		"        until_reviewed_by: [\"@me\"]\n        skills: []\n":         "review.skills is required",
		"        until_reviewed_by: [\"@me\"]\n        skills: [a, b, a]\n":  `skills[2]: "a" is listed twice`,
		"        until_reviewed_by: [\"@me\"]\n        skills: [a, \" \"]\n": "skills[1] is empty",
	} {
		_, err := Load(writeConfig(t, repo(review)))
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%q: Load() = %v, want error containing %q", review, err, wantErr)
		}
	}
	// Both review problems are reported at once.
	_, err := Load(writeConfig(t, repo("        until_reviewed_by: []\n")))
	if err == nil || !strings.Contains(err.Error(), "skills is required") || !strings.Contains(err.Error(), "lists no one") {
		t.Errorf("Load() = %v, want both the skills and the until_reviewed_by error", err)
	}
}

func TestLoadSkillsDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := t.TempDir()
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n  skills_dir: "
	for dir, want := range map[string]string{
		"~/vidan-skills": filepath.Join(home, "vidan-skills"),
		"skills":         filepath.Join(cfgDir, "skills"),
		"../shared/sk":   filepath.Join(filepath.Dir(cfgDir), "shared", "sk"),
		"/abs/skills":    "/abs/skills",
	} {
		path := filepath.Join(cfgDir, "vidan.yaml")
		if err := os.WriteFile(path, []byte(base+dir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path)
		if err != nil {
			t.Errorf("%s: %v", dir, err)
			continue
		}
		if c.Review.SkillsDir != want {
			t.Errorf("skills_dir %s = %s, want %s", dir, c.Review.SkillsDir, want)
		}
	}
	if _, err := Load(writeConfig(t, base+"~bob/skills\n")); err == nil || !strings.Contains(err.Error(), "only ~/ is expanded") {
		t.Errorf("~bob: Load() = %v", err)
	}
	// Whether the directory exists is the skill loader's check, so that a
	// configuration loads anywhere.
	if _, err := Load(writeConfig(t, base+"/does/not/exist\n")); err != nil {
		t.Errorf("a missing skills_dir: %v", err)
	}

	// A review section needs skills_dir; a configuration that only tracks
	// does not.
	reviewed := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [s]\nreview:\n  review_count: 0\n"
	if _, err := Load(writeConfig(t, reviewed)); err == nil || !strings.Contains(err.Error(), "review.skills_dir is required when a repository has a review section") {
		t.Errorf("a review section without skills_dir: Load() = %v", err)
	}
	if _, err := Load(writeConfig(t, "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n")); err != nil {
		t.Errorf("tracking only, without skills_dir: %v", err)
	}
}

func TestLoadLocalDirAndClaude(t *testing.T) {
	path := writeConfig(t, `
github:
  repos:
    acme/api:
      discover: ["q"]
      local_dir: ../src/api
review:
  claude:
    bin: /usr/local/bin/claude
    min_version: 2.1.300
    max_version: 2.1.399
    config_dir: ~/.claude-work
    expect_org: Acme Inc.
    model: opus
    effort: xhigh
    max_budget_usd: 2.5
    timeout: 20m
    env:
      SCRIPT_ACCOUNT: me@example.com
`)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(filepath.Dir(filepath.Dir(path)), "src", "api"); c.GitHub.Repos["acme/api"].LocalDir != want {
		t.Errorf("local_dir = %q, want %q", c.GitHub.Repos["acme/api"].LocalDir, want)
	}
	cl := c.Review.Claude
	home, _ := os.UserHomeDir()
	if cl == nil || cl.ConfigDir != filepath.Join(home, ".claude-work") || cl.Timeout != Span(20*time.Minute) ||
		cl.MaxBudgetUSD != 2.5 || cl.Env["SCRIPT_ACCOUNT"] != "me@example.com" || cl.Effort != "xhigh" {
		t.Errorf("claude = %+v", cl)
	}
}

func TestLoadClaudeWithoutConfigDir(t *testing.T) {
	c, err := Load(writeConfig(t, `github:
  repos:
    acme/api:
      discover: ["q"]
review:
  claude:
    bin: /b
    min_version: 2.1.1
    max_version: 2.1.9
    expect_org: Acme
    model: opus
    max_budget_usd: 1
    timeout: 10m
`))
	if err != nil || c.Review.Claude == nil || c.Review.Claude.ConfigDir != "" {
		t.Fatalf("claude = %+v, %v", c.Review.Claude, err)
	}
}

func TestLoadClaudeErrors(t *testing.T) {
	base := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\nreview:\n  claude:\n"
	full := map[string]string{
		"bin": "/b", "min_version": "2.1.1", "max_version": "2.1.9", "config_dir": "/c",
		"expect_org": "Acme", "model": "opus", "max_budget_usd": "1", "timeout": "10m",
	}
	tests := []struct {
		name    string
		change  map[string]string // "" deletes the key
		extra   string
		wantErr string
	}{
		{"no bin", map[string]string{"bin": ""}, "", "review.claude.bin is required"},
		{"no org", map[string]string{"expect_org": ""}, "", "review.claude.expect_org is required"},
		{"bad version", map[string]string{"min_version": "2.1"}, "", `min_version "2.1" is not a version`},
		{"min above max", map[string]string{"min_version": "2.2.0"}, "", "min_version 2.2.0 is above max_version 2.1.9"},
		{"no budget", map[string]string{"max_budget_usd": "0"}, "", "max_budget_usd is required"},
		{"no timeout", map[string]string{"timeout": ""}, "", "review.claude.timeout is required"},
		{"reserved env", nil, "    env:\n      PATH: /x\n", "review.claude.env: PATH is set by vidan"},
		{"bad env name", nil, "    env:\n      \"A-B\": x\n", `review.claude.env: "A-B" is not a variable name`},
		{"bad effort", nil, "    effort: ultra\n", `review.claude.effort "ultra" is not one of low, medium, high, xhigh, max`},
		{"effort in env", nil, "    env:\n      CLAUDE_CODE_EFFORT_LEVEL: max\n", "review.claude.env: CLAUDE_CODE_EFFORT_LEVEL is set by vidan"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := base
			for _, k := range []string{"bin", "min_version", "max_version", "config_dir", "expect_org", "model", "max_budget_usd", "timeout"} {
				v := full[k]
				if c, ok := tt.change[k]; ok {
					v = c
				}
				if v != "" {
					text += fmt.Sprintf("    %s: %q\n", k, v)
				}
			}
			text += tt.extra
			// max_budget_usd must be a number, not a string.
			text = strings.Replace(text, `max_budget_usd: "`+full["max_budget_usd"]+`"`, "max_budget_usd: "+full["max_budget_usd"], 1)
			text = strings.Replace(text, `max_budget_usd: "0"`, "max_budget_usd: 0", 1)
			_, err := Load(writeConfig(t, text))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{{"2.1.323", "2.1.323", 0}, {"2.1.99", "2.1.323", -1}, {"2.10.0", "2.9.9", 1}, {"3.0.0", "2.99.99", 1}} {
		if got := CompareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("CompareVersions(%s, %s) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestLoadReviewer(t *testing.T) {
	const claudeSection = `
  claude:
    bin: /b
    min_version: 2.1.1
    max_version: 2.1.9
    config_dir: /c
    expect_org: Acme
    model: opus
    max_budget_usd: 1
    timeout: 10m
`
	cfg := func(reviewer, count, localDir, claude string) string {
		text := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [general]\n"
		if localDir != "" {
			text += "      local_dir: " + localDir + "\n"
		}
		text += "review:\n  skills_dir: skills\n  review_count: " + count + "\n  review_interval: 1h\n"
		if reviewer != "" {
			text += "  reviewer: " + reviewer + "\n"
		}
		return text + claude
	}
	c, err := Load(writeConfig(t, cfg("claude", "4", "/src/api", claudeSection)))
	if err != nil || c.Review.Reviewer != ReviewerClaude {
		t.Fatalf("Load = %+v, %v", c.Review, err)
	}
	if c, err := Load(writeConfig(t, cfg("", "4", "", ""))); err != nil || c.Review.Reviewer != "" {
		t.Errorf("without a reviewer: %v", err)
	}
	for name, tt := range map[string]struct{ text, wantErr string }{
		"unknown":      {cfg("gpt", "4", "/src/api", claudeSection), `review.reviewer "gpt"`},
		"no claude":    {cfg("claude", "4", "/src/api", ""), "review.claude is required with review.reviewer claude"},
		"no limit":     {cfg("claude", "-1", "/src/api", claudeSection), "review.review_count -1 (no limit) is refused"},
		"no local_dir": {cfg("claude", "4", "", claudeSection), "github.repos[acme/api].local_dir is required with review.reviewer claude"},
	} {
		if _, err := Load(writeConfig(t, tt.text)); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s: Load() = %v, want it to contain %q", name, err, tt.wantErr)
		}
	}
}

func TestLoadBugPass(t *testing.T) {
	const claudeSection = `
  claude:
    bin: /b
    min_version: 2.1.1
    max_version: 2.1.9
    config_dir: /c
    expect_org: Acme
    model: opus
    max_budget_usd: 1
    timeout: 40m
`
	cfg := func(reviewer, bugPass, bpSkills, claude string) string {
		text := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      local_dir: /src/api\n" +
			"      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [general, rules, data]\n" + bpSkills +
			"review:\n  skills_dir: skills\n  review_count: 4\n  review_interval: 1h\n"
		if reviewer != "" {
			text += "  reviewer: " + reviewer + "\n"
		}
		return text + bugPass + claude
	}
	const ok = "  bug_pass:\n    effort: xhigh\n    max_budget_usd: 8\n    timeout: 15m\n"
	c, err := Load(writeConfig(t, cfg("claude", ok, "        bug_pass_skills: [general, rules]\n", claudeSection)))
	if err != nil {
		t.Fatal(err)
	}
	if bp := c.Review.BugPass; bp == nil || bp.Effort != "xhigh" || bp.MaxBudgetUSD != 8 || bp.Timeout != Span(15*time.Minute) ||
		len(c.GitHub.Repos["acme/api"].Review.BugPassSkills) != 2 {
		t.Errorf("bug pass = %+v", c.Review.BugPass)
	}
	for name, tt := range map[string]struct{ text, wantErr string }{
		"noop":           {cfg("noop", ok, "", ""), "review.bug_pass needs review.reviewer claude"},
		"no budget":      {cfg("claude", "  bug_pass:\n    timeout: 15m\n", "", claudeSection), "review.bug_pass.max_budget_usd is required"},
		"no timeout":     {cfg("claude", "  bug_pass:\n    max_budget_usd: 8\n", "", claudeSection), "review.bug_pass.timeout is required"},
		"timeout":        {cfg("claude", "  bug_pass:\n    max_budget_usd: 8\n    timeout: 40m\n", "", claudeSection), "must be shorter than review.claude.timeout"},
		"effort":         {cfg("claude", "  bug_pass:\n    effort: ultra\n    max_budget_usd: 8\n    timeout: 15m\n", "", claudeSection), `review.bug_pass.effort "ultra"`},
		"unknown skill":  {cfg("claude", ok, "        bug_pass_skills: [other]\n", claudeSection), `bug_pass_skills[0]: "other" is not one of the repository's skills`},
		"twice":          {cfg("claude", ok, "        bug_pass_skills: [rules, rules]\n", claudeSection), `"rules" is listed twice`},
		"skills no pass": {cfg("claude", "", "        bug_pass_skills: [rules]\n", claudeSection), "github.repos[acme/api].review.bug_pass_skills needs review.bug_pass"},
	} {
		if _, err := Load(writeConfig(t, tt.text)); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s: Load() = %v, want it to contain %q", name, err, tt.wantErr)
		}
	}
}

func TestLoadPost(t *testing.T) {
	const claudeSection = `
  claude:
    bin: /b
    min_version: 2.1.1
    max_version: 2.1.9
    config_dir: /c
    expect_org: Acme
    model: opus
    max_budget_usd: 1
    timeout: 10m
`
	cfg := func(reviewer, post, claude string) string {
		text := "github:\n  repos:\n    acme/api:\n      discover: [\"q\"]\n      local_dir: /src/api\n" +
			"      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [general]\n" + post +
			"    acme/web:\n      discover: [\"q\"]\n      local_dir: /src/web\n" +
			"      review:\n        until_reviewed_by: [\"@me\"]\n        skills: [general]\n" +
			"review:\n  skills_dir: skills\n  review_count: 4\n  review_interval: 1h\n"
		if reviewer != "" {
			text += "  reviewer: " + reviewer + "\n"
		}
		return text + claude
	}
	c, err := Load(writeConfig(t, cfg("claude", "        post: true\n", claudeSection)))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.GitHub.Posting(); len(got) != 1 || got[0] != "acme/api" || c.GitHub.Repos["acme/web"].Review.Post {
		t.Errorf("Posting() = %v", got)
	}
	if c, err := Load(writeConfig(t, cfg("claude", "", claudeSection))); err != nil || len(c.GitHub.Posting()) != 0 {
		t.Errorf("without post: %v, %v", c.GitHub.Posting(), err)
	}
	for _, reviewer := range []string{"", "noop"} {
		_, err := Load(writeConfig(t, cfg(reviewer, "        post: true\n", "")))
		if want := "github.repos[acme/api].review.post needs review.reviewer claude"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("reviewer %q: Load() = %v, want it to contain %q", reviewer, err, want)
		}
	}
	if _, err := Load(writeConfig(t, cfg("claude", "        post: yes please\n", claudeSection))); err == nil {
		t.Error("post: a non-boolean was accepted")
	}
}

func TestLoadToolPolicy(t *testing.T) {
	const head = `github:
  repos:
    acme/api:
      discover: ["q"]
review:
  claude:
    bin: /b
    min_version: 2.1.1
    max_version: 2.1.9
    config_dir: /c
    expect_org: Acme
    model: opus
    max_budget_usd: 1
    timeout: 10m
`
	const good = `    allowed_tools: [mcp__example__get_thing]
    tool_args:
      mcp__example__get_thing:
        id: {match: "EX-[0-9]+", required: true}
        deep: {type: boolean}
`
	c, err := Load(writeConfig(t, head+good))
	if err != nil {
		t.Fatal(err)
	}
	if args := c.Review.Claude.ToolArgs["mcp__example__get_thing"]; !args["id"].Required || args["deep"].Type != "boolean" {
		t.Errorf("tool_args = %+v", c.Review.Claude.ToolArgs)
	}
	for name, tt := range map[string]struct{ text, wantErr string }{
		"not mcp":     {"    allowed_tools: [Bash]\n", `allowed_tools[0]: "Bash" is not an MCP tool's exact name`},
		"no rules":    {"    allowed_tools: [mcp__example__get_thing]\n", "tool_args has no rules for mcp__example__get_thing"},
		"rules alone": {"    tool_args:\n      mcp__example__x:\n        id: {match: x}\n", "tool_args: mcp__example__x is not in allowed_tools"},
		"bad rule":    {"    allowed_tools: [mcp__example__x]\n    tool_args:\n      mcp__example__x:\n        id: {}\n", "argument id needs match"},
		"unknown key": {"    allowed_tools: [mcp__example__x]\n    tool_args:\n      mcp__example__x:\n        id: {regex: x}\n", "field regex not found"},
		"vidan env":   {"    env:\n      VIDAN_GIT_DIR: /x\n", "review.claude.env: VIDAN_GIT_DIR is set by vidan"},
		"zdotdir env": {"    env:\n      ZDOTDIR: /x\n", "review.claude.env: ZDOTDIR is set by vidan"},
	} {
		if _, err := Load(writeConfig(t, head+tt.text)); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s: Load() = %v, want it to contain %q", name, err, tt.wantErr)
		}
	}
}

func TestNotifications(t *testing.T) {
	// No file: the built-in symbols.
	n, err := LoadNotifications(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil || n.Symbols != nil {
		t.Fatalf("missing file: %+v, %v", n, err)
	}
	// Only the notifications section is validated: no GitHub section needed.
	n, err = LoadNotifications(writeConfig(t, `
notifications:
  symbols:
    ticket.answered: "👀"
    review.failed: "!"
    alert.firing: "⚠️"
`))
	if err != nil || n.Symbols["ticket.answered"] != "👀" || n.Symbols["alert.firing"] != "⚠️" {
		t.Fatalf("symbols: %+v, %v", n, err)
	}
	// The pipelines' verdict symbols come along; one that is not a symbol is
	// left out here (the full load refuses it), and the rest of the
	// pipelines section is not validated.
	n, err = LoadNotifications(writeConfig(t, `
pipelines:
  - name: core
    verdicts: {impact: "R", noise: "🟢", recovered: "far too long"}
  - name: tickets
    verdicts: {bug: "🔴"}
`))
	if err != nil || n.Verdicts["core"]["impact"] != "R" || n.Verdicts["core"]["noise"] != "🟢" || n.Verdicts["tickets"]["bug"] != "🔴" {
		t.Fatalf("verdict symbols: %+v, %v", n, err)
	}
	if _, ok := n.Verdicts["core"]["recovered"]; ok {
		t.Errorf("a text verdict symbol was kept: %+v", n.Verdicts)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"text":      {"notifications:\n  symbols:\n    x: \"abcde\"\n", "is not one symbol"},
		"three":     {"notifications:\n  symbols:\n    x: \"日本\"\n", "is not one symbol"},
		"empty":     {"notifications:\n  symbols:\n    x: \"\"\n", "is not one symbol"},
		"escape":    {"notifications:\n  symbols:\n    x: \"\\e\"\n", "is not one symbol"},
		"kind":      {"notifications:\n  symbols:\n    Bad Kind: \"!\"\n", "kind \"Bad Kind\""},
		"typo":      {"notifications:\n  symbol:\n    x: \"!\"\n", "field symbol not found"},
		"elsewhere": {"github:\n  repo: {}\n", "field repo not found"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadNotifications(writeConfig(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
	// The full load checks the section too.
	_, err = Load(writeConfig(t, `
github:
  repos:
    acme/api:
      discover: ["is:pr is:open"]
notifications:
  symbols:
    x: "too long"
`))
	if err == nil || !strings.Contains(err.Error(), "notifications.symbols[x]") {
		t.Errorf("Load: %v", err)
	}
}
