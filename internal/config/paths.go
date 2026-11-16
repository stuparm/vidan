package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// Path returns the configuration file's location: $VIDAN_CONFIG if set, else
// $XDG_CONFIG_HOME/vidan/vidan.yaml, else ~/.config/vidan/vidan.yaml.
func Path() (string, error) {
	if p := os.Getenv("VIDAN_CONFIG"); p != "" {
		return p, nil
	}
	base, err := xdgDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", fmt.Errorf("config path: %w", err)
	}
	return filepath.Join(base, "vidan", "vidan.yaml"), nil
}

// JournalPath returns the journal database's location, creating its
// directory: vidan.db in the state directory.
func JournalPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vidan.db"), nil
}

// StateDir returns the directory vidan keeps its state in, creating it:
// $VIDAN_STATE_DIR if set, else $XDG_STATE_HOME/vidan, else
// ~/.local/state/vidan.
func StateDir() (string, error) {
	dir := os.Getenv("VIDAN_STATE_DIR")
	if dir == "" {
		base, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
		if err != nil {
			return "", fmt.Errorf("state directory: %w", err)
		}
		dir = filepath.Join(base, "vidan")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("state directory: %w", err)
	}
	return dir, nil
}

// xdgDir returns $env, or fallback under the home directory.
func xdgDir(env, fallback string) (string, error) {
	if dir := os.Getenv(env); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, fallback), nil
}
