package job

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
)

func lines() config.Fix {
	return config.Fix{Lines: config.FixLines{
		Pushed: "🛠️ Fix pushed: [open the draft PR: {title}]({url})",
		Exists: "🛠️ This alert already has a PR: [#{number} {title}]({url})",
		None:   "🛠️ No fix PR: {reason}",
	}}
}

func TestFixLineText(t *testing.T) {
	f := lines()
	for _, tt := range []struct {
		out  FixOutcome
		want string
	}{
		{FixOutcome{Status: FixPushed, Title: "fix: a", URL: "https://github.com/acme/api/compare/x"}, "🛠️ Fix pushed: [open the draft PR: fix: a](https://github.com/acme/api/compare/x)"},
		{FixOutcome{Status: FixExists, Number: 27, Title: "fix: b", URL: "https://github.com/acme/api/pull/27"}, "🛠️ This alert already has a PR: [#27 fix: b](https://github.com/acme/api/pull/27)"},
		{FixOutcome{Status: FixWouldPublish, Title: "fix: c", Branch: "api-down-1"}, "🔧 Fix ready, not pushed (publish is off): fix: c · branch `api-down-1`"},
		{FixOutcome{Status: FixSkipped, Reason: "the rule is right:\n  nothing to change"}, "🛠️ No fix PR: the rule is right: nothing to change"},
		// Only a skip's reason (the fix session's, or vidan's own) is posted;
		// a hold or a failure posts a fixed phrase, never the detail.
		{FixOutcome{Status: FixHeld, Reason: "it waits for a person: go.mod matches go.mod"}, "🛠️ No fix PR: " + heldLine},
		{FixOutcome{Status: FixFailed, Reason: "the fix could not run: exec: /home/me/run/bin: no such file"}, "🛠️ No fix PR: " + failedLine},
		{FixOutcome{Status: FixSkipped, Reason: strings.Repeat("x", 500)}, "🛠️ No fix PR: " + strings.Repeat("x", 400) + "…"},
	} {
		if got := FixLineText(f, tt.out); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.out.Status, got, tt.want)
		}
	}
}

func TestDeliverFixLine(t *testing.T) {
	sent := `{"message_link":"https://chat.example.com/archives/C1/p5?thread_ts=1.1&cid=C1","message_context":{"message_ts":"5.5","channel_id":"C1"}}`
	ctx := context.Background()
	pipeline := func() config.Pipeline {
		p := dmPipeline()
		p.Deliver = "on"
		pin := "{ref}"
		p.Delivery.ToolArgs[send]["thread_ts"] = guard.Arg{Value: &pin, Required: true}
		f := lines()
		p.Fix = &f
		return p
	}
	out := FixOutcome{Status: FixPushed, Title: "fix: a", URL: "https://chat.example.com/compare"}
	for _, tt := range []struct{ thread, reportRef, want string }{
		{"", "1.1", "1.1"},    // standalone: a reply to the report
		{"9.9", "2.2", "9.9"}, // thread mode: the item's own thread
	} {
		r, jr := jobRunner(t, deliveryCLI(t, true, sent))
		d := newDir(t)
		j := testJob()
		j.Pipeline = pipeline()
		n, del, err := r.DeliverFixLine(ctx, j, d, out, Delivered{Ref: tt.reportRef}, tt.thread, 7)
		if err != nil || n != 9 || del.Status != event.DeliveryPosted {
			t.Fatalf("thread %q: %d %+v %v", tt.thread, n, del, err)
		}
		var pol guard.Policy
		b, _ := os.ReadFile(filepath.Join(d.Path, "deliver-fix", "policy.json"))
		json.Unmarshal(b, &pol)
		if v := pol.MCP[send]["thread_ts"].Value; v == nil || *v != tt.want {
			t.Errorf("thread %q: thread_ts %v, want %s", tt.thread, v, tt.want)
		}
		if msg, _ := os.ReadFile(filepath.Join(d.Context, "message.md")); string(msg) != "🛠️ Fix pushed: [open the draft PR: fix: a](https://chat.example.com/compare)" {
			t.Errorf("text %q", msg)
		}
		evs := jobEvents(t, jr)
		var f event.DeliveryFinished
		json.Unmarshal(evs[len(evs)-1].Data, &f)
		if len(evs) != 2 || f.Kind != event.DeliverFix || f.Thread != tt.want || f.N != 8 {
			t.Errorf("events %d, finished %+v", len(evs), f)
		}
	}
	// No report and no thread: nothing to reply to.
	r, jr := jobRunner(t, deliveryCLI(t, true, sent))
	j := testJob()
	j.Pipeline = pipeline()
	if n, del, err := r.DeliverFixLine(ctx, j, newDir(t), out, Delivered{}, "", 7); err != nil || n != 7 || del.Status != event.DeliveryFailed || len(jobEvents(t, jr)) != 0 {
		t.Errorf("nowhere: %d %+v %v", n, del, err)
	}
	// A forbidden word: refused, nothing posted.
	bad := out
	bad.Title = "projectx fix"
	if _, del, err := r.DeliverFixLine(ctx, j, newDir(t), bad, Delivered{Ref: "1.1"}, "", 7); err != nil || del.Status != event.DeliveryRefused {
		t.Errorf("forbidden: %+v %v", del, err)
	}
}
