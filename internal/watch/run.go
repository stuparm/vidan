package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/stuparm/vidan/internal/inbox"
	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/termtext"
	"golang.org/x/term"
)

// Options configure Run.
type Options struct {
	Journal  *journal.Journal
	Symbols  Symbols
	Verdicts Verdicts       // the pipelines' verdict symbols
	Producer inbox.Producer // who clears notifications
	In, Out  *os.File       // the terminal
	// Poll is how often the journal is checked for new events.
	Poll time.Duration
	// Open opens a link, such as in the browser.
	Open func(url string) error
	// Copy puts text on the system clipboard. Called off the screen's loop.
	Copy func(text string) error
	// DetailText returns the detail of a notification, such as the review
	// it is about. Called off the screen's loop.
	DetailText func(ctx context.Context, it inbox.Item) string
	Now        func() time.Time
	// Warning is shown in the footer for the first seconds, such as a
	// configuration that could not be read.
	Warning string
}

// Terminal control sequences.
const (
	altScreenOn  = "\x1b[?1049h"
	altScreenOff = "\x1b[?1049l"
	cursorHide   = "\x1b[?25l"
	cursorShow   = "\x1b[?25h"
	wrapOff      = "\x1b[?7l"
	wrapOn       = "\x1b[?7h"
	mouseOn      = "\x1b[?1000h\x1b[?1006h" // clicks and wheel, SGR encoding
	mouseOff     = "\x1b[?1006l\x1b[?1000l"
	pasteOn      = "\x1b[?2004h" // bracketed paste: pasted text is marked, and dropped
	pasteOff     = "\x1b[?2004l"
	sgrReset     = "\x1b[0m"
	sgrReverse   = "\x1b[7m"
	sgrDim       = "\x1b[2m"
	clearRow     = "\x1b[2K"
)

// The messages the loop handles, from its helpers.
type (
	msgItems struct {
		items []inbox.Item
		err   error
	}
	msgDetail struct{ id, text string }
	msgDone   struct{ msg string } // an effect finished; msg is flashed
	msgPanic  struct{ v any }      // a helper goroutine panicked
)

// writeTimeout bounds a write to the journal, such as a dismissal, which
// waits while another process holds the write lock.
const writeTimeout = 15 * time.Second

// Run shows the inbox on the terminal until the user quits or ctx ends. It
// refuses to start without a terminal on both In and Out.
func Run(ctx context.Context, o Options) error {
	inFd, outFd := int(o.In.Fd()), int(o.Out.Fd())
	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		return errors.New("vidan watch needs a terminal: run it in a terminal window or a tmux pane")
	}
	if o.Poll <= 0 {
		o.Poll = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	width, height, err := term.GetSize(outFd)
	if err != nil {
		return fmt.Errorf("terminal size: %w", err)
	}
	state, err := term.MakeRaw(inFd)
	if err != nil {
		return fmt.Errorf("terminal raw mode: %w", err)
	}
	// Restored however Run ends, a panic in this goroutine included.
	defer func() {
		fmt.Fprint(o.Out, sgrReset+pasteOff+mouseOff+wrapOn+cursorShow+altScreenOff)
		term.Restore(inFd, state)
	}()
	fmt.Fprint(o.Out, altScreenOn+cursorHide+wrapOff+mouseOn+pasteOn)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	msgs := make(chan any, 16)
	send := func(m any) {
		select {
		case msgs <- m:
		case <-ctx.Done():
		}
	}
	// spawn runs f in a goroutine whose panic ends Run through the loop, so
	// that the terminal is always restored.
	spawn := func(f func()) {
		go func() {
			defer func() {
				if v := recover(); v != nil {
					send(msgPanic{v: v})
				}
			}()
			f()
		}()
	}

	// Keys: one read is one burst of input.
	keys := make(chan []Key, 16)
	spawn(func() {
		var parser Parser
		buf := make([]byte, 1024)
		for {
			n, err := o.In.Read(buf)
			if err != nil {
				cancel()
				return
			}
			select {
			case keys <- parser.Feed(buf[:n]):
			case <-ctx.Done():
				return
			}
		}
	})

	// The journal: reloaded whenever its last seq moves, or when asked.
	reload := make(chan struct{}, 1)
	kick := func() {
		select {
		case reload <- struct{}{}:
		default:
		}
	}
	spawn(func() {
		last := int64(-1)
		tick := time.NewTicker(o.Poll)
		defer tick.Stop()
		for {
			seq, err := inbox.LastSeq(ctx, o.Journal)
			if err == nil && seq != last {
				items, lerr := inbox.Load(ctx, o.Journal, false)
				if lerr == nil {
					last = seq
				}
				send(msgItems{items: items, err: lerr})
			} else if err != nil && ctx.Err() == nil {
				last = -1 // so that the next good read replaces the error
				send(msgItems{err: err})
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-reload:
				last = -1
			}
		}
	})

	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	defer signal.Stop(resize)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	defer signal.Stop(stop)
	clock := time.NewTicker(5 * time.Second) // ages and flash messages
	defer clock.Stop()

	m := &Model{Width: width, Height: height, Symbols: o.Symbols, Verdicts: o.Verdicts, Now: o.Now(), Selected: 0}
	if o.Warning != "" {
		m.Flash, m.FlashUntil = o.Warning, m.Now.Add(10*time.Second)
	}
	var frame bytes.Buffer
	draw := func() {
		m.Now = o.Now()
		frame.Reset()
		render(&frame, m.Draw(), m.Width)
		o.Out.Write(frame.Bytes())
	}
	draw()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-stop:
			return nil
		case <-resize:
			if w, h, err := term.GetSize(outFd); err == nil {
				m.Width, m.Height = w, h
				m.scroll()
			}
		case <-clock.C:
		case ks := <-keys:
			for _, k := range ks {
				m.Now = o.Now()
				cmd := m.Update(k)
				switch cmd.Kind {
				case CmdQuit:
					return nil
				case CmdOpen:
					url := cmd.URL
					spawn(func() {
						if err := inbox.CheckURL(url); err != nil {
							send(msgDone{msg: "not opened: " + err.Error()})
							return
						}
						if err := o.Open(url); err != nil {
							send(msgDone{msg: "not opened: " + err.Error()})
						}
					})
				case CmdDismiss:
					it := cmd.Item
					spawn(func() {
						wctx, done := context.WithTimeout(ctx, writeTimeout)
						defer done()
						_, err := inbox.Dismiss(wctx, o.Journal, []string{it.ID}, o.Producer, o.Now())
						if err != nil {
							send(msgDone{msg: "not cleared: " + err.Error()})
							return
						}
						kick()
						send(msgDone{msg: "cleared"})
					})
				case CmdCopy:
					if o.Copy == nil {
						m.SetFlash("not copied: no clipboard")
						break
					}
					text := cmd.Text
					spawn(func() {
						if err := o.Copy(text); err != nil {
							send(msgDone{msg: "not copied: " + err.Error()})
							return
						}
						send(msgDone{msg: "copied"})
					})
				case CmdDetail:
					it := cmd.Item
					if it.RunID != "" && o.DetailText != nil {
						spawn(func() { send(msgDetail{id: it.ID, text: o.DetailText(ctx, it)}) })
					}
				}
			}
		case msg := <-msgs:
			switch msg := msg.(type) {
			case msgItems:
				if msg.err != nil {
					m.Err = inbox.OneLine(msg.err.Error())
				} else {
					m.SetItems(msg.items)
				}
			case msgDetail:
				m.SetDetail(msg.id, msg.text)
			case msgDone:
				m.Now = o.Now()
				m.SetFlash(msg.msg)
			case msgPanic:
				return fmt.Errorf("vidan watch: %v", msg.v)
			}
		}
		draw()
	}
}

// render writes lines as one frame: each row cleared, then drawn from its
// first column, with the right part placed by absolute column. The row is
// cleared first because, with autowrap off, the cursor stays on the last
// column after writing it, where a clear to the end of the line would erase it.
func render(b *bytes.Buffer, lines []Line, width int) {
	for y, l := range lines {
		fmt.Fprintf(b, "\x1b[%d;1H"+clearRow, y+1)
		switch {
		case l.Reverse:
			b.WriteString(sgrReverse)
		case l.Dim:
			b.WriteString(sgrDim)
		}
		b.WriteString(l.Left)
		if l.Reverse {
			// The highlight spans the row.
			if pad := width - termtext.Width(l.Left); pad > 0 {
				b.WriteString(strings.Repeat(" ", pad))
			}
		}
		if l.Right != "" {
			col := width - termtext.Width(l.Right) // ends one column before the last
			if col > 1 {
				fmt.Fprintf(b, "\x1b[%dG", col)
				b.WriteString(l.Right)
			}
		}
		b.WriteString(sgrReset)
	}
}
