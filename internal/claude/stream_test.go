package claude

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const events = `{"type":"system","subtype":"init","tools":["Read","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"m","claude_code_version":"9.9.9"}
{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","name":"Read","input":{"file_path":"/x/a.go"}}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":2,"total_cost_usd":0.25,"structured_output":{"summary":"ok"}}
`

func TestRun(t *testing.T) {
	bin := fakeCLI(t, "cat <<'EOF'\n"+events+"EOF\n")
	var log bytes.Buffer
	var tools []string
	init, res, err := Run(context.Background(), Invocation{
		Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil), Events: &log,
		OnToolUse: func(tu ToolUse) { tools = append(tools, tu.Name+" "+string(tu.Input)) },
		CheckInit: func(i Init) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if init.Version != "9.9.9" || res.NumTurns != 2 || res.TotalCostUSD != 0.25 || string(res.StructuredOutput) != `{"summary":"ok"}` {
		t.Errorf("init %+v, result %+v", init, res)
	}
	if len(tools) != 1 || !strings.HasPrefix(tools[0], `Read {"file_path":"/x/a.go"}`) {
		t.Errorf("tools = %v", tools)
	}
	if log.String() != events {
		t.Errorf("events log differs:\n%s", log.String())
	}
}

func TestRunStopsOnBadInit(t *testing.T) {
	// The fake prints the init, then would run long: the check must stop it.
	bin := fakeCLI(t, "echo '"+strings.SplitN(events, "\n", 2)[0]+"'\nexec sleep 30\necho '{\"type\":\"result\",\"subtype\":\"success\"}'\n")
	start := time.Now()
	_, _, err := Run(context.Background(), Invocation{
		Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil),
		CheckInit: func(i Init) error { return errBad },
	})
	if !errors.Is(err, ErrInit) || !strings.Contains(err.Error(), "stopped before it ran") {
		t.Errorf("Run = %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the run was not stopped promptly: %s", time.Since(start))
	}
}

func TestRunTimeout(t *testing.T) {
	bin := fakeCLI(t, "exec sleep 30\n")
	_, _, err := Run(context.Background(), Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil), Timeout: 300 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) || errors.Is(err, ErrStopped) || !strings.Contains(err.Error(), "did not finish within") {
		t.Errorf("Run = %v", err)
	}
}

func TestRunStopped(t *testing.T) {
	// The fake answers SIGINT the way the CLI does: with an error result
	// that still carries what the session cost. Its sleep must not hold
	// stdout, or the read would wait for it.
	bin := fakeCLI(t, `trap 'echo "{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"num_turns\":4,\"total_cost_usd\":0.1}"; kill $p; exit 0' INT
sleep 30 >/dev/null & p=$!
wait
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, res, err := Run(ctx, Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil), Timeout: time.Minute})
	if !errors.Is(err, ErrStopped) || errors.Is(err, ErrTimeout) {
		t.Errorf("Run = %v, want stopped", err)
	}
	if res.NumTurns != 4 || res.TotalCostUSD != 0.1 {
		t.Errorf("result = %+v, want the one printed after SIGINT", res)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the run was not stopped promptly: %s", time.Since(start))
	}
}

func TestRunSuccessAfterStop(t *testing.T) {
	// A successful result that arrives after the stop counts.
	bin := fakeCLI(t, `trap 'echo "{\"type\":\"result\",\"subtype\":\"success\",\"structured_output\":{}}"; kill $p; exit 0' INT
sleep 30 >/dev/null & p=$!
wait
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if _, _, err := Run(ctx, Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil)}); err != nil {
		t.Errorf("Run = %v, want the success", err)
	}
}

func TestRunErrorResult(t *testing.T) {
	bin := fakeCLI(t, `echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"over budget"}'`+"\n")
	_, res, err := Run(context.Background(), Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil)})
	if !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "error_max_budget_usd") || res.Subtype != "error_max_budget_usd" {
		t.Errorf("Run = %+v, %v", res, err)
	}
}

type badInit struct{}

func (badInit) Error() string { return "bad init" }

var errBad error = badInit{}

func TestRunAudit(t *testing.T) {
	// The fake reports two tool results, then would run long: the audit
	// stops it at the second.
	lines := []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u1","name":"Read","input":{}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"ok"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u2","is_error":true,"content":[{"type":"text","text":"<tool_use_error>bad</tool_use_error>"}]}]}}`,
	}
	script := ""
	for _, l := range lines {
		script += "echo '" + l + "'\n"
	}
	bin := fakeCLI(t, script+"exec sleep 30\n")
	var seen []ToolResult
	var ids []string
	start := time.Now()
	_, _, err := Run(context.Background(), Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil),
		OnToolUse: func(tu ToolUse) { ids = append(ids, tu.ID) },
		OnToolResult: func(tr ToolResult) error {
			seen = append(seen, tr)
			if tr.ToolUseID == "u2" {
				return errBad
			}
			return nil
		}})
	if !errors.Is(err, ErrAudit) || !errors.Is(err, errBad) {
		t.Errorf("Run = %v, want the audit's error", err)
	}
	if len(seen) != 2 || seen[0].Text != "ok" || !seen[1].IsError || seen[1].Text != "<tool_use_error>bad</tool_use_error>" || len(ids) != 1 || ids[0] != "u1" {
		t.Errorf("results %+v, ids %v", seen, ids)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the audit did not stop the run promptly: %s", time.Since(start))
	}
}

// TestRunKillsTree: a CLI that ignores SIGINT is killed after the grace,
// and so is what it started, in a session of its own as the CLI starts
// Bash commands (perl's setsid), and that process's own child.
func TestRunKillsTree(t *testing.T) {
	old := grace
	grace = 300 * time.Millisecond
	t.Cleanup(func() { grace = old })
	pids := filepath.Join(t.TempDir(), "pids")
	bin := fakeCLI(t, `trap '' INT
perl -e 'use POSIX; POSIX::setsid(); $SIG{INT}="IGNORE"; my $c = fork(); if ($c == 0) { $SIG{INT}="IGNORE"; sleep 60; exit } open(my $f, ">", "`+pids+`"); print $f "$$ $c\n"; close $f; sleep 60' >/dev/null 2>&1 &
sleep 60
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(700*time.Millisecond, cancel)
	if _, _, err := Run(ctx, Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil), Timeout: time.Minute}); !errors.Is(err, ErrStopped) {
		t.Errorf("Run = %v, want stopped", err)
	}
	b, err := os.ReadFile(pids)
	if err != nil {
		t.Fatalf("the fake started nothing: %v", err)
	}
	for _, f := range strings.Fields(string(b)) {
		pid, _ := strconv.Atoi(f)
		gone := false
		for i := 0; i < 40 && !gone; i++ { // a killed process is reaped by launchd shortly after
			gone = syscall.Kill(pid, 0) == syscall.ESRCH
			if !gone {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !gone {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("process %d outlived the run", pid)
		}
	}
}
