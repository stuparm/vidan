package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/stuparm/vidan/internal/config"
	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
	"github.com/stuparm/vidan/internal/watch"
)

// maxBodyInput bounds what vidan notify -body - reads from stdin.
const maxBodyInput = 64 << 10

// runNotify adds a notification to the inbox, for other tools.
func runNotify(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("notify", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), `usage: vidan notify [flags] "TITLE"

Adds a notification to vidan's inbox, which vidan watch shows, and prints its ID.
Flags come before the title.

flags:
`)
		flags.PrintDefaults()
	}
	kind := flags.String("kind", inbox.DefaultKind, "what it is about; vidan watch shows one symbol per kind (notifications.symbols)")
	link := flags.String("url", "", "where it leads: an http(s) URL that vidan watch opens")
	body := flags.String("body", "", `more text for its detail view; "-" reads it from stdin`)
	from := flags.String("from", "", "the tool that adds it")
	key := flags.String("key", "", "a key that makes adding idempotent: a key used before, even by a cleared notification, adds nothing and prints the same ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	// One argument, so that a flag written after the title is not silently
	// taken for part of it (flags must come first).
	if flags.NArg() != 1 || strings.TrimSpace(flags.Arg(0)) == "" {
		flags.Usage()
		return errors.New("vidan notify takes one title, quoted, after its flags")
	}
	title := flags.Arg(0)
	text := *body
	if text == "-" {
		data, err := io.ReadAll(io.LimitReader(in, maxBodyInput+1))
		if err != nil {
			return fmt.Errorf("reading the body: %w", err)
		}
		if len(data) > maxBodyInput {
			return fmt.Errorf("the body on stdin is longer than %d bytes", maxBodyInput)
		}
		text = string(data)
	}
	n := inbox.Notification{Kind: *kind, Title: title, Body: text, URL: *link, From: *from}
	if *key != "" {
		n.Key = "key:" + *from + ":" + *key
	}

	j, err := openJournal(ctx)
	if err != nil {
		return err
	}
	defer j.Close()
	id, _, err := inbox.Add(ctx, j, n, inbox.User(login()), time.Now())
	if err != nil {
		return err
	}
	fmt.Fprintln(out, id)
	return nil
}

// runInbox lists the inbox, or clears notifications.
func runInbox(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "clear" {
		return runInboxClear(ctx, args[1:], out)
	}
	flags := flag.NewFlagSet("inbox", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), `usage: vidan inbox [-all] [-json]
       vidan inbox clear ID... | -all

Lists the notifications in vidan's inbox, newest first, or clears them.

flags:
`)
		flags.PrintDefaults()
	}
	all := flags.Bool("all", false, "list the cleared notifications too")
	asJSON := flags.Bool("json", false, "print one JSON object per line")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unknown argument %q (vidan inbox -h)", flags.Arg(0))
	}
	j, err := openJournal(ctx)
	if err != nil {
		return err
	}
	defer j.Close()
	items, err := inbox.Load(ctx, j, *all)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		for _, it := range items {
			if err := enc.Encode(inboxJSON(it)); err != nil {
				return err
			}
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tAGE\tKIND\tTITLE")
	now := time.Now()
	for _, it := range items {
		title := inbox.OneLine(it.Title)
		if it.Dismissed {
			title += "  (cleared)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", it.ID, watch.Age(now.Sub(it.At)), it.Kind, title)
	}
	return w.Flush()
}

func runInboxClear(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("inbox clear", flag.ContinueOnError)
	all := flags.Bool("all", false, "clear every notification")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *all == (flags.NArg() > 0) {
		return errors.New("vidan inbox clear takes notification IDs or -all")
	}
	j, err := openJournal(ctx)
	if err != nil {
		return err
	}
	defer j.Close()
	var n int
	if *all {
		n, err = inbox.DismissAll(ctx, j, inbox.User(login()), time.Now())
	} else {
		n, err = inbox.Dismiss(ctx, j, flags.Args(), inbox.User(login()), time.Now())
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "cleared %d\n", n)
	return nil
}

// inboxJSON is a notification as vidan inbox -json prints it.
func inboxJSON(it inbox.Item) any {
	type item struct {
		ID          string     `json:"id"`
		Kind        string     `json:"kind"`
		Title       string     `json:"title"`
		Body        string     `json:"body,omitempty"`
		URL         string     `json:"url,omitempty"`
		From        string     `json:"from,omitempty"`
		Repo        string     `json:"repo,omitempty"`
		PR          int        `json:"pr,omitempty"`
		RunID       string     `json:"run_id,omitempty"`
		At          time.Time  `json:"at"`
		Dismissed   bool       `json:"dismissed,omitempty"`
		DismissedAt *time.Time `json:"dismissed_at,omitempty"`
	}
	v := item{ID: it.ID, Kind: it.Kind, Title: it.Title, Body: it.Body, URL: it.URL, From: it.From,
		Repo: it.Repo, PR: it.PR, RunID: it.RunID, At: it.At, Dismissed: it.Dismissed}
	if it.Dismissed {
		v.DismissedAt = &it.DismissedAt
	}
	return v
}

// runWatch shows the inbox live in the terminal.
func runWatch(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("watch", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), `usage: vidan watch

Shows vidan's inbox in the terminal and follows it live. Keys: up/down (or j/k)
move, enter opens a notification, o opens its link, d clears it, c copies the
open notification's text, q goes back (and quits from the list). A click
selects, a double click opens.
`)
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	// The inbox is shown even when the configuration cannot be read: with
	// the built-in symbols, and a warning in the footer.
	var warning string
	notifications, err := config.LoadNotifications(cfgPath)
	if err != nil {
		warning = "config: " + err.Error()
	}
	j, err := openJournal(ctx)
	if err != nil {
		return err
	}
	defer j.Close()
	return watch.Run(ctx, watch.Options{
		Journal:    j,
		Symbols:    watch.Symbols(notifications.Symbols),
		Verdicts:   watch.Verdicts(notifications.Verdicts),
		Producer:   inbox.User(login()),
		In:         os.Stdin,
		Out:        os.Stdout,
		Open:       openURL,
		Copy:       copyText,
		DetailText: reviewDetail(j),
		Warning:    warning,
	})
}

// reviewDetail returns the detail of a notification about a review: the
// review as recorded. When it cannot be read, such as next to a newer vidan
// that rebuilt the review tables, the notification's own fields.
func reviewDetail(j *journal.Journal) func(context.Context, inbox.Item) string {
	return func(ctx context.Context, it inbox.Item) string {
		fallback := watch.FallbackText(it)
		if err := reviews.Sync(ctx, j); err != nil {
			return fallback + "\n\n(the review cannot be shown: " + err.Error() + ")"
		}
		r, err := reviews.Load(ctx, j, it.RunID)
		if err != nil {
			return fallback + "\n\n(the review cannot be shown: " + err.Error() + ")"
		}
		var b strings.Builder
		b.WriteString(it.Title)
		b.WriteString("\n")
		if it.URL != "" {
			b.WriteString(it.URL)
			b.WriteString("\n")
		}
		b.WriteString("\n")
		if err := reviewer.Text(&b, r); err != nil {
			return fallback
		}
		return b.String()
	}
}

// openURL opens an http(s) link with the system's opener, without a shell.
func openURL(link string) error {
	if err := inbox.CheckURL(link); err != nil {
		return err
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	cmd := exec.Command(opener, link)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// copyTimeout bounds a clipboard command, such as one waiting for a display
// that is not there.
const copyTimeout = 5 * time.Second

// copyText puts text on the system clipboard with the system's command,
// without a shell.
func copyText(text string) error {
	name, args, err := clipboardCommand()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(text)
	cmd.WaitDelay = time.Second
	// pbcopy reads its input in the locale's encoding: without one, UTF-8.
	if name == "pbcopy" && os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" && os.Getenv("LANG") == "" {
		cmd.Env = append(os.Environ(), "LANG=en_US.UTF-8")
	}
	// Stdout and Stderr stay unset: xclip and wl-copy leave a process behind
	// that holds the clipboard, and a pipe to it would wait for it to end.
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// clipboardCommand is the system's clipboard command: pbcopy on macOS, else
// wl-copy under Wayland, xclip or xsel, whichever is installed.
func clipboardCommand() (string, []string, error) {
	if runtime.GOOS == "darwin" {
		return "pbcopy", nil, nil
	}
	var tries [][]string
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		tries = append(tries, []string{"wl-copy"})
	}
	tries = append(tries, []string{"xclip", "-selection", "clipboard"}, []string{"xsel", "--clipboard", "--input"})
	for _, c := range tries {
		if _, err := exec.LookPath(c[0]); err == nil {
			return c[0], c[1:], nil
		}
	}
	return "", nil, errors.New("no clipboard command (wl-copy, xclip or xsel)")
}

// openJournal opens the journal in the state directory.
func openJournal(ctx context.Context) (*journal.Journal, error) {
	path, err := config.JournalPath()
	if err != nil {
		return nil, err
	}
	return journal.Open(ctx, path)
}

// login is the OS user, who clears notifications and adds them from the
// command line.
func login() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}
