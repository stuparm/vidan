// Package claude runs the Claude Code CLI for vidan: the checks before a
// review, and later the reviewer itself.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// versionOut matches `claude --version`, e.g. "2.1.323 (Claude Code)".
var versionOut = regexp.MustCompile(`^(\d+\.\d+\.\d+) \(Claude Code\)$`)

// Version returns the CLI's version, x.y.z.
func Version(ctx context.Context, bin string, env []string) (string, error) {
	out, err := run(ctx, bin, env, "--version")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(out)
	m := versionOut.FindStringSubmatch(v)
	if m == nil {
		return "", fmt.Errorf("%s --version printed %q, not a Claude Code version", bin, v)
	}
	return m[1], nil
}

// Account is the login a configuration directory holds, as `claude auth
// status` prints it.
type Account struct {
	LoggedIn        bool   `json:"loggedIn"`
	AuthMethod      string `json:"authMethod"`
	Email           string `json:"email"`
	OrgName         string `json:"orgName"`
	ConfigDirectory string `json:"configDirectory"`
}

// AuthStatus returns the login of the configuration directory env names.
// It makes no model call.
func AuthStatus(ctx context.Context, bin string, env []string) (Account, error) {
	out, err := run(ctx, bin, env, "auth", "status")
	if err != nil {
		return Account{}, err
	}
	var a Account
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		return Account{}, fmt.Errorf("%s auth status did not print JSON: %w", bin, err)
	}
	if !a.LoggedIn {
		return a, errors.New("not logged in")
	}
	return a, nil
}

// Env returns the environment a CLI run gets: only HOME, PATH, USER,
// LOGNAME, LANG and TMPDIR from vidan's own, CLAUDE_CONFIG_DIR when
// configDir is set, and extra. Nothing else of vidan's environment reaches
// it: with configDir empty the CLI uses its default configuration and login,
// also when vidan itself runs with CLAUDE_CONFIG_DIR set.
func Env(configDir string, extra map[string]string) []string {
	var env []string
	if configDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+configDir)
	}
	for _, k := range []string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// run runs the CLI with args and env, from an empty temporary directory so
// that no project's settings or instructions apply, with no stdin.
func run(ctx context.Context, bin string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "vidan-claude-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
