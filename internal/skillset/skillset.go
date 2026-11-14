// Package skillset loads review skills and builds the set of skills a
// repository is reviewed with.
//
// Skills are read from one directory, the one the configuration names. A
// skill is a directory in it that holds one SKILL.md: YAML frontmatter with a
// name and a description, then markdown. A rule is a top-level list item that
// starts with an id in brackets, "- [G1] …"; findings cite it as <skill>/G1.
package skillset

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	// FileName is the one file a skill directory holds.
	FileName = "SKILL.md"
	// MaxSkillSize and MaxSetSize keep a skill set a reasonable part of the
	// reviewer's prompt: a skill's SKILL.md, and a set's text.
	MaxSkillSize = 64 << 10
	MaxSetSize   = 256 << 10

	maxNameLen        = 64
	maxDescriptionLen = 1024
)

var (
	// skillName is the Agent Skills name: lowercase letters, digits, and
	// single hyphens between them.
	skillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	// ruleItem is a top-level list item that starts with a rule id in
	// brackets. Prose such as "- P0 breaks…" or "- HTTP2 frames…" is not a
	// rule.
	ruleItem = regexp.MustCompile(`^[-*] \[([A-Z][A-Z0-9]*[0-9])\] `)
	// yamlLine finds the line numbers in a YAML error, which count from the
	// frontmatter's first line.
	yamlLine = regexp.MustCompile(`line (\d+)`)
)

// Rule is one rule of a skill.
type Rule struct {
	ID string
	// Line is the rule's line in SKILL.md, from 1.
	Line int
}

// Skill is one skill as read from the skills directory. A skill with problems
// is kept with Err set, so that a broken skill no repository lists harms no
// one.
type Skill struct {
	Name        string
	Description string
	// Path says where SKILL.md was read, for messages.
	Path string
	// Raw is SKILL.md as read, ending in a newline.
	Raw []byte
	// SHA is the hex SHA-256 of Raw.
	SHA   string
	Rules []Rule
	// Err says why the skill cannot be used; nil when it can.
	Err error
}

// Library holds the skills of the skills directory.
type Library struct {
	// Dir is the skills directory.
	Dir    string
	skills map[string]Skill
}

// Load reads the skills in dir. Only a problem with the directory itself is
// an error; a skill's own problems are kept in its Err.
func Load(dir string) (Library, error) {
	if dir == "" {
		return Library{}, errors.New("no skills directory: set review.skills_dir")
	}
	info, err := os.Stat(dir)
	switch {
	case err != nil:
		return Library{}, fmt.Errorf("review.skills_dir: %w", err)
	case !info.IsDir():
		return Library{}, fmt.Errorf("review.skills_dir %s is not a directory", dir)
	}
	skills, err := readDir(dir)
	if err != nil {
		return Library{}, fmt.Errorf("review.skills_dir %s: %w", dir, err)
	}
	lib := Library{Dir: dir, skills: make(map[string]Skill)}
	for _, s := range skills {
		lib.skills[s.Name] = s
	}
	return lib, nil
}

// Skills returns every skill, broken ones included, sorted by name.
func (l Library) Skills() []Skill {
	out := make([]Skill, 0, len(l.skills))
	for _, s := range l.skills {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Skill returns the skill called name.
func (l Library) Skill(name string) (Skill, bool) {
	s, ok := l.skills[name]
	return s, ok
}

// Set is the skills one repository is reviewed with.
type Set struct {
	// Skills are in the order the configuration lists them.
	Skills []Skill
	// Text is exactly what the reviewer is given.
	Text string
	// Hash is the hex SHA-256 of Text.
	Hash string
}

// Set builds the set of the skills listed in names, in that order. It fails
// when a listed skill is unknown or broken; unlisted skills do not matter.
func (l Library) Set(names []string) (Set, error) {
	if len(names) == 0 {
		return Set{}, errors.New("no skills listed")
	}
	var set Set
	var errs []error
	seen := make(map[string]bool)
	for _, name := range names {
		if seen[name] {
			errs = append(errs, fmt.Errorf("skill %q is listed twice", name))
			continue
		}
		seen[name] = true
		s, ok := l.skills[name]
		switch {
		case !ok && len(l.skills) == 0:
			errs = append(errs, fmt.Errorf("unknown skill %q: %s has no skills yet", name, l.Dir))
		case !ok:
			errs = append(errs, fmt.Errorf("unknown skill %q (known: %s)", name, strings.Join(l.names(), ", ")))
		case s.Err != nil:
			errs = append(errs, fmt.Errorf("skill %q cannot be used: %w", name, s.Err))
		default:
			set.Skills = append(set.Skills, s)
		}
	}
	if len(errs) > 0 {
		return Set{}, errors.Join(errs...)
	}
	set.Text = setText(set.Skills)
	if len(set.Text) > MaxSetSize {
		return Set{}, fmt.Errorf("the skills %s are %d bytes together, over the limit of %d", strings.Join(names, ", "), len(set.Text), MaxSetSize)
	}
	sum := sha256.Sum256([]byte(set.Text))
	set.Hash = hex.EncodeToString(sum[:])
	return set, nil
}

func (l Library) names() []string {
	names := make([]string, 0, len(l.skills))
	for name := range l.skills {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// setText is the text of a set, format v1: each skill's SKILL.md between
// `<skill name="…">` and `</skill>` lines, the skills separated by an empty
// line. The format is part of the hash, which is how evals recognize a set,
// and a set's text splits back into its files.
func setText(skills []Skill) string {
	var b strings.Builder
	for i, s := range skills {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(`<skill name="` + s.Name + `">` + "\n")
		b.Write(s.Raw)
		b.WriteString("</skill>\n")
	}
	return b.String()
}

// readDir reads every skill in dir: its top-level directories, symbolic
// links to directories included. Top-level files (a README) and names that
// start with a dot are not skills.
func readDir(dir string) ([]Skill, error) {
	fsys := os.DirFS(dir)
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var skills []Skill
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name, FileName)
		isDir := e.IsDir()
		if e.Type()&fs.ModeSymlink != 0 {
			info, err := fs.Stat(fsys, name)
			if err != nil {
				skills = append(skills, Skill{Name: name, Path: path, Err: fmt.Errorf("%s: %w", path, err)})
				continue
			}
			isDir = info.IsDir()
		}
		if isDir {
			skills = append(skills, readSkill(fsys, name, path))
		}
	}
	return skills, nil
}

// readSkill reads the skill in directory dir, recording every problem.
func readSkill(fsys fs.FS, dir string, path string) Skill {
	s := Skill{Name: dir, Path: path}
	var errs []error
	fail := func() Skill {
		for i, err := range errs {
			errs[i] = fmt.Errorf("%s: %w", path, err)
		}
		s.Err = errors.Join(errs...)
		return s
	}

	if !skillName.MatchString(dir) || len(dir) > maxNameLen {
		errs = append(errs, fmt.Errorf("directory %q is not a skill name: lowercase letters, digits and single hyphens, at most %d characters", dir, maxNameLen))
	}
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		errs = append(errs, err)
		return fail()
	}
	found := false
	for _, e := range entries {
		// Matched by the entry's name: a case-insensitive file system would
		// open skill.md as SKILL.md, a case-sensitive one not.
		switch name := e.Name(); {
		case name == FileName:
			found = true
		case strings.HasPrefix(name, "."):
		default:
			errs = append(errs, fmt.Errorf("%s: vidan reads only %s, so this would be left out of the review", name, FileName))
		}
	}
	if !found {
		errs = append(errs, fmt.Errorf("no %s", FileName))
		return fail()
	}
	raw, err := fs.ReadFile(fsys, dir+"/"+FileName)
	if err != nil {
		errs = append(errs, err)
		return fail()
	}
	if len(raw) > MaxSkillSize {
		errs = append(errs, fmt.Errorf("%d bytes, over the limit of %d", len(raw), MaxSkillSize))
		return fail()
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		raw = append(raw, '\n')
	}
	if byteErrs := checkBytes(raw); len(byteErrs) > 0 {
		errs = append(errs, byteErrs...)
		return fail()
	}

	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	meta, bodyStart, metaErrs := parseFrontmatter(lines)
	errs = append(errs, metaErrs...)
	if meta != nil {
		switch {
		case meta.Name == "":
			errs = append(errs, errors.New("frontmatter: name is required"))
		case meta.Name != dir:
			errs = append(errs, fmt.Errorf("frontmatter: name %q differs from the directory name %q", meta.Name, dir))
		}
		switch d := strings.TrimSpace(meta.Description); {
		case d == "":
			errs = append(errs, errors.New("frontmatter: description is required"))
		case utf8.RuneCountInString(d) > maxDescriptionLen:
			errs = append(errs, fmt.Errorf("frontmatter: description is over %d characters", maxDescriptionLen))
		default:
			s.Description = d
		}
		if meta.AllowedTools.Kind != 0 {
			errs = append(errs, fmt.Errorf("line %d: allowed-tools: vidan decides the reviewer's tools", meta.AllowedTools.Line+1))
		}
	}
	rules, ruleErrs := parseRules(lines, bodyStart)
	errs = append(errs, ruleErrs...)
	if len(errs) > 0 {
		return fail()
	}
	sum := sha256.Sum256(raw)
	s.Raw, s.SHA, s.Rules = raw, hex.EncodeToString(sum[:]), rules
	return s
}

// checkBytes rejects what would change a skill's text without anyone seeing
// it, or break the set text it goes into.
func checkBytes(raw []byte) []error {
	var errs []error
	switch {
	case !utf8.Valid(raw):
		errs = append(errs, errors.New("is not UTF-8"))
	case bytes.HasPrefix(raw, []byte("\uFEFF")):
		errs = append(errs, errors.New("starts with a byte order mark: save it without one"))
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		errs = append(errs, errors.New("contains a NUL byte"))
	}
	if bytes.IndexByte(raw, '\r') >= 0 {
		errs = append(errs, errors.New("has carriage returns (CRLF line endings): use LF"))
	}
	for i, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "</skill>" || t == "<skill>" || strings.HasPrefix(t, "<skill ") {
			errs = append(errs, fmt.Errorf("line %d: %q would break the skill's boundary in the reviewer's prompt", i+1, t))
		}
	}
	return errs
}

// frontmatter holds the keys a SKILL.md may set: the Agent Skills keys
// without allowed-tools.
type frontmatter struct {
	Name          string            `yaml:"name"`
	Description   string            `yaml:"description"`
	License       string            `yaml:"license"`
	Compatibility string            `yaml:"compatibility"`
	Metadata      map[string]string `yaml:"metadata"`
	// AllowedTools is read only to say why it is refused.
	AllowedTools yaml.Node `yaml:"allowed-tools"`
}

// parseFrontmatter decodes the block between the first line, "---", and the
// next "---" line. It returns where the body starts, as an index into lines.
func parseFrontmatter(lines []string) (*frontmatter, int, []error) {
	if len(lines) == 0 || lines[0] != "---" {
		return nil, 0, []error{errors.New("frontmatter is missing: the first line must be ---")}
	}
	end := slices.Index(lines[1:], "---")
	if end < 0 {
		return nil, len(lines), []error{errors.New("frontmatter is not closed: no --- line after the first")}
	}
	end++ // index into lines
	dec := yaml.NewDecoder(strings.NewReader(strings.Join(lines[1:end], "\n")))
	dec.KnownFields(true)
	var meta frontmatter
	if err := dec.Decode(&meta); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, end + 1, []error{errors.New("frontmatter is empty: name and description are required")}
		}
		return nil, end + 1, []error{fmt.Errorf("frontmatter: %s", fileLines(err.Error()))}
	}
	return &meta, end + 1, nil
}

// fileLines turns the line numbers of a frontmatter YAML error into lines
// of SKILL.md, whose first line is the opening ---.
func fileLines(msg string) string {
	return yamlLine.ReplaceAllStringFunc(msg, func(m string) string {
		n, err := strconv.Atoi(strings.TrimPrefix(m, "line "))
		if err != nil {
			return m
		}
		return "line " + strconv.Itoa(n+1)
	})
}

// parseRules finds the rules in lines from index start on, skipping fenced
// code blocks.
func parseRules(lines []string, start int) ([]Rule, []error) {
	var rules []Rule
	var errs []error
	at := make(map[string]int)
	fenced := false
	for i := start; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		m := ruleItem.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		if first, dup := at[m[1]]; dup {
			errs = append(errs, fmt.Errorf("line %d: rule %s is already at line %d", i+1, m[1], first))
			continue
		}
		at[m[1]] = i + 1
		rules = append(rules, Rule{ID: m[1], Line: i + 1})
	}
	return rules, errs
}
