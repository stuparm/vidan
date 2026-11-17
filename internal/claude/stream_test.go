package claude

import (
	"bytes"
	"context"
	"strings"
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
	if err == nil || !strings.Contains(err.Error(), "stopped before it ran") {
		t.Errorf("Run = %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the run was not stopped promptly: %s", time.Since(start))
	}
}

func TestRunTimeout(t *testing.T) {
	bin := fakeCLI(t, "exec sleep 30\n")
	_, _, err := Run(context.Background(), Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil), Timeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "did not finish within") {
		t.Errorf("Run = %v", err)
	}
}

func TestRunErrorResult(t *testing.T) {
	bin := fakeCLI(t, `echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"over budget"}'`+"\n")
	_, res, err := Run(context.Background(), Invocation{Bin: bin, Dir: t.TempDir(), Env: Env("/c", nil)})
	if err == nil || !strings.Contains(err.Error(), "error_max_budget_usd") || res.Subtype != "error_max_budget_usd" {
		t.Errorf("Run = %+v, %v", res, err)
	}
}

type badInit struct{}

func (badInit) Error() string { return "bad init" }

var errBad error = badInit{}
