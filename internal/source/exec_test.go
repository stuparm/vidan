package source

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
)

// script writes an executable sh script and returns a source that runs it
// with OUT set to a directory the test reads afterwards.
func script(t *testing.T, body string) (config.Source, string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "source.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return config.Source{Exec: []string{path, "--flag", "a b"}, Every: config.Span(time.Minute),
		Timeout: config.Span(5 * time.Second), Env: map[string]string{"OUT": out}}, out
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const empty = `{"items":[],"complete":true}`

func TestExecRequestAndEnvironment(t *testing.T) {
	t.Setenv("VIDAN_TEST_CANARY", "must not reach the source")
	src, out := script(t, `cat > "$OUT/request"
env > "$OUT/env"
pwd -P > "$OUT/pwd"
ls -A > "$OUT/ls"
printf '%s\n' "$@" > "$OUT/args"
echo '`+empty+`'`)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	answer, stderr, err := Exec(context.Background(), src, Request{Op: "poll", Protocol: Protocol, Cursor: "c0", Now: now})
	if err != nil {
		t.Fatal(err, stderr)
	}
	if strings.TrimSpace(string(answer)) != empty {
		t.Errorf("answer %q", answer)
	}
	var req Request
	if err := json.Unmarshal([]byte(read(t, filepath.Join(out, "request"))), &req); err != nil {
		t.Fatal(err)
	}
	if req.Op != "poll" || req.Protocol != 1 || req.Cursor != "c0" || !req.Now.Equal(now) {
		t.Errorf("request %+v", req)
	}
	if got := read(t, filepath.Join(out, "args")); got != "--flag\na b\n" {
		t.Errorf("args %q, want them as they are", got)
	}
	// Only the basics, the source's env, VIDAN_PROTOCOL, and what sh adds.
	allowed := map[string]bool{"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "LANG": true, "TMPDIR": true,
		"OUT": true, "VIDAN_PROTOCOL": true, "PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}
	env := read(t, filepath.Join(out, "env"))
	for _, line := range strings.Split(strings.TrimSpace(env), "\n") {
		name, _, _ := strings.Cut(line, "=")
		if !allowed[name] {
			t.Errorf("the source got %s", name)
		}
	}
	if !strings.Contains(env, "VIDAN_PROTOCOL=1\n") || !strings.Contains(env, "OUT="+out+"\n") {
		t.Errorf("env %q", env)
	}
	if strings.Contains(env, "VIDAN_TEST_CANARY") {
		t.Error("vidan's own environment reached the source")
	}
	// An empty directory of its own, removed after the poll.
	dir := strings.TrimSpace(read(t, filepath.Join(out, "pwd")))
	if got := read(t, filepath.Join(out, "ls")); got != "" {
		t.Errorf("the working directory held %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the working directory %s is still there: %v", dir, err)
	}
}

func TestExecFailures(t *testing.T) {
	t.Run("exit status", func(t *testing.T) {
		src, _ := script(t, "echo; echo '  boom \x1b[31m' >&2; echo second >&2; exit 3")
		_, stderr, err := Exec(context.Background(), src, Request{})
		if err == nil || !strings.Contains(err.Error(), "exit status 3: boom [31m") {
			t.Errorf("err %v", err)
		}
		if strings.Contains(stderr, "\x1b") || !strings.Contains(stderr, "second") {
			t.Errorf("stderr %q, want it cleaned and whole", stderr)
		}
	})
	t.Run("killed", func(t *testing.T) {
		src, _ := script(t, "kill -9 $$")
		if _, _, err := Exec(context.Background(), src, Request{}); err == nil || !strings.Contains(err.Error(), "signal: killed") {
			t.Errorf("err %v", err)
		}
	})
	t.Run("not executable", func(t *testing.T) {
		src := config.Source{Exec: []string{filepath.Join(t.TempDir(), "missing")}, Timeout: config.Span(time.Second)}
		if _, _, err := Exec(context.Background(), src, Request{}); err == nil || !strings.Contains(err.Error(), "could not run") {
			t.Errorf("err %v", err)
		}
	})
	t.Run("answer too big", func(t *testing.T) {
		src, _ := script(t, "head -c 9000000 /dev/zero")
		if _, _, err := Exec(context.Background(), src, Request{}); err == nil || !strings.Contains(err.Error(), "more than 8388608 bytes") {
			t.Errorf("err %v", err)
		}
	})
	t.Run("stderr capped", func(t *testing.T) {
		src, _ := script(t, "head -c 100000 /dev/zero | tr '\\0' e >&2; echo '"+empty+"'")
		_, stderr, err := Exec(context.Background(), src, Request{})
		if err != nil || len(stderr) != MaxStderr {
			t.Errorf("stderr of %d bytes, %v", len(stderr), err)
		}
	})
	t.Run("no command", func(t *testing.T) {
		if _, _, err := Exec(context.Background(), config.Source{}, Request{}); err == nil {
			t.Error("no error")
		}
	})
}

// gone waits until pid is no process (a killed child is reaped by init).
func gone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("process %d outlived the poll", pid)
}

func pidIn(t *testing.T, path string) int {
	t.Helper()
	var pid int
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
			if pid, err = strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// TestExecTimeoutKillsGroup: on a timeout the whole process group dies, the
// source's children too (this one also holds stdout open).
func TestExecTimeoutKillsGroup(t *testing.T) {
	src, out := script(t, `sleep 300 &
echo $! > "$OUT/child"
sleep 300`)
	src.Timeout = config.Span(300 * time.Millisecond)
	start := time.Now()
	_, _, err := Exec(context.Background(), src, Request{})
	if err == nil || !strings.Contains(err.Error(), "did not answer within 300ms") {
		t.Errorf("err %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s", took)
	}
	gone(t, pidIn(t, filepath.Join(out, "child")))
}

// TestExecChildLeftRunning: a child the source leaves running in its group
// is killed after the source exits.
func TestExecChildLeftRunning(t *testing.T) {
	src, out := script(t, `sleep 300 >/dev/null 2>&1 </dev/null &
echo $! > "$OUT/child"
echo '`+empty+`'`)
	if _, _, err := Exec(context.Background(), src, Request{}); err != nil {
		t.Fatal(err)
	}
	gone(t, pidIn(t, filepath.Join(out, "child")))
}

// TestExecChildHoldsStdout: a child that keeps stdout open after the source
// exits makes the poll wait only for the grace, and fail; the child dies with
// the group, unless it left it.
func TestExecChildHoldsStdout(t *testing.T) {
	t.Run("in the group", func(t *testing.T) {
		src, out := script(t, `sleep 300 &
echo $! > "$OUT/child"
echo '`+empty+`'`)
		start := time.Now()
		if _, _, err := Exec(context.Background(), src, Request{}); err == nil || !strings.Contains(err.Error(), "kept its output open") {
			t.Errorf("err %v", err)
		}
		if took := time.Since(start); took > grace+time.Second {
			t.Errorf("took %s", took)
		}
		gone(t, pidIn(t, filepath.Join(out, "child")))
	})
	t.Run("out of the group", func(t *testing.T) {
		perl, err := exec.LookPath("perl")
		if err != nil {
			t.Skip("no perl to start a new session with")
		}
		src, out := script(t, perl+` -MPOSIX -e 'POSIX::setsid(); open(my $f, ">", "$ENV{OUT}/child"); print $f "$$\n"; close($f); sleep 300' &
echo '`+empty+`'`)
		start := time.Now()
		_, _, err = Exec(context.Background(), src, Request{})
		took := time.Since(start)
		pid := pidIn(t, filepath.Join(out, "child"))
		syscall.Kill(pid, syscall.SIGKILL) // it left the group: vidan cannot reach it
		if err == nil || !strings.Contains(err.Error(), "kept its output open") {
			t.Errorf("err %v", err)
		}
		if took > grace+time.Second {
			t.Errorf("took %s", took)
		}
	})
}

func TestExecCancelled(t *testing.T) {
	src, _ := script(t, "sleep 300")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, _, err := Exec(ctx, src, Request{}); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

func TestAsk(t *testing.T) {
	src, _ := script(t, `echo warn >&2; echo '{"complete":true,"items":[{"key":"k","occurred_at":"2026-12-07T10:00:00Z"}]}'`)
	a, stderr, err := Ask(context.Background(), src, Request{})
	if err != nil || len(a.Items) != 1 || strings.TrimSpace(stderr) != "warn" {
		t.Errorf("%+v %q %v", a, stderr, err)
	}
	src, _ = script(t, `echo '{"complete":false,"items":[]}'`)
	if _, _, err := Ask(context.Background(), src, Request{}); !errors.Is(err, ErrStream) {
		t.Errorf("err %v", err)
	}
}

// TestExecPassEnv: the variables pass_env names reach the source when they
// are set; nothing else of vidan's environment does.
func TestExecPassEnv(t *testing.T) {
	t.Setenv("SOURCE_TEST_KEY", "k1")
	t.Setenv("VIDAN_TEST_CANARY", "must not reach the source")
	src, out := script(t, `env > "$OUT/env"
echo '`+empty+`'`)
	src.PassEnv = []string{"SOURCE_TEST_KEY", "SOURCE_TEST_UNSET"}
	if _, stderr, err := Exec(context.Background(), src, Request{Op: "poll", Protocol: Protocol, Now: time.Now()}); err != nil {
		t.Fatal(err, stderr)
	}
	env := read(t, filepath.Join(out, "env"))
	if !strings.Contains(env, "SOURCE_TEST_KEY=k1\n") || strings.Contains(env, "SOURCE_TEST_UNSET") || strings.Contains(env, "VIDAN_TEST_CANARY") {
		t.Errorf("env %q", env)
	}
}
