package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Invocation is one headless CLI run whose output is the stream-json event
// stream.
type Invocation struct {
	Bin  string
	Dir  string // working directory
	Env  []string
	Args []string
	// Timeout ends the run: SIGINT first, so that the CLI reports its usage,
	// then a kill after a grace period.
	Timeout time.Duration
	// Events receives every event line as the CLI printed it.
	Events io.Writer
	// OnToolUse is called for each tool call the model makes.
	OnToolUse func(ToolUse)
	// OnToolResult is called for each tool result the CLI returns to the
	// model. An error stops the run, as CheckInit's does: the call broke a
	// rule of the run (ErrAudit).
	OnToolResult func(ToolResult) error
	// CheckInit vets the session the CLI started; an error stops the run
	// before the model's first call has done anything.
	CheckInit func(Init) error
}

// Init is the CLI's system/init event: what the session runs with.
type Init struct {
	Tools          []string                `json:"tools"`
	MCPServers     []json.RawMessage       `json:"mcp_servers"`
	Skills         []json.RawMessage       `json:"skills"`
	SlashCommands  []json.RawMessage       `json:"slash_commands"`
	Plugins        []struct{ Name string } `json:"plugins"`
	PermissionMode string                  `json:"permissionMode"`
	Model          string                  `json:"model"`
	Version        string                  `json:"claude_code_version"`
	Cwd            string                  `json:"cwd"`
}

// ToolUse is one tool call.
type ToolUse struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult is the CLI's result of one tool call.
type ToolResult struct {
	ToolUseID string
	IsError   bool
	Text      string // the result's text, or its first text block
}

// Usage counts tokens.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// Result is the CLI's final result event.
type Result struct {
	Subtype          string                     `json:"subtype"`
	IsError          bool                       `json:"is_error"`
	NumTurns         int                        `json:"num_turns"`
	DurationMS       int64                      `json:"duration_ms"`
	TotalCostUSD     float64                    `json:"total_cost_usd"`
	Result           string                     `json:"result"`
	StructuredOutput json.RawMessage            `json:"structured_output"`
	Usage            Usage                      `json:"usage"`
	ModelUsage       map[string]json.RawMessage `json:"modelUsage"`
}

// grace is how long a run may take to exit after SIGINT before it is
// killed, with every process it started (killTree). A variable for tests.
var grace = 15 * time.Second

// Errors of Run, for errors.Is. Any other error is the CLI's own failure.
var (
	// ErrStopped: ctx ended, for example on Ctrl-C.
	ErrStopped = errors.New("the run was stopped")
	// ErrTimeout: the run did not finish within its timeout.
	ErrTimeout = errors.New("the run timed out")
	// ErrInit: the session was refused by CheckInit, or its init event was
	// unreadable.
	ErrInit = errors.New("the session was stopped before it ran")
	// ErrBudget: the session hit its spending limit.
	ErrBudget = errors.New("the run hit its budget")
	// ErrAudit: OnToolResult stopped the run.
	ErrAudit = errors.New("a tool call broke the run's rules")
)

// Run runs the invocation to its end and returns its init and result
// events. A run that ends without a successful result event is an error; the
// result is returned whenever the CLI printed one, so that what a stopped or
// failed run cost is known. A successful result counts even if ctx or the
// timeout ended the run while the result was on its way.
func Run(ctx context.Context, inv Invocation) (Init, Result, error) {
	parent := ctx
	if inv.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, inv.Timeout)
		defer cancel()
	}
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := exec.CommandContext(runCtx, inv.Bin, inv.Args...)
	cmd.Dir, cmd.Env = inv.Dir, inv.Env
	cmd.Stdin = nil // /dev/null: without stdin the CLI would wait for it
	// Stopping: SIGINT, which the CLI answers by ending its commands and
	// reporting its usage; whatever still runs after the grace is killed,
	// descendants first (killTree). WaitDelay's own kill comes later still.
	exited := make(chan struct{})
	defer close(exited)
	grace := grace // read once, here: the goroutine below can outlive Run
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		go func() {
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case <-t.C:
				killTree(pid)
			case <-exited:
			}
		}()
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = grace + 5*time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 64 << 10}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Init{}, Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Init{}, Result{}, err
	}

	var init Init
	var result *Result
	var initErr, auditErr error
	r := bufio.NewReaderSize(stdout, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if inv.Events != nil {
				_, _ = inv.Events.Write(line)
			}
			var head struct {
				Type    string `json:"type"`
				Subtype string `json:"subtype"`
			}
			if json.Unmarshal(line, &head) == nil {
				switch {
				case head.Type == "system" && head.Subtype == "init":
					if jerr := json.Unmarshal(line, &init); jerr != nil {
						initErr = fmt.Errorf("unreadable init event: %w", jerr)
					} else if inv.CheckInit != nil {
						initErr = inv.CheckInit(init)
					}
					if initErr != nil {
						stop(initErr)
					}
				case head.Type == "assistant" && inv.OnToolUse != nil:
					for _, tu := range toolUses(line) {
						inv.OnToolUse(tu)
					}
				// Once ctx has ended the run is being stopped, and how it ended
				// (stopped, timed out) is what counts, not a late result.
				case head.Type == "user" && inv.OnToolResult != nil && auditErr == nil && ctx.Err() == nil:
					for _, tr := range toolResults(line) {
						if err := inv.OnToolResult(tr); err != nil {
							auditErr = err
							stop(err)
							break
						}
					}
				case head.Type == "result":
					var res Result
					if jerr := json.Unmarshal(line, &res); jerr == nil {
						result = &res
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	var res Result
	if result != nil {
		res = *result
	}
	switch {
	case initErr != nil:
		return init, res, fmt.Errorf("%w: %w", ErrInit, initErr)
	case auditErr != nil:
		return init, res, fmt.Errorf("%w: %w", ErrAudit, auditErr)
	case result != nil && !result.IsError && result.Subtype == "success":
		return init, res, nil
	case parent.Err() != nil:
		return init, res, fmt.Errorf("%w: %w", ErrStopped, context.Cause(parent))
	case ctx.Err() != nil:
		return init, res, fmt.Errorf("%w: the run did not finish within %s", ErrTimeout, inv.Timeout)
	case result == nil:
		return init, res, fmt.Errorf("the CLI exited without a result (%v): %s", waitErr, strings.TrimSpace(stderr.String()))
	case strings.Contains(result.Subtype, "budget"):
		return init, res, fmt.Errorf("%w: the run ended with %s: %s", ErrBudget, result.Subtype, strings.TrimSpace(result.Result))
	}
	return init, res, fmt.Errorf("the run ended with %s: %s", result.Subtype, strings.TrimSpace(result.Result))
}

// toolUses returns the tool calls in an assistant event.
func toolUses(line []byte) []ToolUse {
	var ev struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				ToolUse
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return nil
	}
	var out []ToolUse
	for _, c := range ev.Message.Content {
		if c.Type == "tool_use" {
			out = append(out, c.ToolUse)
		}
	}
	return out
}

// toolResults returns the tool results in a user event.
func toolResults(line []byte) []ToolResult {
	var ev struct {
		Message struct {
			Content []struct {
				Type      string          `json:"type"`
				ToolUseID string          `json:"tool_use_id"`
				IsError   bool            `json:"is_error"`
				Content   json.RawMessage `json:"content"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return nil
	}
	var out []ToolResult
	for _, c := range ev.Message.Content {
		if c.Type != "tool_result" {
			continue
		}
		tr := ToolResult{ToolUseID: c.ToolUseID, IsError: c.IsError}
		var text string
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		switch {
		case json.Unmarshal(c.Content, &text) == nil:
			tr.Text = text
		case json.Unmarshal(c.Content, &blocks) == nil:
			for _, b := range blocks {
				if b.Type == "text" {
					tr.Text = b.Text
					break
				}
			}
		}
		out = append(out, tr)
	}
	return out
}

// limitedBuffer keeps at most max bytes of what is written to it.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// ErrNoStructuredOutput is returned by callers when a successful run carries
// no structured output.
var ErrNoStructuredOutput = errors.New("the run returned no structured output")

// killTree kills root and every process below it, found by parent pid while
// root still runs: the CLI starts each Bash command in a session of its
// own, so no process-group kill reaches them. Parents go before their
// children, so nothing is left to start more; a process that left the tree
// (double-forked) is not found, and a fix run's commit never rests on the
// files such a process could still change.
func killTree(root int) {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	children := map[int][]int{}
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 {
				continue
			}
			pid, err1 := strconv.Atoi(f[0])
			ppid, err2 := strconv.Atoi(f[1])
			if err1 == nil && err2 == nil {
				children[ppid] = append(children[ppid], pid)
			}
		}
	}
	tree := []int{root}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, children[tree[i]]...)
	}
	for _, pid := range tree {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
