// Command vidan is a local review engine for pull requests.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/journal"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: vidan <command> [flags]

commands:
  version   print the version
  events    print events from the journal (vidan events -h for flags)
`

func main() {
	// Logs go to stderr, so that stdout carries only a command's output.
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		log.Error("vidan failed", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "version":
		fmt.Fprintf(out, "vidan %s (%s)\n", version, runtime.Version())
		return nil
	case "events":
		return runEvents(ctx, args[1:], out)
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runEvents(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("events", flag.ContinueOnError)
	pr := flags.String("pr", "", "only events of this pull request, as owner/repo#number")
	after := flags.Int64("after", 0, "only events with a greater seq")
	limit := flags.Int("limit", 0, "at most this many events (0 means all)")
	asJSON := flags.Bool("json", false, "print one JSON object per line")
	if err := flags.Parse(args); err != nil {
		return err
	}

	q := journal.Query{AfterSeq: *after, Limit: *limit}
	if *pr != "" {
		var err error
		if q.Repo, q.PR, err = parsePR(*pr); err != nil {
			return err
		}
	}

	path, err := journalPath()
	if err != nil {
		return err
	}
	j, err := journal.Open(ctx, path)
	if err != nil {
		return err
	}
	defer j.Close()

	evs, err := j.Read(ctx, q)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		for _, e := range evs {
			if err := enc.Encode(e); err != nil {
				return err
			}
		}
		return nil
	}
	return printEvents(out, evs)
}

func printEvents(out io.Writer, evs []event.Event) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SEQ\tOCCURRED\tTYPE\tSUBJECT\tSOURCE\tACTOR")
	for _, e := range evs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s (%s)\n",
			e.Seq, e.OccurredAt.Local().Format(time.DateTime), e.Type, subjectString(e.Subject), e.Source, e.Actor, e.Agent)
	}
	return w.Flush()
}

func subjectString(s event.Subject) string {
	var parts []string
	if s.Repo != "" {
		ref := s.Repo
		if s.PR != 0 {
			ref += "#" + strconv.Itoa(s.PR)
		}
		parts = append(parts, ref)
	}
	if s.RevisionID != "" {
		parts = append(parts, "rev="+s.RevisionID)
	}
	if s.RunID != "" {
		parts = append(parts, "run="+s.RunID)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// parsePR parses "owner/repo#number".
func parsePR(s string) (repo string, number int, err error) {
	repo, num, ok := strings.Cut(s, "#")
	owner, name, slash := strings.Cut(repo, "/")
	number, convErr := strconv.Atoi(num)
	if !ok || !slash || owner == "" || name == "" || strings.Contains(name, "/") || convErr != nil || number < 1 {
		return "", 0, fmt.Errorf("pull request %q is not owner/repo#number", s)
	}
	return repo, number, nil
}

// journalPath returns the journal's location, creating its directory: under
// $VIDAN_STATE_DIR if set, else $XDG_STATE_HOME/vidan, else
// ~/.local/state/vidan.
func journalPath() (string, error) {
	dir := os.Getenv("VIDAN_STATE_DIR")
	if dir == "" {
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("state directory: %w", err)
			}
			base = filepath.Join(home, ".local", "state")
		}
		dir = filepath.Join(base, "vidan")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("state directory: %w", err)
	}
	return filepath.Join(dir, "vidan.db"), nil
}
