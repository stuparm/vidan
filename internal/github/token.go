package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Token returns the token vidan uses for GitHub: $GITHUB_TOKEN if set, else
// the token of the GitHub CLI (gh auth token). The token never appears in
// errors or logs.
func Token(ctx context.Context) (string, error) {
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t, nil
	}
	gh, err := exec.LookPath("gh")
	if err != nil {
		return "", errors.New("github: no token: set GITHUB_TOKEN or log in with the GitHub CLI (gh auth login)")
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, gh, "auth", "token")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("github: gh auth token: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	t := strings.TrimSpace(stdout.String())
	if t == "" {
		return "", errors.New("github: gh auth token printed no token")
	}
	return t, nil
}
