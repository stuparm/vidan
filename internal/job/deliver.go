package job

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/outbound"
	"github.com/stuparm/vidan/internal/session"
	"github.com/stuparm/vidan/internal/skillset"
)

// Withheld replaces an overview that vidan will not post.
const Withheld = "_The overview was withheld._"

// NoThread is why a thread-mode delivery wrote nothing: it had no thread to
// reply in.
const NoThread = "the item's own message was not found: in thread mode nothing is posted without it"

// refRE is the shape of a reference the investigation may return.
var refRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

var labelVar = regexp.MustCompile(`\{labels\.([A-Za-z0-9_.-]{1,63})\}`)

// Message is the text a job delivers: the title line vidan builds from the
// group's first item and the link the investigation found, then the
// investigation's summary, redacted (Redact) and made safe for the chat
// (outbound.Chat). The
// summary is replaced by Withheld when the text holds a forbidden word,
// which is returned too.
func Message(p config.Pipeline, j Job, inv *Investigation, events string) (text, forbidden string, err error) {
	title, err := titleLine(p.Delivery, j, inv, events)
	if err != nil {
		return "", "", err
	}
	join := func(body string) string {
		if title == "" {
			return body
		}
		return title + "\n\n" + body
	}
	text = outbound.Chat(Redact(p, join(strings.TrimSpace(inv.Summary))), p.LinkHosts, p.Delivery.MessageCap)
	if w, found := outbound.Forbidden(text, p.Forbidden...); found {
		// The title line is posted either way: it is redacted too.
		return outbound.Chat(Redact(p, join(Withheld)), p.LinkHosts, p.Delivery.MessageCap), w, nil
	}
	return text, "", nil
}

// Redacted replaces what a pipeline's redact expressions match.
const Redacted = "[redacted]"

// Redact replaces every match of the pipeline's redact expressions in text
// with Redacted. Config has checked that they compile; one that does not is
// skipped.
func Redact(p config.Pipeline, text string) string {
	for _, expr := range p.Redact {
		if re, err := regexp.Compile(expr); err == nil {
			text = re.ReplaceAllLiteralString(text, Redacted)
		}
	}
	return text
}

// titleLine fills the delivery's title template: Title with {link} when the
// investigation's reference occurs in a result of the link's read tool,
// otherwise TitleMissing with the item's url.
func titleLine(d config.Delivery, j Job, inv *Investigation, events string) (string, error) {
	var labels map[string]string
	url := ""
	if len(j.Items) > 0 {
		labels = j.Items[0].Labels
	}
	for _, it := range j.Items {
		if it.URL != "" {
			url = it.URL
			break
		}
	}
	fill := func(tmpl string, vars map[string]string) string {
		tmpl = labelVar.ReplaceAllStringFunc(tmpl, func(m string) string {
			if v, ok := labels[labelVar.FindStringSubmatch(m)[1]]; ok && v != "" {
				return v
			}
			return "unknown"
		})
		for k, v := range vars {
			tmpl = strings.ReplaceAll(tmpl, "{"+k+"}", v)
		}
		return tmpl
	}
	if d.Title != "" {
		link, err := MessageLink(d, labels, inv, events)
		if err != nil {
			return "", err
		}
		if link != "" {
			return fill(d.Title, map[string]string{"link": link}), nil
		}
	}
	if d.TitleMissing != "" {
		return fill(d.TitleMissing, map[string]string{"url": url}), nil
	}
	if !strings.Contains(d.Title, "{link}") {
		return fill(d.Title, nil), nil
	}
	return "", nil
}

// MessageLink is the link to the item's message the investigation found:
// built from its reference when a result of the delivery link's read tool
// holds it, empty otherwise.
func MessageLink(d config.Delivery, labels map[string]string, inv *Investigation, events string) (string, error) {
	ref, err := MessageRef(d, inv, events)
	if err != nil || ref == "" {
		return "", err
	}
	link := strings.ReplaceAll(d.Link.URL, "{ref_digits}", strings.ReplaceAll(ref, ".", ""))
	return strings.ReplaceAll(link, "{ref}", ref), nil
}

// MessageRef is the reference of the item's message the investigation
// returned, when a result of the delivery link's read tool holds it (the
// model did not make it up); empty otherwise.
func MessageRef(d config.Delivery, inv *Investigation, events string) (string, error) {
	if d.Link == nil || inv == nil || !refRE.MatchString(inv.Ref) {
		return "", nil
	}
	found, err := inResults(events, d.Link.Tool, inv.Ref)
	if err != nil || !found {
		return "", err
	}
	return inv.Ref, nil
}

// streamLine is the part of a session's stream-json line that tool calls
// and their results are read from.
type streamLine struct {
	Type    string `json:"type"`
	Message struct {
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	} `json:"message"`
}

// toolResults returns the text of the results of a session's calls of tool
// (all tools when empty), by tool_use_id, from its events.jsonl.
func toolResults(events, tool string) (map[string]string, error) {
	f, err := os.Open(events)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer f.Close()
	calls := map[string]bool{}
	results := map[string]string{}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		var l streamLine
		if json.Unmarshal(line, &l) == nil {
			for _, c := range l.Message.Content {
				switch {
				case c.Type == "tool_use" && (tool == "" || c.Name == tool):
					calls[c.ID] = true
				case c.Type == "tool_result" && calls[c.ToolUseID] && !c.IsError:
					results[c.ToolUseID] = resultText(c.Content)
				}
			}
		}
		if err != nil {
			break
		}
	}
	return results, nil
}

// resultText is a tool result's text: a string, or its text blocks joined.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

// inResults reports whether a result of tool in the session's events holds
// ref.
func inResults(events, tool, ref string) (bool, error) {
	results, err := toolResults(events, tool)
	if err != nil {
		return false, err
	}
	for _, text := range results {
		if strings.Contains(text, ref) {
			return true, nil
		}
	}
	return false, nil
}

// Delivered is how a delivery ended.
type Delivered struct {
	Status        string // an event.Delivery* status
	Ref, URL      string // where the text went, from the write tool's result
	Reason        string
	AllowedWrites int
	TextSHA       string
}

// deliverPrompt is the delivery session's task; the text is in message.md.
const deliverPrompt = `Connector tools load a few seconds after you start. First run ` + "`python3 %[1]s`" + ` once (it waits 5 seconds). Then load ` + "`%[2]s`" + ` with ToolSearch (query ` + "`select:%[2]s`" + `); if it is not there, run the wait script again and retry, at most %[3]d times in total.

The file ` + "`message.md`" + ` in your working directory holds the exact text to post. Read it, then call ` + "`%[2]s`" + ` once with %[4]s, and %[5]s = the file's content exactly, character for character: keep every character, line break, emoji, backslash and pipe as it is, and add or drop nothing. The Read tool shows line numbers and a tab before each line; they are not part of the text. If the call is refused, read the reason, fix what it names and try again. Then stop, and say in one line what the tool returned.
`

// Deliver posts text with the pipeline's delivery session: a session with
// the delivery stage's model and limits, Read limited to the job's context,
// the wait script, and the write tool with every argument pinned (the text
// as {message}). Whether it posted comes from the guard's log, never from
// the session's words: one allowed write is posted (where, from the tool's
// result), none is failed, and a write allowed whose result never came
// (the session was stopped) is unknown: it may have been written.
//
// to says where: its Ref is the thread to reply in (a message's
// reference): the write tool's arguments pinned to {ref} get it, and without
// a thread they are dropped, so the session can only post a new message. In
// thread mode there is no new message: without a thread nothing runs and
// nothing is written. Its Key is the item's, for arguments pinned to {key}.
func Deliver(ctx context.Context, env Env, d *Dir, p config.Pipeline, set skillset.Set, text string, to Target) (Stage, Delivered, error) {
	return deliverIn(ctx, env, d, p, set, text, to, event.StageDeliver)
}

// Target is where a delivery writes: Ref, the thread to reply in (empty: a
// new message), and Key, the item's key (a ticket's comment tool writes to
// that ticket through an argument pinned to {key}). URL is the item's own
// page: the link of a posted write whose result names none.
type Target struct{ Ref, Key, URL string }

// TargetOf is the target of job j's deliveries replying in thread ref: its
// first item's key and page.
func TargetOf(j Job, ref string) Target {
	t := Target{Ref: ref, Key: j.Group}
	if len(j.Items) > 0 {
		t.Key, t.URL = j.Items[0].Key, j.Items[0].URL
	}
	return t
}

// deliverIn is Deliver with the session in d's directory name: a job's
// second delivery (its fix line) gets a directory of its own.
func deliverIn(ctx context.Context, env Env, d *Dir, p config.Pipeline, set skillset.Set, text string, to Target, name string) (Stage, Delivered, error) {
	ref := to.Ref
	dl := p.Delivery
	stage := Stage{Name: event.StageDeliver, Dir: filepath.Join(d.Path, name)}
	sum := sha256.Sum256([]byte(text))
	out := Delivered{TextSHA: hex.EncodeToString(sum[:])}
	if dl.Thread && ref == "" {
		out.Status, out.Reason = event.DeliveryFailed, NoThread
		return stage, out, nil
	}
	if err := os.WriteFile(filepath.Join(d.Context, "message.md"), []byte(text), 0o600); err != nil {
		return stage, out, err
	}
	if err := copySkills(d, set); err != nil {
		return stage, out, err
	}
	st := dl.Stage
	st.ToolArgs = map[string]guard.Args{}
	textArg := ""
	var pinned []string
	for _, t := range st.Tools {
		args := dl.ToolArgs[t]
		if t == dl.WriteTool {
			if ref == "" {
				args = maps.Clone(args)
				maps.DeleteFunc(args, func(_ string, a guard.Arg) bool { return a.Value != nil && *a.Value == "{ref}" })
			}
			bound, err := args.Bind(map[string]string{"message": text, "ref": ref, "key": to.Key})
			if err != nil {
				return stage, out, err
			}
			for _, k := range slices.Sorted(func(yield func(string) bool) {
				for k := range args {
					if !yield(k) {
						return
					}
				}
			}) {
				if v := args[k].Value; v != nil && *v == "{message}" {
					textArg = k
				} else if v != nil {
					pinned = append(pinned, fmt.Sprintf("%s `%s`", k, *bound[k].Value))
				}
			}
			args = bound
		}
		st.ToolArgs[t] = args
	}
	tools, err := buildStageTools(d, set, st, []string{d.Context}, false)
	if err != nil {
		return stage, out, err
	}
	tools.policy.WriteTool, tools.policy.Forbidden = dl.WriteTool, p.Forbidden
	spec := session.Spec{
		Bin: env.Claude.Bin, ConfigDir: env.Claude.ConfigDir, Model: st.Model, Effort: st.Effort, MaxBudgetUSD: st.MaxBudgetUSD,
		Timeout: time.Duration(st.Timeout), CLIVersion: env.CLIVersion, Guard: env.Guard,
		Dir: stage.Dir, Cwd: d.Context, Tmp: d.Tmp, Zdot: d.Zdot,
		Prompt:       fmt.Sprintf(deliverPrompt, tools.wait, dl.WriteTool, waitCalls, strings.Join(pinned, ", "), textArg),
		Instructions: "You post one message that is given to you, exactly as it is. You write nothing else anywhere.\n\n" + set.Text,
		Policy:       tools.policy, Env: st.Env,
	}
	if env.Progress != nil {
		spec.Progress = session.Progress(env.Progress, d.Context)
	}
	res, runErr := session.Run(ctx, spec)
	stage.Session = res
	stage.setOutcome(runErr)

	writes, err := allowedWrites(filepath.Join(stage.Dir, "guard.jsonl"))
	if err != nil {
		return stage, out, err
	}
	out.AllowedWrites = len(writes)
	results, err := toolResults(filepath.Join(stage.Dir, "events.jsonl"), dl.WriteTool)
	if err != nil {
		return stage, out, err
	}
	switch {
	case len(writes) == 0:
		out.Status, out.Reason = event.DeliveryFailed, "the session made no allowed write"
		if runErr != nil {
			out.Reason = runErr.Error()
		}
	case len(writes) > 1:
		out.Status, out.Reason = event.DeliveryUnknown, fmt.Sprintf("the guard let %d writes through", len(writes))
	default:
		text, ok := results[writes[0]]
		if !ok {
			out.Status, out.Reason = event.DeliveryUnknown, "the write was allowed but its result never came"
			break
		}
		out.Status = event.DeliveryPosted
		out.Ref, out.URL = writeResult(text)
		if out.URL == "" && pinsKey(dl) {
			out.URL = to.URL // written on the item's own page, such as a comment
		}
	}
	result := struct {
		Delivered
		Error string `json:"error,omitempty"`
	}{out, stage.Error}
	if stage.ResultSHA, err = saveResult(stage.Dir, result); err != nil {
		return stage, out, err
	}
	return stage, out, nil
}

// allowedWrites returns the tool_use_ids of the write calls the guard let
// through, from its log.
func allowedWrites(log string) ([]string, error) {
	b, err := os.ReadFile(log)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, line := range strings.Split(string(b), "\n") {
		var r guard.Record
		if json.Unmarshal([]byte(line), &r) == nil && r.Write && r.Allow && !slices.Contains(ids, r.ToolUseID) {
			ids = append(ids, r.ToolUseID)
		}
	}
	return ids, nil
}

// writeResult reads where a chat send tool's result says the message went:
// its link, and its timestamp as the reference.
func writeResult(text string) (ref, url string) {
	var r struct {
		MessageLink    string `json:"message_link"`
		MessageContext struct {
			MessageTS string `json:"message_ts"`
		} `json:"message_context"`
	}
	if json.Unmarshal([]byte(text), &r) != nil {
		return "", ""
	}
	return r.MessageContext.MessageTS, r.MessageLink
}
