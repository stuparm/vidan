package main

import (
	"flag"
	"io"
	"runtime/debug"
	"strings"
	"testing"
)

func TestParsePR(t *testing.T) {
	repo, number, err := parsePR("acme/api#42")
	if err != nil || repo != "acme/api" || number != 42 {
		t.Fatalf(`parsePR("acme/api#42") = %q, %d, %v`, repo, number, err)
	}
	for _, bad := range []string{"", "acme/api", "acme#42", "/api#42", "acme/#42", "acme/api/x#42", "acme/api#", "acme/api#0", "acme/api#x"} {
		if _, _, err := parsePR(bad); err == nil {
			t.Errorf("parsePR(%q) accepted invalid input", bad)
		}
	}
}

func TestParseWithURL(t *testing.T) {
	for _, args := range [][]string{
		{"--merged", "--dry-run", "https://github.com/a/b/pull/1"},
		{"https://github.com/a/b/pull/1", "--merged", "--dry-run"},
		{"--merged", "https://github.com/a/b/pull/1", "--dry-run"},
	} {
		flags := flag.NewFlagSet("review", flag.ContinueOnError)
		merged := flags.Bool("merged", false, "")
		dry := flags.Bool("dry-run", false, "")
		url, err := parseWithURL(flags, args)
		if err != nil || url != "https://github.com/a/b/pull/1" || !*merged || !*dry {
			t.Errorf("parseWithURL(%q) = %q, %v (merged %v, dry %v)", args, url, err, *merged, *dry)
		}
	}
	flags := flag.NewFlagSet("review", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if _, err := parseWithURL(flags, []string{"https://github.com/a/b/pull/1", "https://github.com/a/b/pull/2"}); err == nil {
		t.Error("two URLs were accepted")
	}
	if _, err := parseWithURL(flags, nil); err == nil {
		t.Error("no URL was accepted")
	}
}

func TestClean(t *testing.T) {
	if got := clean("fix‮(evil)\x1b[2Jdone\n"); got != "fix(evil)[2Jdone" {
		t.Errorf("clean = %q", got)
	}
}

func TestLockDaemon(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDaemon(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockDaemon(dir); err == nil || !strings.Contains(err.Error(), "another vidan run is running") {
		t.Errorf("second lock = %v, want refused", err)
	}
	unlock()
	unlock2, err := lockDaemon(dir)
	if err != nil {
		t.Errorf("lock after release = %v", err)
	} else {
		unlock2()
	}
}

func TestStampedVersion(t *testing.T) {
	for _, tc := range []struct {
		bi   *debug.BuildInfo
		ok   bool
		want string
	}{
		{nil, false, "dev"},
		{&debug.BuildInfo{}, true, "dev"},
		{&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, "dev"},
		{&debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261127214923-f21662bd7a63"}}, true, "v0.0.0-20261127214923-f21662bd7a63"},
		{&debug.BuildInfo{Main: debug.Module{Version: "v0.3.0"}}, true, "v0.3.0"},
	} {
		if got := stampedVersion(tc.bi, tc.ok); got != tc.want {
			t.Errorf("stampedVersion(%+v, %v) = %q, want %q", tc.bi, tc.ok, got, tc.want)
		}
	}
}
