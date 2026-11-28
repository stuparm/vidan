package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/oneshot"
)

// initEnv points vidan's configuration, state, home and the CLI's
// configuration directory at temporary directories, and sets a GitHub token.
func initEnv(t *testing.T) (root, cfgPath string) {
	t.Helper()
	root = t.TempDir()
	cfgPath = filepath.Join(root, "config", "vidan.yaml")
	t.Setenv("VIDAN_CONFIG", cfgPath)
	t.Setenv("VIDAN_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("GITHUB_TOKEN", "secret-token")
	return root, cfgPath
}

// initClone makes a git work tree whose origin is remote, in a directory
// whose name needs quoting.
func initClone(t *testing.T, root, remote string) string {
	t.Helper()
	dir := filepath.Join(root, "src", "my api #1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", remote}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// initGitHub is a fake API: the viewer, and a search that answers status.
func initGitHub(t *testing.T, status int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			w.Write([]byte(`{"data": {"viewer": {"login": "alice", "id": "U_1"}}}`))
		case "/search/issues":
			if q := r.URL.Query().Get("q"); q != initQuery+" repo:acme/api" {
				t.Errorf("search q = %q", q)
			}
			w.WriteHeader(status)
			if status == http.StatusOK {
				w.Write([]byte(`{"total_count": 0, "incomplete_results": false, "items": []}`))
			} else {
				w.Write([]byte(`{"message": "Validation Failed"}`))
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// initCLI is a fake Claude Code CLI: its version, and auth status, logged in
// for org or, with org empty, not logged in (exit 1, as the CLI does).
func initCLI(t *testing.T, root, org string) string {
	t.Helper()
	dir := filepath.Join(root, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	status, code := `{"loggedIn": false}`, "1"
	if org != "" {
		status, code = `{"loggedIn": true, "authMethod": "claude.ai", "email": "me@example.com", "orgName": "`+org+`"}`, "0"
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1\" in\n--version) echo '2.1.323 (Claude Code)' ;;\nauth) cat '" +
		filepath.Join(dir, "status.json") + "'; exit " + code + " ;;\nesac\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func initOpts(root, clone, api, bin string) initOptions {
	return initOptions{Clone: clone, SkillsDir: filepath.Join(root, "skills"), APIURL: api, ClaudeBin: bin,
		Now: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
}

func TestInitWithTheCLI(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "git@github.com:acme/api.git")
	org := "me@example.com's Organization"
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, org))
	if err := initVidan(context.Background(), o, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := skillSets(cfg); err != nil {
		t.Fatal(err)
	}
	r := cfg.GitHub.Repos["acme/api"]
	if r.LocalDir != clone || r.Review == nil || len(r.Discover) != 1 || r.Discover[0] != initQuery {
		t.Errorf("repo = %+v", r)
	}
	if cfg.Review.Reviewer != config.ReviewerNoop || cfg.Review.SkillsDir != o.SkillsDir {
		t.Errorf("review = %+v", cfg.Review)
	}
	cl := cfg.Review.Claude
	if cl == nil || cl.ExpectOrg != org || cl.Bin != o.ClaudeBin || cl.MinVersion != "2.1.323" || cl.MaxVersion != "2.1.323" ||
		cl.ConfigDir != filepath.Join(root, "claude") {
		t.Fatalf("claude = %+v", cl)
	}
	if p := oneshot.CheckCLI(context.Background(), *cl).Problems; len(p) > 0 {
		t.Errorf("CheckCLI: %v", p)
	}
	if p := oneshot.CheckRepo(context.Background(), cfg, "acme/api", r, r.Review.Skills).Problems; len(p) > 0 {
		t.Errorf("CheckRepo: %v", p)
	}
	if _, err := os.Stat(filepath.Join(o.SkillsDir, starterSkill, "SKILL.md")); err != nil {
		t.Error(err)
	}
}

func TestInitWithoutALogin(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "https://github.com/acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, ""))
	if err := initVidan(context.Background(), o, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Review.Claude != nil || cfg.Review.Reviewer != config.ReviewerNoop {
		t.Errorf("a configuration without a login has a claude section: %+v", cfg.Review)
	}
}

func TestInitRefusesToReplace(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "git@github.com:acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, "Acme Inc."))
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	old := []byte("# my configuration\n")
	if err := os.WriteFile(cfgPath, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := initVidan(context.Background(), o, io.Discard); err == nil {
		t.Fatal("an existing configuration was replaced without --force")
	}
	if b, _ := os.ReadFile(cfgPath); string(b) != string(old) {
		t.Fatalf("the configuration changed: %s", b)
	}
	o.Force = true
	if err := initVidan(context.Background(), o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(cfgPath + ".bak-20261128T100000Z"); err != nil || string(b) != string(old) {
		t.Errorf("backup = %q, %v", b, err)
	}
	if _, err := config.Load(cfgPath); err != nil {
		t.Error(err)
	}
}

func TestInitNeedsAGitHubClone(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "https://gitlab.com/acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, "Acme Inc."))
	if err := initVidan(context.Background(), o, io.Discard); err == nil {
		t.Fatal("a clone of another host was accepted")
	}
	if _, err := os.Stat(cfgPath); err == nil {
		t.Error("a configuration was written")
	}
}

func TestInitReportsARepositoryTheTokenCannotSee(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "git@github.com:acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusUnprocessableEntity), initCLI(t, root, "Acme Inc."))
	if err := initVidan(context.Background(), o, io.Discard); err == nil {
		t.Fatal("a repository the token cannot search passed")
	}
	// The configuration is still written: only the token's access is wrong.
	if _, err := config.Load(cfgPath); err != nil {
		t.Error(err)
	}
}

func TestInitKeepsTheSkills(t *testing.T) {
	root, _ := initEnv(t)
	clone := initClone(t, root, "git@github.com:acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, "Acme Inc."))
	mine := filepath.Join(o.SkillsDir, starterSkill, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(mine), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: review-general\ndescription: Mine.\n---\n\n- [G1] My rule.\n"
	if err := os.WriteFile(mine, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := initVidan(context.Background(), o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mine); string(b) != body {
		t.Errorf("the skill was replaced: %s", b)
	}
}

func TestInitRefusesABrokenStarter(t *testing.T) {
	root, cfgPath := initEnv(t)
	clone := initClone(t, root, "git@github.com:acme/api.git")
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), initCLI(t, root, "Acme Inc."))
	if err := os.MkdirAll(filepath.Join(o.SkillsDir, starterSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := initVidan(context.Background(), o, io.Discard); err == nil {
		t.Fatal("a review-general without SKILL.md was accepted")
	}
	if _, err := os.Stat(cfgPath); err == nil {
		t.Error("a configuration was written")
	}
	if entries, _ := os.ReadDir(filepath.Join(o.SkillsDir, starterSkill)); len(entries) != 0 {
		t.Error("the broken skill was written into")
	}
}

func TestYAMLScalar(t *testing.T) {
	for in, want := range map[string]string{
		"acme/api":                      "acme/api",
		"Acme Inc.":                     "Acme Inc.",
		"me@example.com's Organization": "me@example.com's Organization",
		"/src/my api #1":                `'/src/my api #1'`,
		"@me":                           `'@me'`,
		"2.1.323":                       `2.1.323`,
	} {
		if got, err := yamlScalar(in); err != nil || got != want {
			t.Errorf("yamlScalar(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := yamlScalar("a\nb"); err == nil {
		t.Error("a two-line value was accepted")
	}
}

func TestInitUsesTheDefaultLogin(t *testing.T) {
	root, cfgPath := initEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	clone := initClone(t, root, "git@github.com:acme/api.git")
	// The fake is logged in only when CLAUDE_CONFIG_DIR is not set at all,
	// as the CLI's default login is.
	bin := filepath.Join(root, "claude-default")
	script := "#!/bin/sh\ncase \"$1\" in\n--version) echo '2.1.323 (Claude Code)' ;;\nauth)\n" +
		"  if [ -n \"${CLAUDE_CONFIG_DIR+set}\" ]; then echo '{\"loggedIn\": false}'; exit 1; fi\n" +
		"  echo '{\"loggedIn\": true, \"orgName\": \"Acme Inc.\"}' ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	o := initOpts(root, clone, initGitHub(t, http.StatusOK), bin)
	if err := initVidan(context.Background(), o, io.Discard); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cl := cfg.Review.Claude
	if cl == nil || cl.ConfigDir != "" || cl.ExpectOrg != "Acme Inc." {
		t.Fatalf("claude = %+v", cl)
	}
	if p := oneshot.CheckCLI(context.Background(), *cl).Problems; len(p) > 0 {
		t.Errorf("CheckCLI: %v", p)
	}
}
