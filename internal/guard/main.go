package guard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Record is one decision, as the guard logs it. vidan checks after each tool
// result that the call has one, so a hook that failed open stops the run.
type Record struct {
	ToolUseID string `json:"tool_use_id"`
	ToolName  string `json:"tool_name"`
	Allow     bool   `json:"allow"`
	Reason    string `json:"reason,omitempty"`
}

// maxInput bounds the hook input the guard reads.
const maxInput = 16 << 20

// decide is Decide; tests replace it.
var decide = Decide

// Main is `vidan guard <policy file> <policy sha256>`: it reads the hook's
// input on stdin and answers on stdout. It refuses on any error, and never
// exits 1, which the CLI would read as "go on": a pass is exit 0 with
// nothing on stdout, a refusal exit 0 with the CLI's deny answer, and exit 2
// (which the CLI also reads as a refusal) only when stdout cannot be
// written. It reads nothing but its arguments, stdin and the policy file.
func Main(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	var p Policy
	var in Input
	defer func() {
		if r := recover(); r != nil {
			code = answer(stdout, p, in, Decision{Reason: fmt.Sprintf("vidan guard failed: %v", r)})
		}
	}()
	d := func() Decision {
		if len(args) != 2 {
			return deny("vidan guard: usage: vidan guard <policy file> <policy sha256>")
		}
		b, err := os.ReadFile(args[0])
		if err != nil {
			return deny("vidan guard: reading the policy: %v", err)
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != args[1] {
			return deny("vidan guard: the policy file changed since the review started")
		}
		if err := json.Unmarshal(b, &p); err != nil {
			return deny("vidan guard: the policy: %v", err)
		}
		raw, err := io.ReadAll(io.LimitReader(stdin, maxInput))
		if err != nil {
			return deny("vidan guard: reading the call: %v", err)
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return deny("vidan guard: the call is not JSON: %v", err)
		}
		return decide(p, in)
	}()
	return answer(stdout, p, in, d)
}

// answer logs d and writes the CLI's answer. A decision that cannot be
// logged is a refusal: the run checks every call against the log.
func answer(stdout io.Writer, p Policy, in Input, d Decision) int {
	if err := logRecord(p.Log, Record{ToolUseID: in.ToolUseID, ToolName: in.ToolName, Allow: d.Allow, Reason: d.Reason}); err != nil && d.Allow {
		d = Decision{Reason: fmt.Sprintf("vidan guard: logging the decision: %v", err)}
	}
	if d.Allow {
		return 0
	}
	out := map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": d.Reason,
	}}
	b, _ := json.Marshal(out)
	if _, err := stdout.Write(append(b, '\n')); err != nil {
		return 2
	}
	return 0
}

func logRecord(path string, r Record) error {
	if path == "" {
		return fmt.Errorf("the policy names no log")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(r)
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}
