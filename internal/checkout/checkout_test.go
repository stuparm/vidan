package checkout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoFromRemote(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:Acme/api.git":       "Acme/api",
		"git@github.com:acme/api":           "acme/api",
		"https://github.com/acme/api.git":   "acme/api",
		"https://github.com/acme/my.repo":   "acme/my.repo",
		"ssh://git@github.com/acme/api.git": "acme/api",
		"https://github.com/acme/api/":      "acme/api",
	} {
		if got, ok := RepoFromRemote(url); !ok || got != want {
			t.Errorf("RepoFromRemote(%q) = %q, %v; want %q", url, got, ok, want)
		}
	}
	for _, url := range []string{"https://gitlab.com/acme/api.git", "git@github.com:acme", "/srv/git/api.git", "https://github.com/acme/api/tree/x"} {
		if got, ok := RepoFromRemote(url); ok {
			t.Errorf("RepoFromRemote(%q) = %q; want no match", url, got)
		}
	}
}

func TestOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:Acme/api.git"}} {
		if _, err := git(context.Background(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if repo, err := Origin(context.Background(), dir); err != nil || repo != "Acme/api" {
		t.Errorf("Origin = %q, %v", repo, err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Origin(context.Background(), sub); err == nil || !strings.Contains(err.Error(), "not its top") {
		t.Errorf("Origin of a subdirectory = %v", err)
	}
	if _, err := Origin(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a git work tree") {
		t.Errorf("Origin of a plain directory = %v", err)
	}
}
