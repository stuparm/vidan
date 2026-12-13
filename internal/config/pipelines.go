package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/outbound"
)

// Source is an executable vidan runs on a timer: it answers a poll with the
// items it sees, such as the alerts that fire now (docs/sources.md).
type Source struct {
	// Exec is the command: a path to an executable (its first element: "~/"
	// is expanded, a relative path is relative to the configuration file),
	// then its arguments, passed as they are.
	Exec []string `yaml:"exec"`
	// Every is how often vidan polls it.
	Every Span `yaml:"every"`
	// Timeout caps one poll; it must be shorter than Every.
	Timeout Span `yaml:"timeout"`
	// Env is passed to it, besides a minimal environment.
	Env map[string]string `yaml:"env"`
	// PassEnv names variables of vidan's own environment it also gets, when
	// they are set, such as an API key kept out of the configuration file.
	PassEnv []string `yaml:"pass_env"`
}

// Pipeline takes the items of one source and runs a job for each group of
// them: an investigation, then a delivery of its report (docs/pipelines.md).
type Pipeline struct {
	// Name names the pipeline in job IDs and notification kinds.
	Name   string `yaml:"name"`
	Source string `yaml:"source"`
	// Match decides which items are the pipeline's: an item goes to the
	// first pipeline whose rules all pass. No rules: every item.
	Match []LabelRule `yaml:"match"`
	// Only leaves out items of the pipeline that fail one of its rules,
	// with a skip note.
	Only []LabelRule `yaml:"only"`
	// Cooldown is the least time between two jobs of a group.
	Cooldown Span `yaml:"cooldown"`
	// MaxAge: after a gap in polling, an item older than this is recorded as
	// already seen (no job). Default: Cooldown.
	MaxAge Span `yaml:"max_age"`
	// MaxQueueAge cancels a job queued for longer. Default: Cooldown.
	MaxQueueAge Span `yaml:"max_queue_age"`
	// Once gives each group at most one triage, for items that are work to
	// answer once, such as tickets: a group that was seeded, or whose triage
	// started, gets no other job and no note. A triage cancelled before it
	// started does not count. Cooldown then only sets the defaults above.
	Once bool `yaml:"once"`
	// Settle waits this long after an item started (its occurred_at) before
	// deciding anything about it, so that whoever filed it can finish, such
	// as a ticket's tags.
	Settle Span `yaml:"settle"`
	// IgnoreOlder records an item that is already older than this when it is
	// seen as seeded: no job. 0: no limit.
	IgnoreOlder Span `yaml:"ignore_older"`
	// Window is the window an investigation scopes its first reads to.
	Window Window `yaml:"window"`
	// Deliver is off (no delivery run), dry (the delivery run reads and
	// says where it would write) or on. Required.
	Deliver string `yaml:"deliver"`
	// Budget caps the pipeline's jobs: at most Count per Interval.
	Budget PipelineBudget `yaml:"budget"`
	// Notes configures the short notes about a group: that it fired again,
	// or that an item is out of scope.
	Notes Notes `yaml:"notes"`
	// Verdicts are the verdicts an investigation may give, with the symbol
	// vidan watch shows for each.
	Verdicts map[string]string `yaml:"verdicts"`
	// Notify lists what makes a notification: failed, unknown (a delivery to
	// check by hand), answered (one line per alert group that an overview
	// answered) and any of Verdicts. Default: failed, unknown and answered.
	Notify []string `yaml:"notify"`
	// Knowledge keeps what runs learn about a group, per key.
	Knowledge *Knowledge `yaml:"knowledge"`
	// Vars are values the skills read, such as links to dashboards.
	Vars map[string]string `yaml:"vars"`
	// Redact are regular expressions whose matches every text delivered
	// shows as [redacted].
	Redact []string `yaml:"redact"`
	// LinkHosts are the hosts whose links a delivered text may keep; other
	// links become code.
	LinkHosts []string `yaml:"link_hosts"`
	// Forbidden are words no delivered text may hold, ignoring case, besides
	// vidan's own name, which is always one.
	Forbidden []string `yaml:"forbidden"`
	// Repos are the repositories (of github.repos) an investigation reads, at
	// their base branch.
	Repos []string `yaml:"repos"`
	// ShadowMaxUtilization: while Deliver is not on, no job starts while the
	// account's usage is at or above it (0 to 1). Default 0.8.
	ShadowMaxUtilization *float64 `yaml:"shadow_max_utilization"`
	// Investigate configures the investigation's session.
	Investigate Stage `yaml:"investigate"`
	// Delivery configures the delivery's session.
	Delivery Delivery `yaml:"delivery"`
	// Fix configures the pipeline's fixes; nil: none.
	Fix *Fix `yaml:"fix"`
}

// Window is an investigation's window around a group's items: from Before
// the first one started to After the last one ended, or to now while one
// goes on; when Max is set, at most Max long. Zero Before or After: 15m and
// 10m.
type Window struct {
	Before Span `yaml:"before"`
	After  Span `yaml:"after"`
	Max    Span `yaml:"max"`
}

// LabelRule is one rule of match or only, of one of three kinds: Labels
// with Values passes an item when one of the labels has one of the values;
// Tags passes it when it carries one of them; ExcludeTags when it carries
// none of them.
type LabelRule struct {
	// Name names the rule in a skip note ("no <name> label", "no <name>
	// tag"). Default: its first label, or "matching" for Tags.
	Name   string   `yaml:"name"`
	Labels []string `yaml:"labels"`
	Values []string `yaml:"values"`
	// Tags and ExcludeTags are compared with the item's tags exactly.
	Tags        []string `yaml:"tags"`
	ExcludeTags []string `yaml:"exclude_tags"`
}

// PipelineBudget caps a pipeline's jobs.
type PipelineBudget struct {
	Count    int  `yaml:"count"`
	Interval Span `yaml:"interval"`
}

// Notes configures a pipeline's notes. Each text is a template; the
// placeholders each may use are listed with it.
type Notes struct {
	// Count and Interval cap the notes: at most Count per Interval.
	Count    int  `yaml:"count"`
	Interval Span `yaml:"interval"`
	// Repeat is the note that a group fired again inside its cooldown:
	// {cooldown}, {briefs} (one line per new item), {earlier} (a link to the
	// group's last report).
	Repeat string `yaml:"repeat"`
	// Skip is the note that an item is out of scope: {reason}, {scope}.
	Skip string `yaml:"skip"`
}

// Knowledge configures where runs keep what they learn.
type Knowledge struct {
	// Key names the file of a group: a template of {group}, {source} and
	// {labels.<name>}.
	Key string `yaml:"key"`
	// Dir is the directory of the files. Default: the pipeline's directory
	// under the state directory.
	Dir string `yaml:"dir"`
	// ReadOnly makes the runs read the files and never write them, for a
	// directory another tool keeps. Required with Dir.
	ReadOnly *bool `yaml:"read_only"`
}

// Stage configures one session of a job. It runs on review.claude's CLI
// and login, with its own model, limits, environment and tools.
type Stage struct {
	// Skills are the skills (of review.skills_dir) the session reads.
	Skills       []string `yaml:"skills"`
	Model        string   `yaml:"model"`
	Effort       string   `yaml:"effort"`
	Timeout      Span     `yaml:"timeout"`
	MaxBudgetUSD float64  `yaml:"max_budget_usd"`
	// Env is passed to the session and the scripts it runs; review.claude.env
	// is not.
	Env map[string]string `yaml:"env"`
	// Tools are the MCP tools the session may call, by exact name, each with
	// the rules for its arguments in ToolArgs.
	Tools    []string              `yaml:"tools"`
	ToolArgs map[string]guard.Args `yaml:"tool_args"`
	// MaxCalls caps calls of a tool in one session.
	MaxCalls map[string]int `yaml:"max_calls"`
}

// Delivery configures the delivery session: a Stage whose tools find where
// to write, and one write tool that writes the text vidan gives it.
type Delivery struct {
	Stage `yaml:",inline"`
	// WriteTool is the one tool of Tools that writes. Its text argument's
	// value is exactly {message}; {ref} may give where to write.
	WriteTool string `yaml:"write_tool"`
	// MessageCap is the longest text delivered, in characters; a longer
	// report is cut, saying so. Default 4000.
	MessageCap int `yaml:"message_cap"`
	// Title is the line vidan puts above the investigation's overview, when
	// the investigation found the item's message: {labels.<name>} (of the
	// group's first item; "unknown" when it lacks the label) and {link}.
	// TitleMissing replaces it when it did not: {labels.<name>} and {url}
	// (the item's own link). Empty: no line.
	Title        string `yaml:"title"`
	TitleMissing string `yaml:"title_missing"`
	// Link builds {link} from what the investigation found.
	Link *DeliveryLink `yaml:"link"`
	// Thread makes every post a reply in the thread of the item's own
	// message: the overview replies to the message the investigation found
	// (its reference, checked as Link checks it), and nothing is posted when
	// it found none. The write tool's argument pinned to {ref} is then never
	// dropped, so nothing becomes a new message in the channel.
	Thread bool `yaml:"thread"`
	// Find is the session that finds the item's own message for a note in
	// thread mode (a note has no investigation to find it): its tools read,
	// one of them the link's tool, and it returns the message's reference,
	// checked as Link checks it. Without it a note in thread mode is not
	// posted.
	Find *Stage `yaml:"find"`
}

// DeliveryLink builds the link to an item's message from the reference the
// investigation returns, which counts only if a result of the
// investigation's read tool Tool holds it.
type DeliveryLink struct {
	Tool string `yaml:"tool"`
	// URL is the link: an https URL template of {ref} and {ref_digits} (the
	// reference without its dots).
	URL string `yaml:"url"`
}

// Pipeline defaults.
const (
	defaultSourceEvery     = Span(30 * time.Second)
	defaultSourceTimeout   = Span(10 * time.Second)
	minSourceEvery         = Span(5 * time.Second)
	defaultCooldown        = Span(30 * time.Minute)
	defaultNotesCount      = 20
	defaultNotesInterval   = Span(24 * time.Hour)
	defaultMessageCap      = 4000
	maxMessageCap          = 5000
	defaultShadowMaxUsage  = 0.8
	DefaultMaxConcurrent   = 2
	maxMaxConcurrent       = 8
	DefaultRepeatNote      = "Fired again within {cooldown}; not investigated again.\n{briefs}\nEarlier: {earlier}"
	DefaultSkipNote        = "Not investigated: {reason}. Investigated: {scope}."
	deliverOff, deliverDry = "off", "dry"
	deliverOn              = "on"
)

var (
	sourceName   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	pipelineName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)
	verdictName  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`)
	varName      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	labelName    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)
	hostName     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	branchName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	templateVar  = regexp.MustCompile(`\{[a-z_][a-z0-9_.]*\}`)
	knowledgeVar = regexp.MustCompile(`^\{(group|source|labels\.[A-Za-z0-9_.-]{1,63})\}$`)
)

// notifyFixed are the notification kinds every pipeline may list besides its
// verdicts; with fix, they cannot be verdicts.
var notifyFixed = []string{"failed", "unknown", "answered"}
var reservedVerdicts = []string{"failed", "unknown", "answered", "fix", "halted", "blocked"}

// resolvePipelinePaths makes the sources' executables and the knowledge
// directories absolute, as Load does for the other paths.
func (c *Config) resolvePipelinePaths(base string) error {
	for name, s := range c.Sources {
		if len(s.Exec) == 0 || !(strings.Contains(s.Exec[0], "/") || strings.HasPrefix(s.Exec[0], "~")) {
			continue // validate says what is wrong
		}
		abs, err := ResolvePath(s.Exec[0], base)
		if err != nil {
			return fmt.Errorf("sources[%s].exec[0]: %w", name, err)
		}
		s.Exec = append([]string{abs}, s.Exec[1:]...)
		c.Sources[name] = s
	}
	for i := range c.Pipelines {
		if f := c.Pipelines[i].Fix; f != nil {
			if err := f.resolve(base); err != nil {
				return fmt.Errorf("pipelines[%d].fix.%w", i, err)
			}
		}
		k := c.Pipelines[i].Knowledge
		if k == nil || k.Dir == "" {
			continue
		}
		abs, err := ResolvePath(k.Dir, base)
		if err != nil {
			return fmt.Errorf("pipelines[%d].knowledge.dir: %w", i, err)
		}
		k.Dir = abs
	}
	return nil
}

// pipelineDefaults fills the defaults of sources and pipelines.
func (c *Config) pipelineDefaults() {
	for name, s := range c.Sources {
		if s.Every == 0 {
			s.Every = defaultSourceEvery
		}
		if s.Timeout == 0 {
			s.Timeout = defaultSourceTimeout
		}
		c.Sources[name] = s
	}
	if c.MaxConcurrentRuns == 0 {
		c.MaxConcurrentRuns = DefaultMaxConcurrent
	}
	for i := range c.Pipelines {
		p := &c.Pipelines[i]
		if p.Fix != nil {
			p.Fix.defaults()
		}
		for _, rules := range [][]LabelRule{p.Match, p.Only} {
			for j := range rules {
				switch {
				case rules[j].Name != "":
				case len(rules[j].Labels) > 0:
					rules[j].Name = rules[j].Labels[0]
				case len(rules[j].Tags) > 0:
					rules[j].Name = "matching"
				}
			}
		}
		if p.Cooldown == 0 {
			p.Cooldown = defaultCooldown
		}
		if p.MaxAge == 0 {
			p.MaxAge = p.Cooldown
		}
		if p.MaxQueueAge == 0 {
			p.MaxQueueAge = p.Cooldown
		}
		if p.Notes.Count == 0 {
			p.Notes.Count = defaultNotesCount
		}
		if p.Notes.Interval == 0 {
			p.Notes.Interval = defaultNotesInterval
		}
		if p.Notes.Repeat == "" {
			p.Notes.Repeat = DefaultRepeatNote
		}
		if p.Notes.Skip == "" {
			p.Notes.Skip = DefaultSkipNote
		}
		if p.Notify == nil {
			p.Notify = slices.Clone(notifyFixed)
		}
		if p.ShadowMaxUtilization == nil {
			v := defaultShadowMaxUsage
			p.ShadowMaxUtilization = &v
		}
		if p.Delivery.MessageCap == 0 {
			p.Delivery.MessageCap = defaultMessageCap
		}
	}
}

// validatePipelines checks sources and pipelines, and what they need of the
// rest of the configuration.
func (c Config) validatePipelines() []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	used := map[string]bool{}
	for _, p := range c.Pipelines {
		used[p.Source] = true
	}
	for _, name := range sortedSourceNames(c.Sources) {
		s := c.Sources[name]
		at := "sources[" + name + "]"
		if !sourceName.MatchString(name) {
			add("%s: the name may hold only a-z, 0-9, '_' and '-' (at most 40), and no '/'", at)
		}
		switch {
		case len(s.Exec) == 0:
			add("%s.exec is required", at)
		case !strings.HasPrefix(s.Exec[0], "/"):
			add("%s.exec[0] %q is not a path: give the executable's path, e.g. /usr/bin/python3 or ~/sources/x.py", at, s.Exec[0])
		}
		if s.Every < minSourceEvery {
			add("%s.every %s is below %s", at, s.Every, minSourceEvery)
		}
		if s.Timeout < Span(time.Second) || s.Timeout >= s.Every {
			add("%s.timeout %s must be at least 1s and shorter than every (%s)", at, s.Timeout, s.Every)
		}
		errs = append(errs, validateEnv(at+".env", s.Env)...)
		for i, k := range s.PassEnv {
			switch {
			case !envName.MatchString(k):
				add("%s.pass_env[%d]: %q is not a variable name", at, i, k)
			case reservedEnv[k] || strings.HasPrefix(k, "VIDAN_"):
				add("%s.pass_env[%d]: %s is set by vidan", at, i, k)
			case s.Env[k] != "":
				add("%s.pass_env[%d]: %s is also in env", at, i, k)
			}
		}
		if !used[name] {
			add("%s is used by no pipeline", at)
		}
	}
	if len(c.Pipelines) > 0 {
		if c.Review.Claude == nil {
			add("pipelines need review.claude: the CLI and the login their sessions run on")
		}
		if c.Review.SkillsDir == "" {
			add("pipelines need review.skills_dir: the skills their sessions read")
		}
	}
	if c.MaxConcurrentRuns < 1 || c.MaxConcurrentRuns > maxMaxConcurrent {
		add("max_concurrent_runs %d must be between 1 and %d", c.MaxConcurrentRuns, maxMaxConcurrent)
	}
	var readTools []string
	if c.Review.Claude != nil {
		readTools = append(readTools, c.Review.Claude.AllowedTools...)
	}
	for _, p := range c.Pipelines {
		readTools = append(readTools, p.Investigate.Tools...)
	}
	names := map[string]bool{}
	for i, p := range c.Pipelines {
		at := fmt.Sprintf("pipelines[%d]", i)
		if p.Name != "" {
			at = "pipelines[" + p.Name + "]"
		}
		switch {
		case !pipelineName.MatchString(p.Name):
			add("%s: name %q may hold only a-z, 0-9 and '-' (at most 20)", at, p.Name)
		case names[p.Name]:
			add("%s is listed twice", at)
		}
		names[p.Name] = true
		if src, ok := c.Sources[p.Source]; !ok {
			add("%s.source %q is not one of sources", at, p.Source)
		} else if p.MaxAge < 2*src.Every {
			// A pause between polls longer than max_age is a gap, after which
			// old items are recorded as seen instead of decided.
			add("%s.max_age %s is shorter than twice its source's every (%s): every pause between polls would count as a gap", at, p.MaxAge, src.Every)
		}
		if p.Fix != nil {
			errs = append(errs, p.validateFix(at+".fix")...)
			if !fixEnabled {
				add("%s.fix: fix stages come with a later version of vidan", at)
			}
		}
		errs = append(errs, validateRules(at+".match", p.Match, false, nil)...)
		// A skip note names the only rules and their values.
		errs = append(errs, validateRules(at+".only", p.Only, true, p.Forbidden)...)
		if p.Cooldown < Span(time.Minute) {
			add("%s.cooldown %s is below 1m", at, p.Cooldown)
		}
		if p.MaxAge < Span(time.Minute) || p.MaxQueueAge < Span(time.Minute) {
			add("%s.max_age and max_queue_age must be at least 1m", at)
		}
		if p.Settle < 0 || p.Settle > Span(24*time.Hour) {
			add("%s.settle %s must be between 0 and 24h", at, p.Settle)
		}
		if p.IgnoreOlder != 0 && (p.IgnoreOlder < Span(time.Minute) || p.IgnoreOlder <= p.Settle) {
			add("%s.ignore_older %s must be at least 1m and longer than settle (%s)", at, p.IgnoreOlder, p.Settle)
		}
		if w := p.Window; w.Before < 0 || w.After < 0 || w.Max != 0 && w.Max < Span(time.Minute) {
			add("%s.window: before and after may not be negative, and max is at least 1m", at)
		}
		if !slices.Contains([]string{deliverOff, deliverDry, deliverOn}, p.Deliver) {
			add("%s.deliver %q: use off, dry or on (there is no default)", at, p.Deliver)
		}
		if p.Budget.Count < 1 || p.Budget.Interval <= 0 {
			add("%s.budget needs a positive count and an interval: every job spends money", at)
		}
		if p.Notes.Count < 1 || p.Notes.Interval <= 0 {
			add("%s.notes needs a positive count and an interval", at)
		}
		for field, tt := range map[string]struct {
			text string
			vars []string
		}{"repeat": {p.Notes.Repeat, []string{"cooldown", "briefs", "earlier"}}, "skip": {p.Notes.Skip, []string{"reason", "scope"}}} {
			errs = append(errs, validateTemplate(at+".notes."+field, tt.text, tt.vars, p.Forbidden)...)
		}
		if len(p.Verdicts) == 0 {
			add("%s.verdicts lists none: the verdicts an investigation may give, with a symbol each", at)
		}
		for _, v := range sortedKeys(p.Verdicts) {
			switch {
			case !verdictName.MatchString(v):
				add("%s.verdicts: %q may hold only a-z, 0-9 and '_' (at most 20)", at, v)
			case slices.Contains(reservedVerdicts, v):
				add("%s.verdicts: %q is a kind vidan uses itself", at, v)
			case !event.NotificationName.MatchString(p.Name + "." + v):
				add("%s.verdicts: the notification kind %s.%s is over 40 characters", at, p.Name, v)
			}
		}
		for _, n := range p.Notify {
			if _, verdict := p.Verdicts[n]; !verdict && !slices.Contains(notifyFixed, n) && !(n == "fix" && p.Fix != nil) {
				add("%s.notify: %q is neither failed, unknown, answered, fix (with a fix block) nor one of the verdicts", at, n)
			}
		}
		if k := p.Knowledge; k != nil {
			errs = append(errs, validateKnowledgeKey(at+".knowledge.key", k.Key)...)
			if k.Dir != "" && k.ReadOnly == nil {
				add("%s.knowledge.read_only is required with knowledge.dir: say whether runs may write there", at)
			}
		}
		for _, k := range sortedKeys(p.Vars) {
			if !varName.MatchString(k) {
				add("%s.vars: %q is not a name (a-z, 0-9, '_')", at, k)
			}
		}
		for j, re := range p.Redact {
			if _, err := regexp.Compile(re); err != nil {
				add("%s.redact[%d]: %v", at, j, err)
			}
		}
		for j, h := range p.LinkHosts {
			if !hostName.MatchString(h) {
				add("%s.link_hosts[%d]: %q is not a lower-case host name", at, j, h)
			}
		}
		for j, w := range p.Forbidden {
			if strings.TrimSpace(w) == "" {
				add("%s.forbidden[%d] is empty", at, j)
			}
		}
		for _, r := range p.Repos {
			repo, ok := c.GitHub.Repos[r]
			switch {
			case !ok:
				add("%s.repos: %s is not one of github.repos", at, r)
			case repo.LocalDir == "":
				add("%s.repos: github.repos[%s].local_dir is required: the clone an investigation reads", at, r)
			case repo.Base == "":
				add("%s.repos: github.repos[%s].base is required: the branch an investigation reads", at, r)
			}
		}
		if u := p.ShadowMaxUtilization; u != nil && (*u <= 0 || *u > 1) {
			add("%s.shadow_max_utilization %v must be above 0 and at most 1", at, *u)
		}
		errs = append(errs, p.Investigate.validate(at+".investigate", nil)...)
		errs = append(errs, p.validateDelivery(at+".delivery", readTools)...)
	}
	for _, name := range c.GitHub.RepoNames() {
		if b := c.GitHub.Repos[name].Base; b != "" && !validBranch(b) {
			add("github.repos[%s].base %q is not a branch name", name, b)
		}
	}
	return errs
}

// validate checks a stage; placeholders are the ones its tools' rules may use.
func (s Stage) validate(at string, placeholders []string) []error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if len(s.Skills) == 0 {
		add("%s.skills lists none: the skills the session reads", at)
	}
	seenSkill := map[string]bool{}
	for i, skill := range s.Skills {
		switch {
		case strings.TrimSpace(skill) == "":
			add("%s.skills[%d] is empty", at, i)
		case seenSkill[skill]:
			add("%s.skills[%d]: %q is listed twice", at, i, skill)
		}
		seenSkill[skill] = true
	}
	if strings.TrimSpace(s.Model) == "" {
		add("%s.model is required", at)
	}
	if s.Effort != "" && !slices.Contains(Efforts, s.Effort) {
		add("%s.effort %q is not one of %s", at, s.Effort, strings.Join(Efforts, ", "))
	}
	if s.Timeout <= 0 {
		add("%s.timeout is required", at)
	}
	if s.MaxBudgetUSD <= 0 {
		add("%s.max_budget_usd is required and must be positive", at)
	}
	errs = append(errs, validateEnv(at+".env", s.Env)...)
	seen := map[string]bool{}
	for i, t := range s.Tools {
		switch {
		case !mcpTool.MatchString(t):
			add("%s.tools[%d]: %q is not an MCP tool's exact name (mcp__<server>__<tool>)", at, i, t)
		case seen[t]:
			add("%s.tools[%d]: %s is listed twice", at, i, t)
		case s.ToolArgs[t] == nil:
			add("%s.tool_args has no rules for %s: list every argument it may get", at, t)
		}
		seen[t] = true
	}
	for _, t := range sortedArgKeys(s.ToolArgs) {
		if !seen[t] {
			add("%s.tool_args: %s is not in tools", at, t)
		} else if err := s.ToolArgs[t].Validate(placeholders...); err != nil {
			add("%s.tool_args[%s]: %v", at, t, err)
		}
	}
	for _, t := range sortedIntKeys(s.MaxCalls) {
		if !seen[t] {
			add("%s.max_calls: %s is not in tools", at, t)
		} else if s.MaxCalls[t] < 1 {
			add("%s.max_calls[%s] must be at least 1", at, t)
		}
	}
	return errs
}

// validateDelivery checks the delivery stage: only its write tool's rules
// may use {message} and {ref}, and that tool writes nowhere else.
func (p Pipeline) validateDelivery(at string, readTools []string) []error {
	d := p.Delivery
	// The stage without its write tool: its read tools, whose rules may use
	// no placeholder. The write tool is checked below.
	read := d.Stage
	read.Tools = slices.DeleteFunc(slices.Clone(d.Tools), func(t string) bool { return t == d.WriteTool })
	read.ToolArgs = map[string]guard.Args{}
	for t, a := range d.ToolArgs {
		if t != d.WriteTool {
			read.ToolArgs[t] = a
		}
	}
	read.MaxCalls = map[string]int{}
	for t, n := range d.MaxCalls {
		if t != d.WriteTool {
			read.MaxCalls[t] = n
		}
	}
	errs := read.validate(at, nil)
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if d.WriteTool == "" {
		add("%s.write_tool is required: the one tool that writes", at)
		return errs
	}
	if !slices.Contains(d.Tools, d.WriteTool) {
		add("%s.write_tool %s is not in tools", at, d.WriteTool)
		return errs
	}
	if d.ToolArgs[d.WriteTool] == nil {
		add("%s.tool_args has no rules for the write tool %s", at, d.WriteTool)
		return errs
	}
	if slices.Contains(readTools, d.WriteTool) {
		add("%s.write_tool %s is also a tool of an investigation or a review: only a delivery may write", at, d.WriteTool)
	}
	args := d.ToolArgs[d.WriteTool]
	if err := args.Validate("message", "ref"); err != nil {
		add("%s.tool_args[%s]: %v", at, d.WriteTool, err)
	}
	text := false
	for _, k := range sortedGuardKeys(args) {
		a := args[k]
		if a.Type != "" {
			add("%s.tool_args[%s].%s: a write tool's argument may not be a %s the model sets; leave it out", at, d.WriteTool, k, a.Type)
		}
		if a.Value != nil && *a.Value == "{message}" && a.Required {
			text = true
		}
		if a.Value != nil {
			if w, found := outbound.Forbidden(*a.Value, p.Forbidden...); found {
				add("%s.tool_args[%s].%s holds %q, which vidan never writes", at, d.WriteTool, k, w)
			}
		}
	}
	if !text {
		add("%s.tool_args[%s]: one required argument's value must be exactly {message}: the text vidan gives", at, d.WriteTool)
	}
	// A rule that lets the model choose (a match) would be chosen by a model
	// that has just read text an alert can steer.
	for _, k := range sortedGuardKeys(args) {
		if a := args[k]; a.Value == nil || !a.Required {
			add("%s.tool_args[%s].%s: every argument of a write tool is a required value; vidan sets them all", at, d.WriteTool, k)
		}
	}
	labelVars := func(text string) []string {
		vars := []string{}
		for _, v := range templateVar.FindAllString(text, -1) {
			if name, ok := strings.CutPrefix(strings.Trim(v, "{}"), "labels."); ok && labelName.MatchString(name) {
				vars = append(vars, "labels."+name)
			}
		}
		return vars
	}
	if d.Title != "" {
		errs = append(errs, validateTemplate(at+".title", d.Title, append(labelVars(d.Title), "link"), p.Forbidden)...)
		if strings.Contains(d.Title, "{link}") && d.Link == nil {
			add("%s.title uses {link}, which needs delivery.link", at)
		}
	}
	if d.TitleMissing != "" {
		errs = append(errs, validateTemplate(at+".title_missing", d.TitleMissing, append(labelVars(d.TitleMissing), "url"), p.Forbidden)...)
	}
	if l := d.Link; l != nil {
		if !slices.Contains(p.Investigate.Tools, l.Tool) {
			add("%s.link.tool %q is not one of the investigation's tools", at, l.Tool)
		}
		errs = append(errs, validateTemplate(at+".link.url", l.URL, []string{"ref", "ref_digits"}, p.Forbidden)...)
		if !strings.HasPrefix(l.URL, "https://") {
			add("%s.link.url %q is not an https URL", at, l.URL)
		}
	}
	if d.Thread {
		if d.Link == nil {
			add("%s.thread needs delivery.link: the reference of the item's message is checked as the link's", at)
		}
		pinned := false
		for _, a := range args {
			if a.Value != nil && *a.Value == "{ref}" && a.Required {
				pinned = true
			}
		}
		if !pinned {
			add("%s.thread needs one required argument of the write tool whose value is exactly {ref}: the thread", at)
		}
	}
	if f := d.Find; f != nil {
		errs = append(errs, f.validate(at+".find", nil)...)
		if !d.Thread {
			add("%s.find is for thread mode only (thread: true)", at)
		}
		if d.Link != nil && !slices.Contains(f.Tools, d.Link.Tool) {
			add("%s.find.tools does not list the link's tool %s: the message's reference is checked in its results", at, d.Link.Tool)
		}
		if slices.Contains(f.Tools, d.WriteTool) {
			add("%s.find.tools lists the write tool %s: only the delivery writes", at, d.WriteTool)
		}
	}
	if n, ok := d.MaxCalls[d.WriteTool]; ok && n != 1 {
		add("%s.max_calls[%s]: the write tool runs once", at, d.WriteTool)
	}
	if d.MessageCap < 100 || d.MessageCap > maxMessageCap {
		add("%s.message_cap %d must be between 100 and %d", at, d.MessageCap, maxMessageCap)
	}
	return errs
}

// validateTemplate checks a note's template: only the placeholders vars, and
// no forbidden word.
func validateTemplate(at, text string, vars, forbidden []string) []error {
	var errs []error
	for _, v := range templateVar.FindAllString(text, -1) {
		if !slices.Contains(vars, strings.Trim(v, "{}")) {
			errs = append(errs, fmt.Errorf("%s: %s is not one of its placeholders ({%s})", at, v, strings.Join(vars, "}, {")))
		}
	}
	if w, found := outbound.Forbidden(text, forbidden...); found {
		errs = append(errs, fmt.Errorf("%s holds %q, which vidan never writes", at, w))
	}
	return errs
}

// validateKnowledgeKey checks a knowledge key's template: literal parts of
// [A-Za-z0-9_.-] and the placeholders {group}, {source}, {labels.<name>}.
func validateKnowledgeKey(at, key string) []error {
	if key == "" {
		return []error{fmt.Errorf("%s is required", at)}
	}
	rest := templateVar.ReplaceAllStringFunc(key, func(v string) string {
		if knowledgeVar.MatchString(v) {
			return ""
		}
		return "\x00"
	})
	if strings.Contains(rest, "\x00") {
		return []error{fmt.Errorf("%s %q: use {group}, {source} or {labels.<name>}", at, key)}
	}
	if rest != "" && !regexp.MustCompile(`^[A-Za-z0-9_.-]+$`).MatchString(rest) {
		return []error{fmt.Errorf("%s %q: its literal parts may hold only A-Z, a-z, 0-9, '_', '.' and '-'", at, key)}
	}
	return nil
}

// validateRules checks label and tag rules; for rules a note shows, also
// that no name, value or tag holds vidan's name or one of forbidden.
func validateRules(at string, rules []LabelRule, shown bool, forbidden []string) []error {
	var errs []error
	for i, r := range rules {
		kinds := 0
		for _, set := range []bool{len(r.Labels) > 0 || len(r.Values) > 0, len(r.Tags) > 0, len(r.ExcludeTags) > 0} {
			if set {
				kinds++
			}
		}
		switch {
		case kinds != 1:
			errs = append(errs, fmt.Errorf("%s[%d] needs labels and values, tags, or exclude_tags: one of the three", at, i))
		case len(r.Labels) > 0 != (len(r.Values) > 0):
			errs = append(errs, fmt.Errorf("%s[%d] needs labels and values", at, i))
		}
		for j, t := range append(slices.Clone(r.Tags), r.ExcludeTags...) {
			if strings.TrimSpace(t) == "" || t != strings.TrimSpace(t) {
				errs = append(errs, fmt.Errorf("%s[%d]: tag %d is empty or has spaces around it", at, i, j))
			}
		}
		if r.Name != "" && !labelName.MatchString(r.Name) {
			errs = append(errs, fmt.Errorf("%s[%d]: name %q may hold only A-Z, a-z, 0-9, '_', '.' and '-' (at most 63)", at, i, r.Name))
		}
		if shown {
			for _, text := range append(append(append([]string{r.Name}, r.Values...), r.Tags...), r.ExcludeTags...) {
				if w, found := outbound.Forbidden(text, forbidden...); found {
					errs = append(errs, fmt.Errorf("%s[%d] holds %q, which vidan never writes", at, i, w))
				}
			}
		}
		for _, l := range r.Labels {
			if !labelName.MatchString(l) {
				errs = append(errs, fmt.Errorf("%s[%d]: %q is not a label name", at, i, l))
			}
		}
	}
	return errs
}

// validateEnv checks environment variables a session or a source gets.
func validateEnv(at string, env map[string]string) []error {
	var errs []error
	for _, k := range sortedKeys(env) {
		switch {
		case !envName.MatchString(k):
			errs = append(errs, fmt.Errorf("%s: %q is not a variable name", at, k))
		case reservedEnv[k] || strings.HasPrefix(k, "VIDAN_"):
			errs = append(errs, fmt.Errorf("%s: %s is set by vidan", at, k))
		}
	}
	return errs
}

// validBranch accepts a branch name git and a command line both take as it
// is: no leading '-', no "..", "//", "@{", trailing '/' or ".lock".
func validBranch(b string) bool {
	return branchName.MatchString(b) && !strings.Contains(b, "..") && !strings.Contains(b, "//") &&
		!strings.Contains(b, "@{") && !strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock")
}

func sortedSourceNames(m map[string]Source) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedIntKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedGuardKeys(a guard.Args) []string {
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
