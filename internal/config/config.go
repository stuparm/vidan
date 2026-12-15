// Package config loads vidan's configuration file and resolves where vidan
// keeps its files.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/stuparm/vidan/internal/comment"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/termtext"
	"go.yaml.in/yaml/v3"
)

// Config is vidan's configuration file.
type Config struct {
	GitHub        GitHub        `yaml:"github"`
	Review        Review        `yaml:"review"`
	Notifications Notifications `yaml:"notifications"`
	// Sources are the executables vidan polls for items, by name
	// (pipelines.go).
	Sources map[string]Source `yaml:"sources"`
	// Pipelines say what vidan does with the items, in order: an item goes
	// to the first pipeline that matches it.
	Pipelines []Pipeline `yaml:"pipelines"`
	// MaxConcurrentRuns caps the pipelines' sessions running at once.
	// Default 2.
	MaxConcurrentRuns int `yaml:"max_concurrent_runs"`
}

// Notifications configures how vidan watch shows the inbox.
type Notifications struct {
	// Symbols maps a notification kind to the symbol vidan watch shows for
	// it, in place of the built-in one: one character, or an emoji, at most
	// two cells wide.
	Symbols map[string]string `yaml:"symbols"`

	// Verdicts are the pipelines' verdict symbols, pipeline → verdict →
	// symbol, which vidan watch shows on a line about an investigation with
	// that verdict. LoadNotifications fills it from pipelines[].verdicts.
	Verdicts map[string]map[string]string `yaml:"-"`
}

// maxSymbolRunes bounds a symbol: an emoji with a variation selector, or a
// short sequence, but never text.
const maxSymbolRunes = 4

func (n Notifications) validate() []error {
	var errs []error
	for _, kind := range sortedKeys(n.Symbols) {
		sym := n.Symbols[kind]
		if !event.NotificationName.MatchString(kind) {
			errs = append(errs, fmt.Errorf("notifications.symbols: kind %q is not lower-case letters, digits, '.', '_' or '-' (at most 40)", kind))
		}
		if !isSymbol(sym) {
			errs = append(errs, fmt.Errorf("notifications.symbols[%s] %q is not one symbol of one or two cells", kind, sym))
		}
	}
	return errs
}

// isSymbol reports whether sym is one symbol of one or two cells: a
// character or an emoji, never text or a control character.
func isSymbol(sym string) bool {
	w := termtext.Width(sym)
	return sym != "" && !strings.ContainsFunc(sym, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) &&
		utf8.RuneCountInString(sym) <= maxSymbolRunes && w >= 1 && w <= 2
}

// LoadNotifications reads only what vidan watch needs: the notifications
// section and the pipelines' verdict symbols. The whole file is decoded
// strictly, so a typo anywhere is still an error, but only the notifications
// section is validated, so that watching the inbox works without a GitHub
// configuration; a verdict symbol that is not one symbol is left out (Load
// refuses it). A missing file gives the defaults.
func LoadNotifications(path string) (Notifications, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Notifications{}, nil
	}
	if err != nil {
		return Notifications{}, fmt.Errorf("config: %w", err)
	}
	defer f.Close()
	var c Config
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Notifications{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := errors.Join(c.Notifications.validate()...); err != nil {
		return Notifications{}, fmt.Errorf("config %s: %w", path, err)
	}
	n := c.Notifications
	for _, p := range c.Pipelines {
		for v, sym := range p.Verdicts {
			if p.Name == "" || !isSymbol(sym) {
				continue
			}
			if n.Verdicts == nil {
				n.Verdicts = map[string]map[string]string{}
			}
			if n.Verdicts[p.Name] == nil {
				n.Verdicts[p.Name] = map[string]string{}
			}
			n.Verdicts[p.Name][v] = sym
		}
	}
	return n, nil
}

// Review configures the review queue: which pull requests wait for a review.
type Review struct {
	// Window is how long a pull request may be idle, with no push, ready for
	// review or review request, and still wait in the queue.
	Window Span `yaml:"window"`
	// OwnPRs puts pull requests authored by the token's user in the queue
	// too, e.g. ones that another agent opened under the user's account.
	OwnPRs bool `yaml:"own_prs"`
	// SkipAuthors lists the logins whose pull requests never wait, as GitHub
	// shows a pull request's author: a bot such as "dependabot[bot]", a
	// machine user, or a person.
	SkipAuthors []string `yaml:"skip_authors"`
	// Authors, when set, are the only authors whose pull requests wait, in
	// every repository: logins as GitHub shows them, or Me for the token's
	// user, which needs OwnPRs too. Empty lets every author wait.
	Authors []string `yaml:"authors"`

	// ReviewCount is how many reviews vidan starts per ReviewInterval: -1
	// without limit, 0 none. Required when a repository has a review
	// section, so that reviews never start by default.
	ReviewCount *int `yaml:"review_count"`
	// ReviewInterval is the length of the intervals the budget applies to,
	// counted from when vidan starts; a restart starts a new interval. At
	// least an hour; required when ReviewCount is above 0.
	ReviewInterval Span `yaml:"review_interval"`
	// Quiet is how long a pull request must go without a push before vidan
	// reviews its head.
	Quiet Span `yaml:"quiet"`
	// MinSeverity is the least severe finding a review shows (P0 to P3, P3
	// when unset): a finding below it is kept in the run, never shown.
	MinSeverity string `yaml:"min_severity"`
	// CommentHeader is the first line of a review posted as a pull request
	// comment, a template: only letters, digits, spaces, parentheses,
	// hyphens and {head} (comment.ValidateHeader). comment.DefaultHeader
	// when unset.
	CommentHeader string `yaml:"comment_header"`

	// SkillsDir is the directory the review skills are read from. Required
	// as soon as a repository has a review section. "~/" is expanded, and a
	// relative path is relative to the configuration file; Load stores it
	// absolute.
	SkillsDir string `yaml:"skills_dir"`

	// Reviewer is what the daemon reviews with: ReviewerNoop (the default)
	// reviews nothing and spends nothing; ReviewerClaude runs review.claude
	// with each repository's skills.
	Reviewer string `yaml:"reviewer"`

	// Claude configures the Claude Code CLI the reviewer runs. Required only
	// by the commands that run a review.
	Claude *Claude `yaml:"claude"`

	// BugPass, when set, runs a bug pass before every review with Claude: a
	// separate session with Read, Grep and Glob only, which lists candidate
	// bugs that the review then verifies (see docs/reviews.md).
	BugPass *BugPass `yaml:"bug_pass"`

	// Asks, when set, lets the items of a source ask for reviews: an item
	// that links a pull request of a repository with review rules makes it
	// wait for one review, whoever wrote it (docs/asks.md).
	Asks *Asks `yaml:"asks"`
}

// BugPass configures the bug pass. Its session runs on review.claude's CLI,
// account and model.
type BugPass struct {
	// Effort is the pass's reasoning effort (the CLI's --effort); unset, the
	// CLI's default.
	Effort string `yaml:"effort"`
	// MaxBudgetUSD caps the pass's cost, on top of the review's.
	MaxBudgetUSD float64 `yaml:"max_budget_usd"`
	// Timeout caps the pass's time. review.claude.timeout covers the pass and
	// the review together, so it must be shorter than that.
	Timeout Span `yaml:"timeout"`
}

// The reviewers the daemon can run.
const (
	ReviewerNoop   = "noop"
	ReviewerClaude = "claude"
)

// Claude configures the Claude Code CLI the reviewer runs, and the account it
// runs on. Paths: "~/" is expanded, a relative path is relative to the
// configuration file, and Load stores them absolute.
type Claude struct {
	// Bin is the CLI's path.
	Bin string `yaml:"bin"`
	// MinVersion and MaxVersion bound the CLI's version (x.y.z), so that a
	// silent upgrade cannot change how reviews run.
	MinVersion string `yaml:"min_version"`
	MaxVersion string `yaml:"max_version"`
	// ConfigDir is the CLI's configuration directory (CLAUDE_CONFIG_DIR):
	// which login the reviewer runs on. Unset, vidan leaves CLAUDE_CONFIG_DIR
	// unset and the CLI uses its default configuration and login.
	ConfigDir string `yaml:"config_dir"`
	// ExpectOrg is the organization that login must belong to; a review
	// refuses to run on any other.
	ExpectOrg string `yaml:"expect_org"`
	// Model is the model the reviewer runs with.
	Model string `yaml:"model"`
	// Effort is the reasoning effort the review runs with (the CLI's
	// --effort: low, medium, high, xhigh or max). Unset, the CLI's default:
	// the settings files of config_dir do not apply to a review.
	Effort string `yaml:"effort"`
	// MaxBudgetUSD caps one review's cost.
	MaxBudgetUSD float64 `yaml:"max_budget_usd"`
	// Timeout caps one review's time.
	Timeout Span `yaml:"timeout"`
	// Env is passed to the reviewer and the scripts it runs, as is. The
	// reviewer otherwise gets only a minimal environment.
	Env map[string]string `yaml:"env"`
	// AllowedTools are the MCP tools a skill may ask for, by exact name
	// (mcp__<server>__<tool>): the upper bound. A skill that asks for a tool
	// not listed here cannot be used.
	AllowedTools []string `yaml:"allowed_tools"`
	// ToolArgs are the rules for each allowed tool's arguments: every
	// argument it may get, with a regular expression its value must match in
	// full or the JSON type it must have. A call with any other argument is
	// refused. Every tool in AllowedTools needs its rules.
	ToolArgs map[string]guard.Args `yaml:"tool_args"`
}

// Unlimited is the ReviewCount without a limit.
const Unlimited = -1

// GitHub configures how vidan finds and follows pull requests.
type GitHub struct {
	// Repos are the repositories vidan watches, keyed "owner/name". Pull
	// requests of other repositories are neither discovered nor tracked.
	Repos map[string]Repo `yaml:"repos"`
	// Discover is the top-level query list that Repos replaced. It is read
	// only to tell where its queries go now.
	Discover yaml.Node `yaml:"discover"`
	// DiscoverEvery is how often the queries run.
	DiscoverEvery time.Duration `yaml:"discover_every"`
	// TrackEvery is how often the timelines of open pull requests are read.
	TrackEvery time.Duration `yaml:"track_every"`
}

// Repo configures one watched repository.
type Repo struct {
	// Discover lists GitHub search queries (none for a repository only
	// pipelines read, which is never discovered), e.g. "is:pr is:open
	// user-review-requested:@me". vidan adds the repository's repo: qualifier
	// to each, and records every pull request they return.
	Discover []string `yaml:"discover"`
	// Review puts the repository's pull requests in the review queue. Without
	// it they are tracked but never queued.
	Review *RepoReview `yaml:"review"`
	// LocalDir is a local clone of the repository. A review checks a pull
	// request out as a worktree of it, so it must be a git work tree whose
	// origin is this repository. "~/" is expanded, a relative path is
	// relative to the configuration file, and Load stores it absolute.
	LocalDir string `yaml:"local_dir"`
	// Base is the repository's base branch, such as main: what a pipeline's
	// investigation reads. Required for a repository a pipeline lists.
	Base string `yaml:"base"`
}

// RepoReview configures the review queue for one repository.
type RepoReview struct {
	// UntilReviewedBy lists who ends a pull request's wait by approving it or
	// requesting changes: "@me" (the token's user), a user's login as reviews
	// show it, or a team of the repository's owner as "org/slug".
	UntilReviewedBy []string `yaml:"until_reviewed_by"`
	// Skills lists the skills the repository's pull requests are reviewed
	// with, in the order the reviewer reads them. Required: there is no
	// default set.
	Skills []string `yaml:"skills"`
	// BugPassSkills are skills of Skills whose text the bug pass reads as the
	// repository's rules (for example a general review skill and the
	// repository's coding rules). Optional; needs review.bug_pass.
	BugPassSkills []string `yaml:"bug_pass_skills"`
	// Post makes the daemon post every review it runs of the repository as
	// a comment on its pull request, as vidan reviews post does: only on a
	// private repository, a pull request from the repository itself, and one
	// whose author is the token's user, or anyone's for a review that
	// answers an ask (docs/asks.md). Needs review.reviewer claude.
	Post bool `yaml:"post"`
}

// Asks is review.asks.
type Asks struct {
	// Source names the source whose items ask. It feeds no pipeline.
	Source string `yaml:"source"`
}

// Posting returns the repositories whose reviews the daemon posts, sorted.
func (g GitHub) Posting() []string {
	var out []string
	for _, name := range g.RepoNames() {
		if r := g.Repos[name]; r.Review != nil && r.Review.Post {
			out = append(out, name)
		}
	}
	return out
}

// Me stands for the token's user in UntilReviewedBy.
const Me = "@me"

// Reviewed reports whether any repository has a review section.
func (g GitHub) Reviewed() bool {
	for _, r := range g.Repos {
		if r.Review != nil {
			return true
		}
	}
	return false
}

// Span is a length of time written as whole days ("14d") or as a Go duration
// ("36h", "90m"). Days and other units do not mix: "1d12h" is an error.
type Span time.Duration

// UnmarshalYAML implements yaml.Unmarshaler. A span must be positive.
func (s *Span) UnmarshalYAML(n *yaml.Node) error {
	var v string
	if err := n.Decode(&v); err != nil {
		return err
	}
	var d time.Duration
	if days, ok := strings.CutSuffix(v, "d"); ok {
		count, err := strconv.Atoi(days)
		if err != nil {
			return fmt.Errorf("line %d: %q is not a number of days, such as 14d", n.Line, v)
		}
		d = time.Duration(count) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			return fmt.Errorf("line %d: %q is neither days (14d) nor a duration (36h)", n.Line, v)
		}
	}
	if d <= 0 {
		return fmt.Errorf("line %d: %q is not positive", n.Line, v)
	}
	*s = Span(d)
	return nil
}

// String writes s in days when it is whole days.
func (s Span) String() string {
	d := time.Duration(s)
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
	return d.String()
}

// RepoNames returns the names of the watched repositories, sorted.
func (g GitHub) RepoNames() []string {
	names := make([]string, 0, len(g.Repos))
	for name := range g.Repos {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Queries returns how many search queries a discovery pass runs.
func (g GitHub) Queries() int {
	n := 0
	for _, r := range g.Repos {
		n += len(r.Discover)
	}
	return n
}

const (
	defaultDiscoverEvery = 5 * time.Minute
	// GitHub search allows 30 requests per minute.
	minDiscoverEvery = time.Minute
	// One discovery pass makes one search request per query. With passes at
	// least minDiscoverEvery apart, this keeps a pass within the search limit;
	// a pass that hits the limit stops, and the next one starts again from the
	// first query, so queries past the limit would never run.
	maxQueries = 30

	defaultTrackEvery = time.Minute
	// Every tracking pass is charged against the GraphQL budget.
	minTrackEvery = 30 * time.Second

	defaultWindow = Span(14 * 24 * time.Hour)
	defaultQuiet  = Span(30 * time.Minute)
	// Shorter review intervals are not allowed.
	minReviewInterval = Span(time.Hour)
)

// repoName matches "owner/name" with the characters GitHub allows in both.
var repoName = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

var (
	// userLogin matches a GitHub login as reviews show it; managed users'
	// logins end with "_" and a short code.
	userLogin = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	// authorLogin matches a pull request author's login; a GitHub App's bot
	// account ends with "[bot]".
	authorLogin = regexp.MustCompile(`^[A-Za-z0-9_-]+(\[bot\])?$`)
	// teamName matches "org/slug".
	teamName = regexp.MustCompile(`^([A-Za-z0-9_-]+)/([A-Za-z0-9._-]+)$`)
)

// scopeQualifiers are search qualifiers that pick repositories. vidan adds
// repo: itself, so a query must not carry its own.
var scopeQualifiers = []string{"repo:", "org:", "user:"}

// Load reads and validates the configuration file at path. Unknown keys are
// errors, so that a typo does not silently fall back to a default.
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	defer f.Close()

	var c Config
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if c.GitHub.DiscoverEvery == 0 {
		c.GitHub.DiscoverEvery = defaultDiscoverEvery
	}
	if c.GitHub.TrackEvery == 0 {
		c.GitHub.TrackEvery = defaultTrackEvery
	}
	if c.Review.Window == 0 {
		c.Review.Window = defaultWindow
	}
	if c.Review.Quiet == 0 {
		c.Review.Quiet = defaultQuiet
	}
	if c.Review.MinSeverity == "" {
		c.Review.MinSeverity = event.Severities[len(event.Severities)-1]
	}
	if c.Review.CommentHeader == "" {
		c.Review.CommentHeader = comment.DefaultHeader
	}
	if c.Review.SkillsDir != "" {
		dir, err := ResolvePath(c.Review.SkillsDir, filepath.Dir(path))
		if err != nil {
			return Config{}, fmt.Errorf("config %s: review.skills_dir: %w", path, err)
		}
		c.Review.SkillsDir = dir
	}
	base := filepath.Dir(path)
	for name, r := range c.GitHub.Repos {
		if r.LocalDir == "" {
			continue
		}
		dir, err := ResolvePath(r.LocalDir, base)
		if err != nil {
			return Config{}, fmt.Errorf("config %s: github.repos[%s].local_dir: %w", path, name, err)
		}
		r.LocalDir = dir
		c.GitHub.Repos[name] = r
	}
	if cl := c.Review.Claude; cl != nil {
		for field, p := range map[string]*string{"bin": &cl.Bin, "config_dir": &cl.ConfigDir} {
			if *p == "" {
				continue
			}
			abs, err := ResolvePath(*p, base)
			if err != nil {
				return Config{}, fmt.Errorf("config %s: review.claude.%s: %w", path, field, err)
			}
			*p = abs
		}
	}
	if err := c.resolvePipelinePaths(base); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	c.pipelineDefaults()
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c Config) validate() error {
	g := c.GitHub
	var errs []error
	switch {
	case g.Discover.Kind != 0:
		errs = append(errs, fmt.Errorf("line %d: github.discover was removed: list the queries under github.repos.<owner/name>.discover (see examples/vidan.yaml)", g.Discover.Line))
	case len(g.Repos) == 0:
		errs = append(errs, errors.New("github.repos lists no repositories"))
	}

	seen := make(map[string]string) // lower-case name → name as written
	read := map[string]bool{}       // the repositories pipelines read
	for _, p := range c.Pipelines {
		for _, r := range p.Repos {
			read[r] = true
		}
	}
	for _, name := range g.RepoNames() {
		if !repoName.MatchString(name) {
			errs = append(errs, fmt.Errorf("github.repos: %q is not owner/name", name))
		}
		if other, dup := seen[strings.ToLower(name)]; dup {
			errs = append(errs, fmt.Errorf("github.repos lists %q and %q, the same repository", other, name))
		}
		seen[strings.ToLower(name)] = name

		errs = append(errs, validateReview(name, g.Repos[name].Review)...)
		if rr := g.Repos[name].Review; rr != nil && len(rr.BugPassSkills) > 0 && c.Review.BugPass == nil {
			errs = append(errs, fmt.Errorf("github.repos[%s].review.bug_pass_skills needs review.bug_pass", name))
		}

		queries := g.Repos[name].Discover
		if len(queries) == 0 && !read[name] {
			// A repository only pipelines read needs none: it is never discovered.
			errs = append(errs, fmt.Errorf("github.repos[%s].discover lists no queries", name))
		}
		for i, q := range queries {
			if strings.TrimSpace(q) == "" {
				errs = append(errs, fmt.Errorf("github.repos[%s].discover[%d] is empty", name, i))
			} else if qualifier := scopeQualifier(q); qualifier != "" {
				errs = append(errs, fmt.Errorf("github.repos[%s].discover[%d] has its own %s qualifier; vidan adds repo:%s itself", name, i, qualifier, name))
			}
		}
	}
	if n := g.Queries(); n > maxQueries {
		errs = append(errs, fmt.Errorf("github.repos has %d queries; GitHub search allows %d per minute, so at most %d", n, maxQueries, maxQueries))
	}

	if g.DiscoverEvery < minDiscoverEvery {
		errs = append(errs, fmt.Errorf("github.discover_every %s is below %s", g.DiscoverEvery, minDiscoverEvery))
	}
	if g.TrackEvery < minTrackEvery {
		errs = append(errs, fmt.Errorf("github.track_every %s is below %s", g.TrackEvery, minTrackEvery))
	}
	errs = append(errs, validateSkipAuthors(c.Review.SkipAuthors)...)
	errs = append(errs, validateAuthors(c.Review)...)
	if err := comment.ValidateHeader(c.Review.CommentHeader); err != nil {
		errs = append(errs, fmt.Errorf("review.comment_header %q %w", c.Review.CommentHeader, err))
	}
	if !slices.Contains(event.Severities, c.Review.MinSeverity) {
		errs = append(errs, fmt.Errorf("review.min_severity %q is not one of %s", c.Review.MinSeverity, strings.Join(event.Severities, ", ")))
	}
	errs = append(errs, c.validateBudget()...)
	errs = append(errs, c.validateReviewer()...)
	if c.Review.Claude != nil {
		errs = append(errs, c.Review.Claude.validate()...)
	}
	errs = append(errs, c.Notifications.validate()...)
	errs = append(errs, c.validatePipelines()...)
	return errors.Join(errs...)
}

var (
	// versionRe matches a CLI version, x.y.z.
	versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	// envName matches an environment variable name.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Efforts are the CLI's --effort levels.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// reservedEnv are the variables vidan sets for the reviewer itself (the
// effort is review.claude.effort); every VIDAN_ variable is reserved too.
var reservedEnv = map[string]bool{
	"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "LANG": true, "TMPDIR": true,
	"CLAUDE_CONFIG_DIR": true, "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": true, "SHELL": true, "ZDOTDIR": true,
	"GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_NOSYSTEM": true, "GIT_TERMINAL_PROMPT": true,
	"CLAUDE_CODE_EFFORT_LEVEL": true,
}

// validate checks a review.claude section: every field is required but
// config_dir, effort, env, allowed_tools and tool_args.
func (c *Claude) validate() []error {
	var errs []error
	missing := func(field string) {
		errs = append(errs, fmt.Errorf("review.claude.%s is required", field))
	}
	if c.Bin == "" {
		missing("bin")
	}
	if strings.TrimSpace(c.ExpectOrg) == "" {
		missing("expect_org")
	}
	if strings.TrimSpace(c.Model) == "" {
		missing("model")
	}
	if c.Effort != "" && !slices.Contains(Efforts, c.Effort) {
		errs = append(errs, fmt.Errorf("review.claude.effort %q is not one of %s", c.Effort, strings.Join(Efforts, ", ")))
	}
	for field, v := range map[string]string{"min_version": c.MinVersion, "max_version": c.MaxVersion} {
		switch {
		case v == "":
			missing(field)
		case !versionRe.MatchString(v):
			errs = append(errs, fmt.Errorf("review.claude.%s %q is not a version such as 2.1.323", field, v))
		}
	}
	if versionRe.MatchString(c.MinVersion) && versionRe.MatchString(c.MaxVersion) && CompareVersions(c.MinVersion, c.MaxVersion) > 0 {
		errs = append(errs, fmt.Errorf("review.claude.min_version %s is above max_version %s", c.MinVersion, c.MaxVersion))
	}
	if c.MaxBudgetUSD <= 0 {
		errs = append(errs, errors.New("review.claude.max_budget_usd is required and must be positive"))
	}
	if c.Timeout == 0 {
		missing("timeout")
	}
	for _, k := range sortedKeys(c.Env) {
		switch {
		case !envName.MatchString(k):
			errs = append(errs, fmt.Errorf("review.claude.env: %q is not a variable name", k))
		case reservedEnv[k] || strings.HasPrefix(k, "VIDAN_"):
			errs = append(errs, fmt.Errorf("review.claude.env: %s is set by vidan", k))
		}
	}
	seen := map[string]bool{}
	for i, t := range c.AllowedTools {
		switch {
		case !mcpTool.MatchString(t):
			errs = append(errs, fmt.Errorf("review.claude.allowed_tools[%d]: %q is not an MCP tool's exact name (mcp__<server>__<tool>)", i, t))
		case seen[t]:
			errs = append(errs, fmt.Errorf("review.claude.allowed_tools[%d]: %s is listed twice", i, t))
		case c.ToolArgs[t] == nil:
			errs = append(errs, fmt.Errorf("review.claude.tool_args has no rules for %s: list every argument it may get", t))
		}
		seen[t] = true
	}
	for _, t := range sortedArgKeys(c.ToolArgs) {
		if !seen[t] {
			errs = append(errs, fmt.Errorf("review.claude.tool_args: %s is not in allowed_tools", t))
		} else if err := c.ToolArgs[t].Validate(); err != nil {
			errs = append(errs, fmt.Errorf("review.claude.tool_args[%s]: %w", t, err))
		}
	}
	return errs
}

// mcpTool is an MCP tool's exact name.
var mcpTool = regexp.MustCompile(`^mcp__[A-Za-z0-9_-]+__[A-Za-z0-9_-]+$`)

func sortedArgKeys(m map[string]guard.Args) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// CompareVersions compares two x.y.z versions as numbers: -1, 0 or 1. Both
// must match x.y.z.
func CompareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range 3 {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return 0
}

// ValidVersion reports whether v is an x.y.z version.
func ValidVersion(v string) bool { return versionRe.MatchString(v) }

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (c Config) validateBudget() []error {
	r := c.Review
	var errs []error
	if r.ReviewInterval != 0 && r.ReviewInterval < minReviewInterval {
		errs = append(errs, fmt.Errorf("review.review_interval %s is below %s", r.ReviewInterval, minReviewInterval))
	}
	switch {
	case r.ReviewCount == nil:
		if c.GitHub.Reviewed() {
			errs = append(errs, errors.New("review.review_count is required when a repository has a review section: -1 (no limit), 0 (no reviews), or how many reviews per review_interval"))
		}
	case *r.ReviewCount < Unlimited:
		errs = append(errs, fmt.Errorf("review.review_count %d: use -1 (no limit), 0 (no reviews), or a positive number", *r.ReviewCount))
	case *r.ReviewCount > 0 && r.ReviewInterval == 0:
		errs = append(errs, fmt.Errorf("review.review_interval is required with review_count %d", *r.ReviewCount))
	}
	// Whether the directory exists is the skill loader's check, so that a
	// configuration loads anywhere.
	if r.SkillsDir == "" && c.GitHub.Reviewed() {
		errs = append(errs, errors.New("review.skills_dir is required when a repository has a review section: the directory of the skills the repositories list (see docs/skills.md)"))
	}
	return errs
}

// validateReviewer checks review.reviewer. The claude reviewer spends money
// on every run, so it needs a bounded budget, the CLI's section, and a local
// clone of every reviewed repository.
func (c Config) validateReviewer() []error {
	r := c.Review
	switch r.Reviewer {
	case "", ReviewerNoop:
		var errs []error
		for _, name := range c.GitHub.Posting() {
			errs = append(errs, fmt.Errorf("github.repos[%s].review.post needs review.reviewer claude: only a claude review is posted", name))
		}
		if r.BugPass != nil {
			errs = append(errs, errors.New("review.bug_pass needs review.reviewer claude"))
		}
		return errs
	case ReviewerClaude:
	default:
		return []error{fmt.Errorf("review.reviewer %q: use %s or %s", r.Reviewer, ReviewerNoop, ReviewerClaude)}
	}
	var errs []error
	if r.Claude == nil {
		errs = append(errs, errors.New("review.claude is required with review.reviewer claude"))
	}
	if r.ReviewCount != nil && *r.ReviewCount == Unlimited {
		errs = append(errs, errors.New("review.review_count -1 (no limit) is refused with review.reviewer claude: every review spends money"))
	}
	if bp := r.BugPass; bp != nil {
		if bp.Effort != "" && !slices.Contains(Efforts, bp.Effort) {
			errs = append(errs, fmt.Errorf("review.bug_pass.effort %q is not one of %s", bp.Effort, strings.Join(Efforts, ", ")))
		}
		if bp.MaxBudgetUSD <= 0 {
			errs = append(errs, errors.New("review.bug_pass.max_budget_usd is required and must be positive"))
		}
		switch {
		case bp.Timeout <= 0:
			errs = append(errs, errors.New("review.bug_pass.timeout is required"))
		case r.Claude != nil && bp.Timeout >= r.Claude.Timeout:
			errs = append(errs, fmt.Errorf("review.bug_pass.timeout %s must be shorter than review.claude.timeout %s, which covers the pass and the review together",
				bp.Timeout, r.Claude.Timeout))
		}
	}
	for _, name := range c.GitHub.RepoNames() {
		if repo := c.GitHub.Repos[name]; repo.Review != nil && repo.LocalDir == "" {
			errs = append(errs, fmt.Errorf("github.repos[%s].local_dir is required with review.reviewer claude: the local clone a review checks the pull request out from", name))
		}
	}
	return errs
}

func validateSkipAuthors(logins []string) []error {
	var errs []error
	seen := make(map[string]bool)
	for i, login := range logins {
		field := fmt.Sprintf("review.skip_authors[%d]", i)
		if seen[strings.ToLower(login)] {
			errs = append(errs, fmt.Errorf("%s: %q is listed twice", field, login))
		}
		seen[strings.ToLower(login)] = true
		switch {
		case login == Me:
			errs = append(errs, fmt.Errorf("%s: for your own pull requests use review.own_prs", field))
		case strings.HasPrefix(login, "@"):
			errs = append(errs, fmt.Errorf("%s: %q: write the login without @ (%s)", field, login, login[1:]))
		case !authorLogin.MatchString(login):
			errs = append(errs, fmt.Errorf("%s: %q is not a login", field, login))
		}
	}
	return errs
}

func validateAuthors(r Review) []error {
	var errs []error
	seen := make(map[string]bool)
	for i, login := range r.Authors {
		field := fmt.Sprintf("review.authors[%d]", i)
		if seen[strings.ToLower(login)] {
			errs = append(errs, fmt.Errorf("%s: %q is listed twice", field, login))
		}
		seen[strings.ToLower(login)] = true
		switch {
		case login == Me:
			if !r.OwnPRs {
				errs = append(errs, fmt.Errorf("%s: @me needs review.own_prs: true, or your own pull requests never wait", field))
			}
		case strings.HasPrefix(login, "@"):
			errs = append(errs, fmt.Errorf("%s: %q: write the login without @ (%s)", field, login, login[1:]))
		case !authorLogin.MatchString(login):
			errs = append(errs, fmt.Errorf("%s: %q is not a login", field, login))
		case slices.ContainsFunc(r.SkipAuthors, func(s string) bool { return strings.EqualFold(s, login) }):
			errs = append(errs, fmt.Errorf("%s: %q is in review.skip_authors too", field, login))
		}
	}
	return errs
}

// validateReview checks the review section of the repository name.
func validateReview(name string, r *RepoReview) []error {
	if r == nil {
		return nil
	}
	errs := validateSkills(name, r.Skills)
	seenBP := make(map[string]bool)
	for i, s := range r.BugPassSkills {
		bpField := fmt.Sprintf("github.repos[%s].review.bug_pass_skills[%d]", name, i)
		switch {
		case seenBP[s]:
			errs = append(errs, fmt.Errorf("%s: %q is listed twice", bpField, s))
		case !slices.Contains(r.Skills, s):
			errs = append(errs, fmt.Errorf("%s: %q is not one of the repository's skills", bpField, s))
		}
		seenBP[s] = true
	}
	field := fmt.Sprintf("github.repos[%s].review.until_reviewed_by", name)
	if len(r.UntilReviewedBy) == 0 {
		return append(errs, fmt.Errorf("%s lists no one", field))
	}
	owner, _, _ := strings.Cut(name, "/")
	seen := make(map[string]bool)
	for i, entry := range r.UntilReviewedBy {
		if seen[strings.ToLower(entry)] {
			errs = append(errs, fmt.Errorf("%s[%d]: %q is listed twice", field, i, entry))
		}
		seen[strings.ToLower(entry)] = true
		switch {
		case entry == Me:
		case strings.HasPrefix(entry, "@"):
			errs = append(errs, fmt.Errorf("%s[%d]: %q: write a login without @ (%s), or %s for the token's user", field, i, entry, entry[1:], Me))
		case userLogin.MatchString(entry):
		case teamName.MatchString(entry):
			if org := teamName.FindStringSubmatch(entry)[1]; !strings.EqualFold(org, owner) {
				errs = append(errs, fmt.Errorf("%s[%d]: team %q is not of %s, so it can never review its pull requests", field, i, entry, owner))
			}
		default:
			errs = append(errs, fmt.Errorf("%s[%d]: %q is neither %s, a login, nor a team as org/slug", field, i, entry, Me))
		}
	}
	return errs
}

// validateSkills checks the skill list of the repository name. Whether each
// skill exists is the skill loader's business: it knows the names.
func validateSkills(name string, skills []string) []error {
	field := fmt.Sprintf("github.repos[%s].review.skills", name)
	if len(skills) == 0 {
		return []error{fmt.Errorf("%s is required: list the skills its pull requests are reviewed with (see docs/skills.md)", field)}
	}
	var errs []error
	seen := make(map[string]bool)
	for i, skill := range skills {
		switch {
		case strings.TrimSpace(skill) == "":
			errs = append(errs, fmt.Errorf("%s[%d] is empty", field, i))
		case seen[skill]:
			errs = append(errs, fmt.Errorf("%s[%d]: %q is listed twice", field, i, skill))
		}
		seen[skill] = true
	}
	return errs
}

// ResolvePath expands a leading "~/" and makes a relative path relative to
// dir, returning an absolute path.
func ResolvePath(p, dir string) (string, error) {
	switch {
	case p == "~" || strings.HasPrefix(p, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	case strings.HasPrefix(p, "~"):
		return "", fmt.Errorf("%q: only ~/ is expanded", p)
	case !filepath.IsAbs(p):
		p = filepath.Join(dir, p)
	}
	return filepath.Abs(p)
}

// scopeQualifier returns the first qualifier of query that picks
// repositories, such as "repo:", or "" if it has none. A leading "-"
// (exclusion) counts too.
func scopeQualifier(query string) string {
	for _, term := range strings.Fields(query) {
		term = strings.ToLower(strings.TrimPrefix(term, "-"))
		for _, q := range scopeQualifiers {
			if strings.HasPrefix(term, q) {
				return q
			}
		}
	}
	return ""
}
