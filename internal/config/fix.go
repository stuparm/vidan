package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/outbound"
)

// fixEnabled: a pipeline's fix block is accepted (the fix lane runs it);
// tests turn it off to see the refusal a build without the lane gave.
var fixEnabled = true

// Fix configures a pipeline's fixes: after a triage was delivered and passes
// the gate, a session fixes the code in the job's worktree, inside the CLI's
// sandbox; a review and one rework follow for the fix types listed; vidan
// commits, and with publish on pushes the branch. A person opens the pull
// request from the link the fix line gives.
type Fix struct {
	// Repo is the repository fixes go to: one of the pipeline's repos.
	Repo string `yaml:"repo"`
	// Publish is off (the fix is kept as a patch and the would-be pull
	// request as text; nothing is pushed) or on (the branch is pushed). No
	// default, like deliver.
	Publish string `yaml:"publish"`
	// Gate says which triages get a fix run: confidence (any but low).
	Gate string `yaml:"gate"`
	// Branch is the branch's name: literal text, {labels.<name>} and
	// {group}, each optionally |kebab, and {occurred|<Go time layout>} (the
	// group's earliest item, UTC).
	Branch string `yaml:"branch"`
	// Commands are the programs the fix sessions may run besides their
	// skills' scripts, each an absolute program path ("~/" expanded) and
	// fixed words: [~/go/bin/go, test]. The sandbox decides what they reach.
	Commands [][]string `yaml:"commands"`
	// AllowRead are paths under the home directory the sandbox may read
	// (a toolchain's install); AllowedDomains the hosts it may reach.
	AllowRead      []string `yaml:"allow_read"`
	AllowedDomains []string `yaml:"allowed_domains"`
	// SensitivePaths are paths a fix may not change without a person (CI,
	// build, dependencies), as globs where ** spans directories; such a fix
	// is kept, not pushed. SensitiveLines are expressions an added line may
	// not match.
	SensitivePaths []string `yaml:"sensitive_paths"`
	SensitiveLines []string `yaml:"sensitive_lines"`
	// Author is the commits' author and committer.
	Author FixAuthor `yaml:"author"`
	// Trailer ends every commit message.
	Trailer string `yaml:"trailer"`
	// ReviewTypes are the fix types that get a review (and one rework).
	ReviewTypes []string `yaml:"review_types"`
	// PR is the pull request's text vidan prepares.
	PR FixPR `yaml:"pr"`
	// Lines are the fix line's texts, posted where the triage was.
	Lines FixLines `yaml:"lines"`
	// Stages are the sessions: fix, and review with rework (both or none).
	Stages FixStages `yaml:"stages"`
}

// FixAuthor names a commit's author.
type FixAuthor struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

// FixPR is a pull request's text: Footer ends the body ({alert}: the item's
// message, {report}: the triage as delivered); NotReviewed and OpenPoints
// ({points}) are notes added when the review did not run or did not end
// clean.
type FixPR struct {
	Footer      string   `yaml:"footer"`
	NotReviewed string   `yaml:"not_reviewed"`
	OpenPoints  string   `yaml:"open_points"`
	LinkHosts   []string `yaml:"link_hosts"`
}

// FixLines are the fix line's texts: Pushed ({title}, {url}: where a person
// opens the pull request, {branch}), Exists ({number}, {title}, {url}: a
// pull request there already), None ({reason}).
type FixLines struct {
	Pushed string `yaml:"pushed"`
	Exists string `yaml:"exists"`
	None   string `yaml:"none"`
}

// FixStages are the fix sessions. They call no MCP tool.
type FixStages struct {
	Fix    Stage  `yaml:"fix"`
	Review *Stage `yaml:"review"`
	Rework *Stage `yaml:"rework"`
}

// Fix defaults.
const (
	defaultFixPushed   = "🔧 Fix pushed to `{branch}`: [open the pull request]({url})"
	defaultFixExists   = "🔧 A fix pull request exists: [#{number} {title}]({url})"
	defaultFixNone     = "🔧 No fix: {reason}"
	defaultNotReviewed = "_This fix was not reviewed._"
	defaultOpenPoints  = "_A review raised points the rework did not settle:_\n{points}"
)

var (
	branchToken   = regexp.MustCompile(`\{([a-z_][a-z0-9_.]*)(\|[^{}]*)?\}`)
	branchLiteral = regexp.MustCompile(`^[A-Za-z0-9._/-]*$`)
	cacheVar      = regexp.MustCompile(`\{[a-z_]+\}`)
	layoutLiteral = regexp.MustCompile(`^[a-z._/-]*$`)
)

// fixDefaults fills a fix block's defaults.
func (f *Fix) defaults() {
	if f.Gate == "" {
		f.Gate = "confidence"
	}
	switch {
	case f.Stages.Review == nil:
		f.ReviewTypes = nil // no review stage: nothing is reviewed
	case f.ReviewTypes == nil:
		f.ReviewTypes = []string{"code bug"}
	}
	if f.SensitiveLines == nil {
		f.SensitiveLines = []string{`^\s*//go:generate\b`}
	}
	for _, d := range []struct {
		field *string
		value string
	}{{&f.Lines.Pushed, defaultFixPushed}, {&f.Lines.Exists, defaultFixExists}, {&f.Lines.None, defaultFixNone},
		{&f.PR.NotReviewed, defaultNotReviewed}, {&f.PR.OpenPoints, defaultOpenPoints}} {
		if *d.field == "" {
			*d.field = d.value
		}
	}
}

// resolve expands the programs' and the read paths' "~/".
func (f *Fix) resolve(base string) error {
	for i, c := range f.Commands {
		if len(c) == 0 || !strings.HasPrefix(c[0], "~/") {
			continue
		}
		abs, err := ResolvePath(c[0], base)
		if err != nil {
			return fmt.Errorf("commands[%d]: %w", i, err)
		}
		f.Commands[i] = append([]string{abs}, c[1:]...)
	}
	for i, p := range f.AllowRead {
		abs, err := ResolvePath(p, base)
		if err != nil {
			return fmt.Errorf("allow_read[%d]: %w", i, err)
		}
		f.AllowRead[i] = abs
	}
	return nil
}

// validateFix checks the pipeline's fix block.
func (p Pipeline) validateFix(at string) []error {
	f := p.Fix
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !slices.Contains(p.Repos, f.Repo) {
		add("%s.repo %q is not one of the pipeline's repos", at, f.Repo)
	}
	if f.Publish != "off" && f.Publish != "on" {
		add("%s.publish %q: use off or on", at, f.Publish)
	}
	if f.Gate != "confidence" {
		add("%s.gate %q: use confidence", at, f.Gate)
	}
	errs = append(errs, validateBranchTemplate(at+".branch", f.Branch, p.Forbidden)...)
	if len(f.Commands) == 0 {
		add("%s.commands lists none: a fix that cannot build or test is not checked", at)
	}
	for i, c := range f.Commands {
		if err := guard.CheckCommand(c); err != nil {
			add("%s.commands[%d]: %v", at, i, err)
		}
	}
	for i, r := range f.AllowRead {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r || r == "/" {
			add("%s.allow_read[%d] %q is not an absolute, clean path below /", at, i, r)
		}
	}
	for i, d := range f.AllowedDomains {
		if !hostName.MatchString(d) {
			add("%s.allowed_domains[%d]: %q is not a lower-case host name", at, i, d)
		}
	}
	for i, g := range f.SensitivePaths {
		if strings.TrimSpace(g) == "" || strings.HasPrefix(g, "/") || slices.Contains(strings.Split(g, "/"), "..") {
			add("%s.sensitive_paths[%d] %q is not a repository path", at, i, g)
		}
	}
	for i, e := range f.SensitiveLines {
		if _, err := regexp.Compile(e); err != nil {
			add("%s.sensitive_lines[%d]: %v", at, i, err)
		}
	}
	if strings.TrimSpace(f.Author.Name) == "" || !strings.Contains(f.Author.Email, "@") {
		add("%s.author needs a name and an email", at)
	}
	for _, t := range []struct{ field, text string }{{"author.name", f.Author.Name}, {"author.email", f.Author.Email}, {"trailer", f.Trailer}} {
		errs = append(errs, validateTemplate(at+"."+t.field, t.text, nil, p.Forbidden)...)
	}
	for _, t := range []struct {
		field, text string
		vars        []string
	}{
		{"pr.footer", f.PR.Footer, []string{"alert", "report"}},
		{"pr.not_reviewed", f.PR.NotReviewed, nil},
		{"pr.open_points", f.PR.OpenPoints, []string{"points"}},
		{"lines.pushed", f.Lines.Pushed, []string{"title", "url", "branch"}},
		{"lines.exists", f.Lines.Exists, []string{"number", "title", "url"}},
		{"lines.none", f.Lines.None, []string{"reason"}},
	} {
		errs = append(errs, validateTemplate(at+"."+t.field, t.text, t.vars, p.Forbidden)...)
	}
	for i, h := range f.PR.LinkHosts {
		if !hostName.MatchString(h) {
			add("%s.pr.link_hosts[%d]: %q is not a lower-case host name", at, i, h)
		}
	}
	if (f.Stages.Review == nil) != (f.Stages.Rework == nil) {
		add("%s.stages: review and rework come together, or neither", at)
	}
	for _, st := range []struct {
		name  string
		stage *Stage
	}{{"fix", &f.Stages.Fix}, {"review", f.Stages.Review}, {"rework", f.Stages.Rework}} {
		if st.stage == nil {
			continue
		}
		sat := at + ".stages." + st.name
		errs = append(errs, st.stage.validate(sat, nil)...)
		if len(st.stage.Tools) > 0 {
			add("%s.tools: a fix session calls no MCP tool", sat)
		}
		for _, k := range sortedKeys(st.stage.Env) {
			for _, v := range cacheVar.FindAllString(st.stage.Env[k], -1) {
				if v != "{cache}" {
					add("%s.env.%s: %s is not a placeholder here ({cache}: the run's own cache directory)", sat, k, v)
				}
			}
		}
	}
	return errs
}

// validateBranchTemplate checks a branch template: tokens {labels.<name>},
// {group} (each optionally |kebab) and {occurred|<layout>}, and literal
// parts a branch name may hold.
func validateBranchTemplate(at, tmpl string, forbidden []string) []error {
	var errs []error
	if strings.TrimSpace(tmpl) == "" {
		return []error{fmt.Errorf("%s is required", at)}
	}
	for _, m := range branchToken.FindAllStringSubmatch(tmpl, -1) {
		name, filter := m[1], strings.TrimPrefix(m[2], "|")
		switch {
		case name == "occurred":
			// Go's numeric layout parts, then literal text only: no other
			// digit, upper-case letter or "pm" (they are layout parts too).
			rest := strings.NewReplacer("2006", "", "01", "", "02", "", "06", "", "15", "", "04", "", "05", "").Replace(filter)
			if filter == "" || !layoutLiteral.MatchString(rest) || strings.Contains(rest, "pm") {
				errs = append(errs, fmt.Errorf("%s: {occurred|<layout>} needs a Go time layout of 2006, 01, 02, 06, 15, 04, 05 and the literal characters a-z . _ / -, not %q", at, filter))
			}
		case name == "group", strings.HasPrefix(name, "labels.") && labelName.MatchString(strings.TrimPrefix(name, "labels.")):
			if m[2] != "" && filter != "kebab" {
				errs = append(errs, fmt.Errorf("%s: %s: the only filter is |kebab", at, m[0]))
			}
		default:
			errs = append(errs, fmt.Errorf("%s: %s is not one of its placeholders ({labels.<name>}, {group}, {occurred|<layout>})", at, m[0]))
		}
	}
	if rest := branchToken.ReplaceAllString(tmpl, ""); !branchLiteral.MatchString(rest) || strings.HasPrefix(tmpl, "-") {
		errs = append(errs, fmt.Errorf("%s %q: its literal parts may hold only A-Z, a-z, 0-9, '.', '_', '/' and '-'", at, tmpl))
	}
	if w, found := outbound.Forbidden(tmpl, forbidden...); found {
		errs = append(errs, fmt.Errorf("%s holds %q, which vidan never writes", at, w))
	}
	return errs
}
