package guard

// Write mode, for a fix run: Edit and Write inside the write roots, and the
// configured commands in Bash. The commands run model-written code (a test),
// so they are safe only inside the CLI's sandbox, which the run's settings
// turn on; the guard decides what may start, the sandbox what it can reach.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/stuparm/vidan/internal/checkout"
)

// refusedPrograms are programs no command may start, compared by base name
// without regard to case: git belongs to vidan (it commits and pushes, the
// run does not), and a shell or env would run anything.
var refusedPrograms = []string{"git", "sh", "bash", "zsh", "dash", "fish", "env", "sudo", "xargs", "nohup", "exec", "eval", "source"}

// validateWrites checks the write mode: write roots exactly when Edit or
// Write is allowed, each inside a root; commands only with Bash, each an
// absolute program and plain words.
func (p Policy) validateWrites() error {
	writes := slices.Contains(p.Tools, Edit) || slices.Contains(p.Tools, Write)
	switch {
	case writes && len(p.WriteRoots) == 0:
		return fmt.Errorf("Edit or Write is allowed, but the policy has no write roots")
	case !writes && len(p.WriteRoots) > 0:
		return fmt.Errorf("the policy has write roots, but neither Edit nor Write is allowed")
	}
	for _, w := range p.WriteRoots {
		if !validRoot(w) {
			return fmt.Errorf("the write root %q is not an absolute, clean path below /", w)
		}
		if !slices.ContainsFunc(p.Roots, func(r string) bool { return validRoot(r) && within(w, r) }) {
			return fmt.Errorf("the write root %s is not inside a root", w)
		}
	}
	if len(p.Commands) > 0 && !slices.Contains(p.Tools, Bash) {
		return fmt.Errorf("the policy has commands, but Bash is not allowed")
	}
	for _, c := range p.Commands {
		if err := CheckCommand(c); err != nil {
			return err
		}
	}
	return nil
}

// CheckCommand checks one command a write-mode run may start: an absolute,
// clean program path that is not git, a shell or a launcher of other
// programs, then plain words.
func CheckCommand(c []string) error {
	if len(c) == 0 {
		return fmt.Errorf("a command is empty")
	}
	if !filepath.IsAbs(c[0]) || filepath.Clean(c[0]) != c[0] {
		return fmt.Errorf("the command %q does not start with an absolute, clean program path", strings.Join(c, " "))
	}
	if refusedProgram(c[0]) {
		return fmt.Errorf("the command %q starts %s, which a run never starts", strings.Join(c, " "), filepath.Base(c[0]))
	}
	for _, w := range c {
		if strings.HasPrefix(w, "=") || !bareWord.MatchString(w) {
			return fmt.Errorf("the command %q holds %q, which is not a plain word", strings.Join(c, " "), w)
		}
	}
	return nil
}

func refusedProgram(path string) bool {
	return slices.ContainsFunc(refusedPrograms, func(r string) bool { return strings.EqualFold(filepath.Base(path), r) })
}

// within reports whether path is root or inside it (both clean).
func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// decideWrite checks an Edit or a Write: its file must resolve inside a
// write root (writeTarget). The allowed decision carries the resolved file.
func decideWrite(p Policy, tool string, fields map[string]json.RawMessage) Decision {
	for _, k := range []string{"old_string", "new_string", "content"} {
		if _, ok, err := stringField(fields, k); ok && err != nil {
			return deny("%s: %v", tool, err)
		}
	}
	if raw, ok := fields["replace_all"]; ok {
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return deny("%s: replace_all must be true or false", tool)
		}
	}
	path, ok, err := stringField(fields, "file_path")
	switch {
	case err != nil:
		return deny("%s: %v", tool, err)
	case !ok:
		return deny("%s: file_path is missing", tool)
	}
	target, err := writeTarget(p.WriteRoots, path)
	if err != nil {
		return deny("%s: %v", tool, err)
	}
	return Decision{Allow: true, Path: target}
}

// writeTarget resolves the file path names for a write and checks it: path
// is absolute and clean; the part of it that exists, found one name at a
// time with Lstat (so a link is seen, even one that points nowhere),
// resolves inside a write root; the rest does not exist yet (a new file, in
// new directories); an existing file is a regular file with one name (not a
// link: a write through a hard link changes a file outside); and no name on
// the way is .git or an agent file, without regard to case (the disk may
// fold it).
func writeTarget(roots []string, path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Errorf("%s is not an absolute, clean path", path)
	}
	existing, rest := path, []string(nil)
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%s cannot be checked: %v", existing, err)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("%s is outside what this run may write", path)
		}
		rest = append([]string{filepath.Base(existing)}, rest...)
		existing = parent
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", fmt.Errorf("%s does not resolve: %v", existing, err)
	}
	if len(rest) == 0 {
		info, err := os.Lstat(path)
		if err != nil {
			return "", fmt.Errorf("%s cannot be checked: %v", path, err)
		}
		switch st, ok := info.Sys().(*syscall.Stat_t); {
		case info.Mode()&fs.ModeSymlink != 0:
			return "", fmt.Errorf("%s is a symbolic link; write the file itself", path)
		case !info.Mode().IsRegular():
			return "", fmt.Errorf("%s is not a regular file", path)
		case !ok || st.Nlink != 1:
			return "", fmt.Errorf("%s has more than one name (a hard link): writing it would change a file elsewhere", path)
		}
	} else if info, err := os.Stat(real); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", existing)
	}
	target := filepath.Join(append([]string{real}, rest...)...)
	i := slices.IndexFunc(roots, func(r string) bool { return validRoot(r) && within(target, r) && target != r })
	if i < 0 {
		return "", fmt.Errorf("%s is outside what this run may write", path)
	}
	rel := strings.TrimPrefix(target, roots[i]+string(filepath.Separator))
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		if strings.EqualFold(name, ".git") {
			return "", fmt.Errorf("%s is inside .git, which only vidan writes", path)
		}
	}
	if checkout.IsAgentPath(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("%s is an agent file (CLAUDE.md, AGENTS.md, .mcp.json, .claude/, .cursor/), which a run never writes", path)
	}
	return target, nil
}

// decideCommand checks a command line that is not a script: its first words
// are one of the policy's commands, word for word from the first, and the
// words after them pass commandArgs.
func decideCommand(p Policy, words []string) Decision {
	i := slices.IndexFunc(p.Commands, func(c []string) bool {
		return len(words) >= len(c) && slices.Equal(words[:len(c)], c)
	})
	if i < 0 {
		return deny("Bash: only this run's scripts (python3 <script path> <arguments>) and commands run; the commands are: %s", commandList(p.Commands))
	}
	if err := commandArgs(words[len(p.Commands[i]):]); err != nil {
		return deny("Bash: %v", err)
	}
	return allow
}

// commandArgs refuses an argument that names a path outside the working
// directory (the worktree): one starting with / or ~, or holding .. as a
// path element, in the word or in any part of it around an = (a flag's
// value: -o=/x, -C=../y). A program is named by the command, never by an
// argument.
func commandArgs(args []string) error {
	for _, arg := range args {
		for _, part := range strings.Split(arg, "=") {
			if strings.HasPrefix(part, "/") || strings.HasPrefix(part, "~") || slices.Contains(strings.Split(part, "/"), "..") {
				return fmt.Errorf("the argument %q names a path outside the working directory; use a path relative to it", arg)
			}
		}
	}
	return nil
}

func commandList(cs [][]string) string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = strings.Join(c, " ")
	}
	return strings.Join(out, "; ")
}
