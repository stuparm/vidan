# Review asks

An ask is a pull request someone wants reviewed now, whoever wrote it. You ask with a reaction: for
example, you react 📞 to a chat message that links a pull request, and vidan runs its usual review of
that pull request, the same one it runs for a pull request that waits in the [queue](queue.md):
a worktree, every skill of the repository, the bug pass, every field. The review is a line in
[`vidan watch`](notifications.md).

vidan learns of asks from a [source](#the-source): anything that returns items, one per message, with
their text. An item that links `https://github.com/<owner>/<repo>/pull/<n>` asks for that pull
request's review.

## Configuration

```yaml
review:
  asks:
    source: asks                 # the source whose items ask; it feeds no pipeline
sources:
  asks:
    every: 3m
    timeout: 2m
    days: mon-fri                # optional: when vidan polls, on this machine's clock
    hours: "09:00-18:30"
    session:                     # or exec: [...], a command (see below)
      skills: [chat-asks]        # how to find the messages: your skill, in review.skills_dir
      model: haiku
      effort: low
      max_budget_usd: 0.05
      min_calls: 1               # calls of its tools a poll must show (see below)
      vars: {EMOJI: telephone_receiver, WINDOW_DAYS: "14"}
      tools: [mcp__chat__search]
      tool_args:
        mcp__chat__search:
          query: {match: "has-my-reaction:telephone_receiver after:[0-9-]{10}", required: true}
          limit: {type: number}
```

`review.asks` needs a repository with a `review` section and reviews scheduled (`review_count` not 0). A
link to another repository, to a closed pull request or to one GitHub does not show gets a line in
`vidan watch` that says so, and no review.

## What happens

1. **The poll.** Each poll returns the messages that carry the reaction now. A message vidan has not
   seen before (or whose text changed) asks once for each pull request it links, ever: reacting
   again on the same message asks for nothing. To ask again, react on another message.
2. **The first poll** of a source asks for nothing: what was there before vidan read the source
   starts no review. React after it.
3. **The ask.** vidan reads the pull request from GitHub, starts following it like any other (its
   pushes, reviews, close), and records the ask with the head GitHub shows now. `vidan watch` shows
   `… asked: <title>`.
4. **The review.** An asked pull request waits even when the queue's rules say it would not (not your
   own, not listed, a draft, approved, idle), and goes first. It skips the quiet period after a push.
   The budget and the per-head caps apply as to any review. A draft is reviewed too.
5. **The answer.** One review answers the ask: a later push starts no review. The pull request then
   goes back to the queue's rules. If its head was reviewed before the ask, that review answers it
   at once, with no new run, and `vidan watch` points to it.

An ask also ends when the pull request is closed or merged before its review, with a line in
`vidan watch`, or when its head fails too often to be tried again.

Posting does not change: the daemon posts only on your own pull requests in a repository with
`post: true` (see [reviews](reviews.md)). Others' asked reviews are only in `vidan watch` and
`vidan reviews`.

`vidan queue` marks an asked pull request with when it was asked.

## The source

A source is polled every `every`, within `days` and `hours` if set. `days` is a list or range of
`mon` … `sun` (`mon-fri`, `mon,wed,fri`); `hours` is `HH:MM-HH:MM` on this machine's clock. Outside
them vidan does not poll, and since each poll returns the whole current set, a reaction made at night
is read at the first poll of the morning. `days` and `hours` are only for this source: a pipeline would
take the gap they leave for a catch-up, and skip what came meanwhile.

The source answers the [source protocol](../internal/source/source.go): a JSON object with `items`,
each with a `key` and an `occurred_at`. The pull requests an item asks for are the links in its `url`
and in the strings of its `data`; its `title` and `brief` are for people (they may be cut short, and a
cut link would name another pull request), so their links ask for nothing.

### A command

`exec: [path, args...]` runs your program, as for a pipeline's source.

### A session

`session:` answers each poll with a Claude session that follows your skills. It uses the CLI and the
login of `review.claude`, and `review.skills_dir`. The session:

- may call only the listed MCP tools, each argument checked against `tool_args`, and ToolSearch to load
  them; it reads its skills and nothing else, and writes nowhere;
- gets the `vars` and the time now with its request;
- answers the items as structured output.

The model's word is not taken for what it did:

- **A poll counts only if the session called its tools.** The guard's log and the tool results must
  show at least `min_calls` allowed calls of the listed tools that came back without an error (default
  1). Otherwise the poll fails: a session that never reached its tools cannot answer "nothing", which
  would make the items gone. Connector tools load a few seconds after a session starts; the session is
  told to wait for them and to retry.
- **A link must come from a tool.** An item with a link in its `url` or `data` that no tool result
  holds, whole, is dropped, so a link the model made up or shortened asks for nothing. A `title` or
  `brief` may end in a link cut short, if a tool returned a link that starts with it.
- **The message text goes nowhere else.** It reaches the session that finds it and vidan's link
  parser. The review gets the pull request, never the message.

A session source polls at most every minute (`every: 1m` or more), and after a failed poll waits a
full `every` before it tries again: each poll is a paid session. Each poll's files (prompt, events,
the guard's log, the result and its cost) are kept under `<state>/sources/<name>/`, the newest 30.
