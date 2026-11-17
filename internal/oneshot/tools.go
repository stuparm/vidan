package oneshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/guard"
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
var ErrSkillsChanged = errors.New("the skills changed on disk since they were loaded: restart vidan")

// copySkills writes the set's skills into dst, one directory per skill:
// SKILL.md as loaded, and every helper file, read without following links
// and checked against the hash the set was loaded with. Files are read-only.
func copySkills(set skillset.Set, dst string) error {
	for _, s := range set.Skills {
		dir := filepath.Join(dst, s.Name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, skillset.FileName), s.Raw, 0o444); err != nil {
			return err
		}
		for _, f := range s.Files {
			b, err := readNoFollow(filepath.Join(s.Dir, filepath.FromSlash(f.Path)))
			if err != nil {
				return fmt.Errorf("%w (%s/%s: %v)", ErrSkillsChanged, s.Name, f.Path, err)
			}
			sum := sha256.Sum256(b)
			if hex.EncodeToString(sum[:]) != f.SHA {
				return fmt.Errorf("%w (%s/%s)", ErrSkillsChanged, s.Name, f.Path)
			}
			path := filepath.Join(dir, filepath.FromSlash(f.Path))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, b, 0o444); err != nil {
				return err
			}
		}
	}
	return nil
}

func readNoFollow(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
