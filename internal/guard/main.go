package guard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// Record is one decision, as the guard logs it. vidan checks after each tool
// result that the call has one, so a hook that failed open stops the run.
type Record struct {
	ToolUseID string `json:"tool_use_id"`
	ToolName  string `json:"tool_name"`
	Allow     bool   `json:"allow"`
	// Write marks a call of the policy's write tool.
	Write  bool   `json:"write,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Path is the file an allowed Edit or Write wrote, resolved: what a fix
	// run's commit may hold beyond the files it changed.
	Path string `json:"path,omitempty"`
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
// written. It reads nothing but its arguments, stdin, the policy file and
// its own log.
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
			return deny("vidan guard: the policy file changed since the run started")
		}
		// Strict: a policy field this guard does not know (written by a
		// newer vidan) is a refusal, never a rule silently dropped.
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return deny("vidan guard: the policy: %v", err)
		}
		if err := p.Validate(); err != nil {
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

// answer applies the call caps to d, logs the final decision and writes the
// CLI's answer. A pass that cannot be logged is a refusal: the run checks
// every call against the log.
func answer(stdout io.Writer, p Policy, in Input, d Decision) int {
	d, err := record(p, in, d)
	if err != nil && d.Allow {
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

// record appends the decision for in to the policy's log and returns it. It
// holds an exclusive lock on the log from reading the earlier records to
// appending, so calls the CLI makes in parallel are counted one at a time:
// a capped call that would go over its cap is turned into a refusal. When
// the log cannot be written, the returned error says so and the decision
// is returned unchanged (answer turns a pass into a refusal).
func record(p Policy, in Input, d Decision) (_ Decision, err error) {
	if p.Log == "" {
		return d, fmt.Errorf("the policy names no log")
	}
	f, err := os.OpenFile(p.Log, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return d, err
	}
	defer func() { err = errors.Join(err, f.Close()) }() // closing also releases the lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return d, fmt.Errorf("locking the log: %w", err)
	}
	if d.Allow {
		if n, capped := p.maxCalls(in.ToolName); capped {
			earlier, err := io.ReadAll(f)
			if err != nil {
				d = deny("vidan guard: reading the log to count calls: %v", err)
			} else {
				limited := limit(in, n, earlier)
				if limited.Allow {
					limited.Path = d.Path
				}
				d = limited
			}
		}
	}
	b, _ := json.Marshal(Record{
		ToolUseID: in.ToolUseID, ToolName: in.ToolName, Allow: d.Allow,
		Write: in.ToolName != "" && in.ToolName == p.WriteTool, Reason: d.Reason, Path: d.Path,
	})
	_, err = f.Write(append(b, '\n'))
	return d, err
}

// limit decides a call that passed Decide but whose tool is capped at n
// calls, from the log's earlier records. The calls counted are the distinct
// tool_use_ids let through before: a hook run again for the same call gets
// the same answer and is not counted twice. It fails closed: a line it
// cannot read, or a call without an id, is a refusal.
func limit(in Input, n int, log []byte) Decision {
	if in.ToolUseID == "" {
		return deny("vidan guard: the call has no tool_use_id, so it cannot be counted against the cap on %s", in.ToolName)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(log), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return deny("vidan guard: a line of the log cannot be read, so the calls of %s cannot be counted", in.ToolName)
		}
		if r.Allow && r.ToolName == in.ToolName {
			seen[r.ToolUseID] = true
		}
	}
	switch {
	case seen[in.ToolUseID]:
		return allow
	case len(seen) >= n:
		return deny("%s may be called at most %d time(s) in this run, and that many calls were already let through", in.ToolName, n)
	}
	return allow
}
