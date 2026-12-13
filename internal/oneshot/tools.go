package oneshot

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// Tools is what a review with a set may use: the built-in tools, the scripts
// Bash may run, and the MCP tools with the rules for their arguments.
type Tools struct {
	Builtins []string
	Scripts  []SkillFile
	MCP      map[string]guard.Args
}

// SkillFile is a file of a skill: the skill's name, its path in the skill,
// and its SHA-256.
type SkillFile struct {
	Skill, Path, SHA string
}

// BuildTools derives a set's tools and checks what its skills ask for
// against review.claude:
//   - Read, Grep and Glob always;
//   - Bash for the skills' scripts/**.py, run with python3; listing a skill
//     for a repository is what grants it;
//   - each MCP tool a skill asks for (allowed-tools), which must be in
//     allowed_tools, with ToolSearch to load it.
func BuildTools(set skillset.Set, cl config.Claude) (Tools, error) {
	t := Tools{Builtins: []string{guard.Read, guard.Grep, guard.Glob}, MCP: map[string]guard.Args{}}
	var errs []error
	for _, s := range set.Skills {
		for _, f := range s.Files {
			if strings.HasPrefix(f.Path, "scripts/") && strings.HasSuffix(f.Path, ".py") {
				t.Scripts = append(t.Scripts, SkillFile{Skill: s.Name, Path: f.Path, SHA: f.SHA})
			}
		}
		for _, name := range s.Tools {
			if !slices.Contains(cl.AllowedTools, name) {
				errs = append(errs, fmt.Errorf("skill %s asks for %s, which review.claude.allowed_tools does not allow", s.Name, name))
				continue
			}
			t.MCP[name] = cl.ToolArgs[name]
		}
	}
	if len(t.Scripts) > 0 {
		t.Builtins = append(t.Builtins, guard.Bash)
	}
	if len(t.MCP) > 0 {
		t.Builtins = append(t.Builtins, guard.ToolSearch)
	}
	return t, errors.Join(errs...)
}

// MCPNames returns the MCP tools' names, sorted.
func (t Tools) MCPNames() []string {
	names := make([]string, 0, len(t.MCP))
	for n := range t.MCP {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// ErrSkillsChanged is returned when a skill's files on disk no longer match
// the set loaded at start.
var ErrSkillsChanged = session.ErrSkillsChanged
