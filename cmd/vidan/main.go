// Command vidan is a local review engine for pull requests, with an inbox of
// notifications that vidan watch shows.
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
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/event"
	"github.com/stuparm/vidan/internal/guard"
	"github.com/stuparm/vidan/internal/journal"
)

// version is vidan's version: set at build time with -ldflags
// "-X main.version=...", else the module version go build and go install
// stamp, else "dev" (go run and go test stamp none).
var version = "dev"

func init() {
	if version == "dev" {
		bi, ok := debug.ReadBuildInfo()
		version = stampedVersion(bi, ok)
	}
}

// stampedVersion is the main module's version in a build's information, or
// "dev" when the build carries none.
func stampedVersion(bi *debug.BuildInfo, ok bool) string {
	if !ok || bi == nil || bi.Main.Version == "" || bi.Main.Version == "(devel)" {
		return "dev"
	}
	return bi.Main.Version
}

const usage = `usage: vidan <command> [flags]

commands:
  init      write a first configuration for a local clone, after checking what vidan needs (vidan init -h)
  run       watch GitHub, review what waits, and post reviews where review.post is set (vidan run -h)
  queue     print the pull requests that wait for a review (vidan queue -h for flags)
  skills    print the skills each repository is reviewed with (vidan skills -h for flags)
  review    review one pull request by its URL (vidan review -h for flags)
  reviews   show a recorded review, or post it on its pull request (vidan reviews -h)
  watch     show the inbox of notifications live in the terminal (vidan watch -h)
  inbox     list the notifications, or clear them (vidan inbox -h)
  notify    add a notification to the inbox, for other tools (vidan notify -h)
  source    poll a source once and print what it answers (vidan source test <name>)
  pipeline  run one job of a pipeline now (vidan pipeline run -h)
  events    print events from the journal (vidan events -h for flags)
  version   print the version
`

func main() {
	// The guard runs before anything else, with its own exit path: the CLI
	// reads exit 1 from a hook as "go on", so it must never exit through
	// run's error handling.
	if len(os.Args) > 1 && os.Args[1] == "guard" {
		os.Exit(guard.Main(os.Args[2:], os.Stdin, os.Stdout))
	}
	// Logs go to stderr, so that stdout carries only a command's output.
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(context.Background(), os.Args[1:], os.Stdout, log); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		log.Error("vidan failed", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "version":
		fmt.Fprintf(out, "vidan %s (%s)\n", version, runtime.Version())
		return nil
	case "init":
		return runInit(ctx, args[1:], out)
	case "run":
		return runDaemon(ctx, args[1:], log)
	case "queue":
		return runQueue(ctx, args[1:], out)
	case "review":
		return runReview(ctx, args[1:], out)
	case "reviews":
		return runReviews(ctx, args[1:], out)
	case "skills":
		return runSkills(args[1:], out)
	case "watch":
		return runWatch(ctx, args[1:])
	case "inbox":
		return runInbox(ctx, args[1:], out)
	case "notify":
		return runNotify(ctx, args[1:], os.Stdin, out)
	case "source":
		return runSource(ctx, args[1:], out)
	case "pipeline":
		return runPipeline(ctx, args[1:], out)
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

	path, err := config.JournalPath()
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
	if s.Notification != "" {
		parts = append(parts, "notification="+s.Notification)
	}
	if s.Job != "" {
		parts = append(parts, "job="+s.Job)
	}
	if s.Item != "" {
		parts = append(parts, "item="+strconv.Quote(s.Item))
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
