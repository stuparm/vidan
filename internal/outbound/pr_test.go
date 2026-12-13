package outbound

import "testing"

func TestPRBody(t *testing.T) {
	hosts := []string{"github.com", "grafana.example.com"}
	strip := []string{"/home/u/state/runs/job-1/wt-1"}
	for name, tt := range map[string]struct{ in, want string }{
		"plain":           {"Raises the window.", "Raises the window."},
		"generated":       {"Body.\n\n🤖 Generated with [Some Tool](https://example.com/x)\n", "Body."},
		"html":            {"a <img src=x onerror=y> <b>bold</b>", "a &lt;img src=x onerror=y> &lt;b>bold&lt;/b>"},
		"details":         {"<details>\n<summary>Logs</summary>\n\nx\n</details>", "<details>\n<summary>Logs</summary>\n\nx\n</details>"},
		"mention":         {"cc @alice and @acme/infra, mail a@b.com", "cc `@alice` and `@acme/infra`, mail a@b.com"},
		"image":           {"![graph](https://evil.example.net/p.png)", "graph (`https://evil.example.net/p.png`)"},
		"allowed link":    {"[dash](https://grafana.example.com/d/1)", "[dash](https://grafana.example.com/d/1)"},
		"other link":      {"see https://evil.example.net/x.", "see `https://evil.example.net/x`."},
		"local path":      {"In /home/u/state/runs/job-1/wt-1/pkg/a.go:12", "In pkg/a.go:12"},
		"code kept":       {"```\n<b>@alice</b> https://evil.example.net\n```", "```\n<b>@alice</b> https://evil.example.net\n```"},
		"inline code":     {"run `@alice <b>`", "run `@alice <b>`"},
		"issue reference": {"Follows #42.", "Follows #42."},
	} {
		if got := PRBody(tt.in, hosts, strip); got != tt.want {
			t.Errorf("%s: PRBody(%q) =\n%q, want\n%q", name, tt.in, got, tt.want)
		}
	}
	if got := PRTitle("fix(win):\n raise   the window in /home/u/state/runs/job-1/wt-1/win.go", strip); got != "fix(win): raise the window in win.go" {
		t.Errorf("PRTitle = %q", got)
	}
}
