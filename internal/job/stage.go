package job

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// waitScript is run before a session's first connector call: the account's
// connectors load a few seconds after the session starts, and until they do
// the CLI offers no ToolSearch (measured: 4 of 20 runs found the tool
// without it, 20 of 20 with it).
const waitScript = "import time\n\ntime.sleep(5)\n"

// waitCalls caps the wait script's runs in one session.
const waitCalls = 6

// stageTools is what a stage's session may use.
type stageTools struct {
	policy guard.Policy
	wait   string // the wait script's path; empty without connector tools
}

// buildStageTools derives a stage's policy: Read, Grep and Glob within
// roots and the run's skills copy; Bash for the skills' scripts/**.py (and
// the wait script); the stage's MCP tools with their argument rules, and
// ToolSearch to load them; StructuredOutput when the session answers with a
// schema. Every MCP tool a skill asks for must be one of the stage's tools.
func buildStageTools(d *Dir, set skillset.Set, st config.Stage, roots []string, schema bool) (stageTools, error) {
	var errs []error
	p := guard.Policy{Roots: slices.Clone(roots), Tools: []string{guard.Read, guard.Grep, guard.Glob}, MCP: map[string]guard.Args{}}
	skills := filepath.Join(d.Path, "skills")
	if len(set.Skills) > 0 {
		p.Roots = append(p.Roots, skills)
	}
	for _, s := range set.Skills {
		for _, f := range s.Files {
			if strings.HasPrefix(f.Path, "scripts/") && strings.HasSuffix(f.Path, ".py") {
				p.Scripts = append(p.Scripts, guard.Script{Path: filepath.Join(skills, s.Name, filepath.FromSlash(f.Path)), SHA256: f.SHA})
			}
		}
		for _, name := range s.Tools {
			if !slices.Contains(st.Tools, name) {
				errs = append(errs, fmt.Errorf("skill %s asks for %s, which the stage's tools do not list", s.Name, name))
			}
		}
	}
	for _, name := range st.Tools {
		p.MCP[name] = st.ToolArgs[name]
	}
	var t stageTools
	if len(p.MCP) > 0 {
		t.wait = filepath.Join(d.Path, "bin", "wait.py")
		if err := writeOnce(t.wait, []byte(waitScript)); err != nil {
			return stageTools{}, err
		}
		sum := sha256.Sum256([]byte(waitScript))
		p.Scripts = append(p.Scripts, guard.Script{Path: t.wait, SHA256: hex.EncodeToString(sum[:])})
	}
	if len(p.Scripts) > 0 {
		p.Tools = append(p.Tools, guard.Bash)
	}
	if len(p.MCP) > 0 {
		p.Tools = append(p.Tools, guard.ToolSearch)
	} else {
		p.MCP = nil
	}
	if schema {
		p.Tools = append(p.Tools, guard.StructuredOutput)
	}
	if len(st.MaxCalls) > 0 {
		p.MaxCalls = maps.Clone(st.MaxCalls)
	}
	// With no script of its own, Bash only waits for the connectors.
	if t.wait != "" && len(p.Scripts) == 1 {
		if p.MaxCalls == nil {
			p.MaxCalls = map[string]int{}
		}
		p.MaxCalls[guard.Bash] = waitCalls
	}
	t.policy = p
	return t, errors.Join(errs...)
}

// copySkills writes the stage's skills into the job's directory; a skill
// an earlier stage of the job copied is there already.
func copySkills(d *Dir, set skillset.Set) error {
	var todo skillset.Set
	for _, s := range set.Skills {
		if _, err := os.Stat(filepath.Join(d.Path, "skills", s.Name)); errors.Is(err, os.ErrNotExist) {
			todo.Skills = append(todo.Skills, s)
		}
	}
	if len(todo.Skills) == 0 {
		return nil
	}
	return session.CopySkills(todo, filepath.Join(d.Path, "skills"))
}

// writeOnce writes a read-only file unless it exists.
func writeOnce(path string, b []byte) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o444)
}

// errorClass says whose a failure of a session of kind is: vidan's own
// (engine), the model's or the CLI's (model), or the machine's and the
// network's (environment).
func errorClass(kind string) string {
	switch kind {
	case event.ErrorVidan, event.ErrorInit:
		return event.ClassEngine
	case event.ErrorStopped:
		return event.ClassEnvironment
	}
	return event.ClassModel
}
