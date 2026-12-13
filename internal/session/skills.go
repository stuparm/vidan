package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/stuparm/vidan/internal/skillset"
)

// ErrSkillsChanged is returned when a skill's files on disk no longer match
// the set loaded at start.
var ErrSkillsChanged = errors.New("the skills changed on disk since they were loaded: restart vidan")

// CopySkills writes the set's skills into dst, one directory per skill:
// SKILL.md as loaded, and every helper file, read without following links
// and checked against the hash the set was loaded with. Files are read-only.
func CopySkills(set skillset.Set, dst string) error {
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
