# Notifications

vidan keeps an inbox of what it wants you to see: a review it posted or finished, a review that
failed, reviews that stopped. Other tools can add to the same inbox with `vidan notify`. `vidan
watch` shows the inbox in a terminal and follows it live.

The inbox lives in vidan's journal, like everything else: a notification is a
`notification.created` event, and clearing it adds a `notification.dismissed` event. Nothing
leaves your machine.

## vidan watch

```sh
vidan watch
```

`vidan watch` runs in any terminal: its own window, or a tmux pane next to your work. It is made
to fit a narrow pane (from 20 columns) and shows one line per notification, newest first, with
the symbol of its kind and its age:

```
├─ vidan · 3 ─────────────────────────────┤
  ◆  TIC-42 answered · logs status     now
  ✗  api#41 failed: timeout · Bump th…  14m
  ✓  api#532 2 findings · Fix the ret…  1h
└── ↑↓ · ↵ open · o link · d clear ───────┘
```

| Key | In the list | In a notification |
|---|---|---|
| ↑ ↓, j k | move | scroll |
| PgUp PgDn, g G | page, first, last | page, top, end |
| ↵ (or →) | open the notification | |
| o | open its link in the browser | open its link |
| d | clear it | clear it and go back |
| c | | copy its text to the clipboard |
| q | quit | go back (also ←, Backspace, Esc) |

A click selects a notification, and a double click opens it; the wheel moves and scrolls. A
notification about a review opens the review itself, as `vidan reviews show` prints it.
`c` copies with `pbcopy` on macOS, and with `wl-copy`, `xclip` or `xsel` on Linux.

`vidan watch` is only a view: it needs no daemon, and closing it stops nothing. Several can run at
once. A notification cleared in one is gone from the others within a second.

In tmux:

- clicks reach the pane with `set -g mouse on`;
- a single click never opens a notification, because tmux delivers the click that focuses a pane
  too;
- while `vidan watch` reads the mouse, select text with Shift (or Option in some terminals) held,
  or press `c` in a notification to copy all of its text, with lines as they are, not as the pane
  wraps them;
- Esc waits for tmux's `escape-time` (500 ms by default), so `q` is the quicker way back.

Pasted text is dropped, never read as keys: clearing cannot be undone.

## What vidan tells you

| Kind | Symbol | When |
|---|---|---|
| `review.posted` | ✓ | the daemon posted a review on its pull request |
| `review.done` | ✓ | the daemon reviewed a pull request and did not post it (the repository does not post, or the pull request is not yours, merged, or has a newer head) |
| `review.failed` | ✗ | a daemon review failed (timeout, budget, CLI error, a diff it cannot review) |
| `post.failed` | ✗ | a review could not be posted, or an [asked](asks.md) one was refused (the pull request closed, a newer head, a public repository, a fork): it says why, in place of the review's line |
| `reviews.halted` | ⊘ | too many reviews failed in a row: none starts until vidan restarts |
| `reviews.blocked` | ⊘ | no review can start until something is fixed, such as the CLI's login |
| `vidan` | ! | vidan itself needs something, such as a restart |
| `vidan.error` | ! | vidan logged an error: something in vidan itself went wrong (one line per message until you clear it) |
| `github.unreachable` | ✗ | GitHub has not answered for 15 minutes, this machine awake; links GitHub's status page and clears itself when GitHub answers |
| `sources.failing` | ✗ | a source failed 5 polls in a row; clears itself when the source answers |
| `review.asked` | … | someone [asked](asks.md) for a pull request's review; its review replaces the line |
| `review.ask_ended` | · | an ask ended without a review of its own: the head was reviewed already (the line opens that review), it failed too often, the pull request closed, or the ask was refused (no review rules, closed, not found) |

No network is not vidan's error. A laptop asleep with its lid closed wakes for a few seconds now and
then, without a network, and a pass that runs then gets no answer. A GitHub request that got no
answer at all (no DNS, no connection, a timeout) is logged as a warning, not a `vidan.error`, and a
review waiting to be posted waits for the next pass without spending an attempt. Failures far apart
(the machine slept in between) start the count again, so only an outage of the machine awake adds
`github.unreachable` or `sources.failing`. An answer with an HTTP error status is still an error.

The inbox keeps one line per pull request: a review that went through clears that pull request's
older review notifications, and a failure its older failures. A run stopped with Ctrl-C, or left
by a crash, does not notify: the daemon reviews the head again. Reviews you run yourself (`vidan
review`, `vidan reviews post`) never notify: you saw them.

The daemon starts notifying from the moment it first runs this version: earlier reviews do not
flood the inbox. When it starts, it clears what an earlier run said about itself (halted, blocked,
a restart it needed, a failing source, GitHub unreachable), and says it again if the cause is still
there.

## Other tools: vidan notify

```sh
vidan notify -kind ticket.answered -from triage -url https://tickets.example.com/TIC-42 \
  -key TIC-42-answer "TIC-42 answered · logs status"
```

It prints the notification's ID. Flags come before the title, which is one argument.

| Flag | |
|---|---|
| `-kind` | what it is about, which picks its symbol: lower-case letters, digits, `.`, `_`, `-` (default `note`) |
| `-url` | where it leads: an http(s) URL that `o` opens |
| `-body` | more text for its detail view; `-body -` reads it from stdin |
| `-from` | the tool that adds it |
| `-key` | makes adding idempotent: a key used before adds nothing and prints the same ID |

A key names one notification forever, also after it was cleared, so a tool that retries never
adds it twice. To notify again about the same thing, use a new key, for example with the time it
happened in it.

Text is cleaned of control characters, so no tool can rewrite your terminal; a title is cut at 200
characters and a body at 4000.

## vidan inbox

```sh
vidan inbox              # the open notifications, newest first
vidan inbox -all -json   # all of them, cleared too, one JSON object per line
vidan inbox clear ID...  # clear some
vidan inbox clear -all   # clear all
```

## Configuration

A kind's symbol can be set in `vidan.yaml`, for vidan's own kinds and for the kinds other tools
add:

```yaml
notifications:
  symbols:
    ticket.answered: "👀"
    alert.firing: "⚠️"
    review.failed: "!"
```

A symbol is one character or emoji, at most two cells wide. A kind without a symbol shows ◆.

A pipeline's verdicts carry symbols too, and `vidan watch` reads them from `pipelines[].verdicts`:
the line that says a pipeline answered (`<pipeline>.answered`) shows its verdict's symbol in place
of ✓, and so does a verdict's own line, which a verdict listed in the pipeline's `notify` adds
(`<pipeline>.<verdict>`, one per group while it is open). A symbol set above for that kind still
wins:

```yaml
pipelines:
  - name: alerts
    verdicts: {broken: "🔴", slow: "🟠", fine: "🟢"}
    notify: [failed, unknown, answered, broken]
```

`vidan watch` reads only these symbols, so it works without a GitHub configuration; when the file
cannot be read, it starts with the built-in symbols and says why in its footer.

## Writes from other processes

`vidan notify`, `vidan inbox clear` and `vidan watch` write to the journal while the daemon runs.
The journal takes a write lock for each batch, also across processes, so they wait for each other;
a clear that cannot get the lock within about 5 seconds says so in the footer and can be tried
again.
