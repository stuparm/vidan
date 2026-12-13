package oneshot

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/skillset"
)

var update = flag.Bool("update", false, "rewrite the golden files of the snapshot tests")

// TestSessionSnapshot pins what a review with tools and a bug pass hands the
// CLI: each session's arguments and environment, its policy.json and its
// settings.json, with the test's temporary paths and the policy's hash
// replaced by placeholders. Moving the session code must not change a byte
// of it (go test -run TestSessionSnapshot -update rewrites the golden file).
func TestSessionSnapshot(t *testing.T) {
	in, _, _ := toolsFixture(t, "")
	out := t.TempDir()
	passInit := `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"m-1","claude_code_version":"9.9.9"}`
	reviewInit := `{"type":"system","subtype":"init","tools":["Read","Grep","Glob","Bash","ToolSearch","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","model":"m-1","claude_code_version":"9.9.9"}`
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"*bugpass/instructions.md*) printf '%s\\0' \"$@\" > " + out + "/args-pass; env > " + out + "/env-pass; echo '" + passInit + "'; " +
		"echo '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1,\"structured_output\":{\"candidates\":[]}}' ;;\n" +
		"*) printf '%s\\0' \"$@\" > " + out + "/args-review; env > " + out + "/env-review; echo '" + reviewInit + "'; " +
		"echo '{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1,\"structured_output\":{\"summary\":\"ok\",\"findings\":[],\"sections\":[],\"not_checked\":[]}}' ;;\n" +
		"esac\n"
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	in.Claude.Bin = bin
	in.CLIVersion = "9.9.9"
	in.BugPass = &BugPassInput{Config: config.BugPass{Effort: "high", MaxBudgetUSD: 2, Timeout: config.Span(30 * time.Second)},
		Rules: []skillset.Skill{{Name: "general", Raw: []byte("# general rules\n")}}}
	if _, err := Review(context.Background(), in); err != nil {
		t.Fatal(err)
	}

	review := filepath.Join(in.Run.Dir, "review")
	var b strings.Builder
	for _, s := range []struct{ name, args, env, dir string }{
		{"bug pass", "args-pass", "env-pass", filepath.Join(review, "bugpass")},
		{"review", "args-review", "env-review", review},
	} {
		b.WriteString("== " + s.name + " arguments\n")
		for _, a := range readArgs(t, filepath.Join(out, s.args)) {
			b.WriteString(a + "\n--\n")
		}
		b.WriteString("== " + s.name + " environment\n")
		envRaw, err := os.ReadFile(filepath.Join(out, s.env))
		if err != nil {
			t.Fatal(err)
		}
		var env []string
		for _, line := range strings.Split(strings.TrimSpace(string(envRaw)), "\n") {
			name, _, _ := strings.Cut(line, "=")
			switch name {
			case "HOME", "PATH", "USER", "LOGNAME", "LANG", "PWD", "SHLVL", "_", "OLDPWD", "__CF_USER_TEXT_ENCODING":
				continue // the machine's, or the shell's own
			}
			env = append(env, line)
		}
		slices.Sort(env)
		b.WriteString(strings.Join(env, "\n") + "\n")
		for _, f := range []string{"policy.json", "settings.json"} {
			raw, err := os.ReadFile(filepath.Join(s.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString("== " + s.name + " " + f + "\n" + string(raw) + "\n")
		}
	}
	got := normalize(t, strings.ReplaceAll(b.String(), in.Run.ID, "<run-id>"))
	golden := filepath.Join("testdata", "session-snapshot.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (go test -run TestSessionSnapshot -update writes it)", err)
	}
	if got != string(want) {
		gl, wl := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(gl), len(wl)) {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("the sessions changed at line %d:\n got  %q\n want %q", i+1, g, w)
			}
		}
	}
}

// normalize replaces the test's temporary directory (as given, and with its
// symlinks resolved) with <tmp>, 64-digit hashes with <sha> and commit IDs
// with <commit>; the fixture
// makes its directories in the same order every time, so their numbers stay.
func normalize(t *testing.T, s string) string {
	t.Helper()
	base := filepath.Dir(t.TempDir())
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	s = strings.ReplaceAll(s, real, "<tmp>")
	s = strings.ReplaceAll(s, base, "<tmp>")
	s = regexp.MustCompile(`\b[0-9a-f]{64}\b`).ReplaceAllString(s, "<sha>")
	// The fixture's commits, made now, get new IDs each run.
	s = regexp.MustCompile(`\b[0-9a-f]{40}\b`).ReplaceAllString(s, "<commit>")
	return s
}
