package claude

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCLI writes a shell script that stands in for the CLI.
func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersion(t *testing.T) {
	bin := fakeCLI(t, `echo "2.1.323 (Claude Code)"`)
	if v, err := Version(context.Background(), bin, Env("/c", nil)); err != nil || v != "2.1.323" {
		t.Errorf("Version = %q, %v", v, err)
	}
	other := fakeCLI(t, `echo "something else 1.0"`)
	if _, err := Version(context.Background(), other, Env("/c", nil)); err == nil || !strings.Contains(err.Error(), "not a Claude Code version") {
		t.Errorf("Version of another program = %v", err)
	}
}

func TestAuthStatus(t *testing.T) {
	// The fake prints the config dir it was given, so the test sees the env.
	bin := fakeCLI(t, `printf '{"loggedIn":true,"authMethod":"claude.ai","email":"me@example.com","orgName":"Acme","configDirectory":"%s"}' "$CLAUDE_CONFIG_DIR"`)
	a, err := AuthStatus(context.Background(), bin, Env("/work/claude", nil))
	if err != nil || a.OrgName != "Acme" || a.ConfigDirectory != "/work/claude" {
		t.Errorf("AuthStatus = %+v, %v", a, err)
	}
	out := fakeCLI(t, `echo '{"loggedIn":false}'`)
	if _, err := AuthStatus(context.Background(), out, Env("/c", nil)); err == nil {
		t.Error("a logged-out directory passed")
	}
}

func TestEnvIsMinimal(t *testing.T) {
	t.Setenv("SECRET_TOKEN", "x")
	env := strings.Join(Env("/c", map[string]string{"SCRIPT_ACCOUNT": "a"}), "\n")
	if strings.Contains(env, "SECRET_TOKEN") || !strings.Contains(env, "CLAUDE_CONFIG_DIR=/c") || !strings.Contains(env, "SCRIPT_ACCOUNT=a") {
		t.Errorf("Env =\n%s", env)
	}
}

func TestEnvWithoutAConfigDir(t *testing.T) {
	// vidan's own CLAUDE_CONFIG_DIR never reaches the CLI: without a
	// config_dir, the CLI uses its default login.
	t.Setenv("CLAUDE_CONFIG_DIR", "/mine")
	for _, kv := range Env("", nil) {
		if strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			t.Errorf("Env(\"\") has %s", kv)
		}
	}
}
