package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/reviewer"
)

// grace is how long vidan waits for a killed source's output to close: a
// process that left the source's process group may still hold it.
const grace = 2 * time.Second

// Ask runs the source once with req and checks its answer. It returns the
// start of what the source wrote to stderr, cleaned, also on an error. When
// ctx ends, the error is ctx's.
func Ask(ctx context.Context, src config.Source, req Request) (Answer, string, error) {
	out, stderr, err := Exec(ctx, src, req)
	if err != nil {
		return Answer{}, stderr, err
	}
	a, err := Parse(out)
	return a, stderr, err
}

// Exec runs the source's command once: req as JSON on stdin, from an empty
// temporary directory, with only HOME, PATH, USER, LOGNAME, LANG and TMPDIR
// of vidan's environment, the source's env and VIDAN_PROTOCOL. It returns
// stdout, and at most MaxStderr bytes of stderr, cleaned of control
// characters.
//
// The command runs in a process group of its own, which is killed when the
// timeout or ctx ends, and once more after the command exits, so that
// nothing it started outlives the poll. Failing (a non-zero exit, a signal),
// timing out, writing more than MaxAnswer bytes and leaving a process that
// holds stdout or stderr open for longer than grace after the exit are
// errors.
func Exec(ctx context.Context, src config.Source, req Request) ([]byte, string, error) {
	if len(src.Exec) == 0 {
		return nil, "", errors.New("the source has no command")
	}
	in, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	dir, err := os.MkdirTemp("", "vidan-source-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(src.Timeout))
	defer cancel()
	cmd := exec.CommandContext(runCtx, src.Exec[0], src.Exec[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, Env(src.Env, src.PassEnv...), bytes.NewReader(in)
	stdout := &capped{max: MaxAnswer}
	stderr := &capped{max: MaxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	cmd.WaitDelay = grace
	err = cmd.Run()
	if cmd.Process != nil {
		// What the command left running in its group. The group's ID stays
		// reserved while any member lives, so this reaches no one else.
		_ = killGroup(cmd.Process.Pid)
	}
	errText := reviewer.Clean(stderr.buf.String())

	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, errText, ctx.Err()
	case err == nil && stdout.over:
		return nil, errText, fmt.Errorf("the source answered more than %d bytes", MaxAnswer)
	case err == nil:
		return stdout.buf.Bytes(), errText, nil
	case runCtx.Err() != nil:
		return nil, errText, fmt.Errorf("the source did not answer within %s%s", src.Timeout, firstLine(errText))
	case errors.Is(err, exec.ErrWaitDelay):
		return nil, errText, fmt.Errorf("the source exited, but a process it started kept its output open%s", firstLine(errText))
	case errors.As(err, &exit):
		return nil, errText, fmt.Errorf("the source failed: %s%s", exit, firstLine(errText))
	}
	return nil, errText, fmt.Errorf("the source could not run: %w", err)
}

// Env is the environment a source gets: only HOME, PATH, USER, LOGNAME, LANG
// and TMPDIR of vidan's own and the variables pass names, when set, then
// extra, then VIDAN_PROTOCOL. Config refuses an extra or a pass that sets
// one of the first six or a VIDAN_ variable.
func Env(extra map[string]string, pass ...string) []string {
	var env []string
	for _, k := range append([]string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "TMPDIR"}, pass...) {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return append(env, fmt.Sprintf("VIDAN_PROTOCOL=%d", Protocol))
}

// killGroup kills the process group pgid; a group already gone is done.
func killGroup(pgid int) error {
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}

// firstLine is ": " and the first non-empty line of s, cut to 200
// characters, or "" when s has none.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return ": " + cut(l, 200)
		}
	}
	return ""
}

// capped keeps at most max bytes and notes that more came. It never fails a
// write, so that the command never blocks on a full pipe.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) > room {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}
