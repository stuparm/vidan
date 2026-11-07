package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vidan.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	c, err := Load(writeConfig(t, `
github:
  discover:
    - "is:pr is:open user-review-requested:@me"
    - "is:pr is:open team-review-requested:acme/core"
  discover_every: 2m30s
  track_every: 45s
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.GitHub.Discover) != 2 || c.GitHub.Discover[1] != "is:pr is:open team-review-requested:acme/core" {
		t.Errorf("discover = %q", c.GitHub.Discover)
	}
	if c.GitHub.DiscoverEvery != 150*time.Second {
		t.Errorf("discover_every = %s, want 2m30s", c.GitHub.DiscoverEvery)
	}
	if c.GitHub.TrackEvery != 45*time.Second {
		t.Errorf("track_every = %s, want 45s", c.GitHub.TrackEvery)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(writeConfig(t, "github:\n  discover: [\"is:pr review-requested:@me\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.DiscoverEvery != 5*time.Minute || c.GitHub.TrackEvery != time.Minute {
		t.Errorf("defaults = %s / %s, want 5m / 1m", c.GitHub.DiscoverEvery, c.GitHub.TrackEvery)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, content, wantErr string
	}{
		{"unknown key", "github:\n  discover: [\"q\"]\n  discovr_every: 1m\n", "discovr_every"},
		{"no queries", "github:\n  discover: []\n", "lists no queries"},
		{"empty file", "", "lists no queries"},
		{"blank query", "github:\n  discover: [\"q\", \"  \"]\n", "discover[1] is empty"},
		{"too often", "github:\n  discover: [\"q\"]\n  discover_every: 30s\n", "below 1m0s"},
		{"tracking too often", "github:\n  discover: [\"q\"]\n  track_every: 10s\n", "track_every 10s is below 30s"},
		{"not a duration", "github:\n  discover: [\"q\"]\n  discover_every: often\n", "often"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.content))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("Load of a missing file succeeded")
	}
}

func TestPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VIDAN_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if got, _ := Path(); got != filepath.Join(home, ".config", "vidan", "vidan.yaml") {
		t.Errorf("default Path() = %s", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got, _ := Path(); got != "/xdg/vidan/vidan.yaml" {
		t.Errorf("XDG Path() = %s", got)
	}
	t.Setenv("VIDAN_CONFIG", "/etc/vidan.yaml")
	if got, _ := Path(); got != "/etc/vidan.yaml" {
		t.Errorf("VIDAN_CONFIG Path() = %s", got)
	}
}

func TestJournalPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VIDAN_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	got, err := JournalPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".local", "state", "vidan", "vidan.db"); got != want {
		t.Errorf("default JournalPath() = %s, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Dir(got)); err != nil {
		t.Errorf("state directory was not created: %v", err)
	}

	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)
	if got, _ := JournalPath(); got != filepath.Join(xdg, "vidan", "vidan.db") {
		t.Errorf("XDG JournalPath() = %s", got)
	}
	state := t.TempDir()
	t.Setenv("VIDAN_STATE_DIR", state)
	if got, _ := JournalPath(); got != filepath.Join(state, "vidan.db") {
		t.Errorf("VIDAN_STATE_DIR JournalPath() = %s", got)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	if _, err := Load(filepath.Join("..", "..", "examples", "vidan.yaml")); err != nil {
		t.Fatalf("examples/vidan.yaml: %v", err)
	}
}
