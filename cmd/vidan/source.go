package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/source"
)

const sourceUsage = `usage: vidan source <command> [flags]

commands:
  test      poll a source once and print what it answers; nothing is recorded (vidan source test -h)
`

// runSource runs the source commands.
func runSource(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, sourceUsage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "test":
		return runSourceTest(ctx, args[1:], out)
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, sourceUsage)
		return flag.ErrHelp
	default:
		return fmt.Errorf("unknown command %q of vidan source", args[0])
	}
}

// runSourceTest polls a configured source once, as the daemon would (with no
// cursor), and prints the items it accepted, the problems it found, and what
// the source wrote to stderr. It writes nothing to the journal and keeps no
// items' data; a session source's session keeps its files, as each poll's.
func runSourceTest(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("source test", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print the answer as JSON, with each item's labels and data")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: vidan source test [flags] <source>")
		flags.PrintDefaults()
	}
	name, err := parseOneArg(flags, args, "vidan source test", "the name of a source")
	if err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if _, ok := cfg.Sources[name]; !ok {
		names := slices.Sorted(maps.Keys(cfg.Sources))
		if len(names) == 0 {
			return fmt.Errorf("%s has no sources", cfgPath)
		}
		return fmt.Errorf("no source %q in %s; its sources: %s", name, cfgPath, strings.Join(names, ", "))
	}

	// The source runs in a process group of its own, which a Ctrl-C at the
	// terminal does not reach: vidan kills it when the signal ends ctx.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	a, stderr, err := askOnce(ctx, cfg, name, source.Request{Op: "poll", Protocol: source.Protocol, Now: start.UTC()})
	took := time.Since(start)
	if err != nil {
		printStderr(out, stderr)
		return fmt.Errorf("source %s: %w", name, err)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Source string        `json:"source"`
			TookMS int64         `json:"took_ms"`
			Answer source.Answer `json:"answer"`
			Stderr string        `json:"stderr,omitempty"`
		}{name, took.Milliseconds(), a, stderr})
	}
	return printAnswer(out, name, a, stderr, took)
}

// printAnswer prints an answer for people: a summary line, the cursor, the
// problems, a table of the items, and the source's stderr.
func printAnswer(out io.Writer, name string, a source.Answer, stderr string, took time.Duration) error {
	fmt.Fprintf(out, "source %s: %d items, complete, answered in %s\n", name, len(a.Items), took.Round(time.Millisecond))
	if a.Cursor != "" {
		fmt.Fprintf(out, "cursor: %s\n", clip(fmt.Sprintf("%q", a.Cursor), 120))
	}
	if len(a.Problems) > 0 {
		dropped, cut, removed := a.Counts()
		fmt.Fprintf(out, "problems: %d dropped, %d cut, %d removed\n", dropped, cut, removed)
		for _, p := range a.Problems {
			what := p.Action
			if p.Field != "" {
				what += " " + p.Field
			}
			key := ""
			if p.Key != "" {
				key = " " + clip(fmt.Sprintf("%q", p.Key), 60)
			}
			fmt.Fprintf(out, "  item %d%s: %s: %s\n", p.Index, key, what, p.Reason)
		}
	}
	if len(a.Items) > 0 {
		fmt.Fprintln(out)
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "KEY\tVERSION\tGROUP\tOCCURRED\tDATA\tTITLE\tSKIP")
		for _, it := range a.Items {
			data := "-"
			if it.Data != nil {
				data = fmt.Sprintf("%d B", len(it.Data))
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", clip(it.Key, 48), dash(clip(it.Version, 16)), clip(it.Group, 32),
				it.OccurredAt.Local().Format(time.DateTime), data, clip(it.Title, 60), dash(clip(it.Skip, 30)))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	printStderr(out, stderr)
	return nil
}

// printStderr prints what a source wrote to stderr (already cleaned of
// control characters), indented.
func printStderr(out io.Writer, stderr string) {
	if s := strings.TrimSpace(stderr); s != "" {
		fmt.Fprintf(out, "\nstderr (the first %d bytes):\n", source.MaxStderr)
		for _, line := range strings.Split(s, "\n") {
			fmt.Fprintln(out, "  "+line)
		}
	}
}

// clip cuts s to at most max runes, ending a cut text with "…".
func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
