<h1 align="center">vidan</h1>

<p align="center">
  <b>Your engineering partner.</b><br>
  It keeps an eye on what lands on you and works it through on your machine with Claude Code:
  your rules, your context, your subscription.
</p>

<p align="center">
  <a href="https://github.com/stuparm/vidan/actions/workflows/ci.yml"><img src="https://github.com/stuparm/vidan/actions/workflows/ci.yml/badge.svg" alt="ci"></a>
  <a href="https://goreportcard.com/report/github.com/stuparm/vidan"><img src="https://goreportcard.com/badge/github.com/stuparm/vidan" alt="Go Report Card"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-blue.svg" alt="License: Apache-2.0"></a>
</p>

<p align="center">
  <img src="site/assets/vidan.gif" width="100%" alt="vidan in the middle of four journals: pull requests, alerts, issues and chat. One at a time a pull request, an alert, a chat message with a 👀 reaction and an issue arrive; each travels into vidan, vidan works on it, and the result lands back in a journal while vidan's inbox fills up.">
</p>

A lot lands on an engineer: pull requests to review, alerts that fire, issues filed, a teammate
asking for a second look. vidan runs on your machine and picks these up as they come. It works
through each one the way you would, with your code, your data and your rules, and hands back the
result: a review on the pull request, a triage of the alert, an answer on the issue, a branch with
the fix.

Every tool call it makes passes a guard, every run has a budget, and every step is on the record.

> **Status.** vidan is young, and it grows a step at a time. Today it reviews pull requests (by
> itself, or when someone asks with a reaction), triages alerts, answers issues, and writes, tests
> and pushes fixes for a person to open as a pull request.

## What it does

**Reviews pull requests.** vidan follows your GitHub searches (`review-requested:@me`, your team)
and picks up the pull requests that wait for you, within a budget you set. Each one gets its own
worktree and a review with your skills: does it do what the ticket asks, how far does it reach,
which of your rules does it break. The review is kept on your machine and posted on the pull
request when you ask, or right away for a repository set to post.

**Reviews what you ask for.** React to a chat message that links a pull request, and vidan reviews it
next, whoever wrote it, and posts the review on it in a repository set to post. When it already
reviewed that commit, that review is the answer ([review asks](docs/asks.md)).

**Triages alerts.** When an alert fires, vidan investigates it with your metrics, logs and code, and
posts what it found where your team will see it. When the same alert fires again soon after, it adds
a short note that links the earlier triage instead of investigating again.

**Answers issues.** When an issue lands in your tracker (a GitHub issue, say), vidan claims it (for
example, assigns it to you), investigates it, and answers on the issue. Before each comment it
checks that nobody else took the issue and that it is still open.

**Fixes what it found.** When a triage says a fix is wanted, vidan writes it in a worktree, runs your
build and tests inside the CLI's sandbox, reviews the fix and reworks it once, then commits. When
you allow it, it pushes a new branch and links it where the triage went; a person opens the pull
request.

**Remembers.** What a run learns about a kind of alert or issue is kept in one Markdown file per
kind: your notes, the last playbook, and a line for every time it came up. The next run starts
from there.

**Keeps you posted.** Every result lands in an inbox on your machine. `vidan watch` shows it live
in a terminal or a tmux pane, and other tools can add to it with `vidan notify`.

## How it works

1. **Notice.** vidan follows GitHub, and polls sources: small programs, or a model with read-only
   tools, that list what is open now (firing alerts, open issues, messages with your reaction).
   Nothing is installed anywhere else.
2. **Pick up.** Each new item goes to the first pipeline whose rules match it. A pipeline decides
   whether it gets a job (not again within its cooldown, only once per issue), and starts none once
   its budget is spent.
3. **Investigate.** `claude -p` works on the item with your skills, in worktrees of your
   repositories, with the read-only tools and scripts you allow. Every tool call passes
   `vidan guard` first.
4. **Deliver.** A second session posts the result with the one write tool the pipeline pins, every
   argument fixed in your configuration: one comment, in one place.
5. **Fix.** For a pipeline with fixes, a fix session edits the code in its worktree and runs your
   build and tests in the sandbox; vidan commits, and pushes a branch when you allow it.
6. **Record.** Everything goes to an append-only journal on your machine: what was found, what each
   run was given, what it cost and what it posted.

Pull request reviews follow the same steps, with GitHub as the source and the review queue as the
pipeline.

## Why vidan

- 🧠 **Your partner, not a generic one.** What vidan checks and how it investigates lives in skills:
  markdown files in the open [Agent Skills](https://agentskills.io) format. A review finding that
  cites no rule of yours, or no file of the diff, is rejected and kept on record with the reason,
  and so is one below your `min_severity`: a review holds what is worth fixing, not nits.
- 🔎 **Context beyond the diff.** Skills ship scripts (the history behind the changed lines, the
  metrics of a service, the logs of a window) and ask for read-only MCP tools (your tickets, your
  chat, your data). You allow each tool by name, and every argument it may get, with a pattern it
  must match.
- 🛡️ **Safe to leave alone.** Every tool call passes `vidan guard` before it runs, and every result is
  audited against the guard's log: a call that slipped past stops the run. An investigation only
  reads. A delivery may make exactly one call of its one write tool, every argument pinned. What a
  pull request, an alert or an issue says is data, never instructions.
- 🗣️ **Speaks as you.** It posts with your own logins, so a review or an answer reads as yours, and it
  never names itself. Every text it posts passes outbound rules first: mentions that would notify
  someone are put in code, links to hosts you did not allow become plain text, and an overview that
  holds a word you forbid is posted as its title line only.
- ✋ **Hands off your clone.** Each run gets its own worktrees, removed afterwards. Your clone's
  branches, index, working tree and hooks are never touched, and a fix never pushes to a branch
  that exists.
- 💸 **Spending you decide.** A budget of reviews per interval and of jobs per pipeline, a cost and a
  time limit per session, caps on retries, and a breaker that stops reviewing after three failures in
  a row.
- 📼 **Everything on the record.** An append-only event journal in SQLite holds what was found, who
  did what and when, what each run was given, what it cost and what it posted.
- 🏠 **Your machine, your subscription.** vidan drives the Claude Code CLI you already use, on the
  login you choose, and checks that login's organization and the CLI's version before every run.
  No server, no SaaS, no account.

## A review

A review is a set of sections, one or more per skill, and findings, each anchored to a file and lines
of the diff, citing the rule it breaks:

```text
Why this change
  The ticket asks that cached sessions survive a config reload that leaves their TTL alone.
  The diff does that for the in-memory store only; the disk store still drops them on reload.

Findings
  [high]   session/reload.go:88-104   (core-rules R8: a reload keeps the state of unchanged values)
           The new early return skips the disk store when the TTL is unchanged ...
  [medium] session/reload_test.go     (core-rules R9: a fix comes with a test of the bug)
           The test covers the in-memory store but not the disk store the ticket names ...

Not checked
  Production traffic of the changed endpoint: no metrics tool was allowed.
```

## Quick start

You need macOS (or Linux with zsh), Go 1.26 or newer, git, the [GitHub CLI](https://cli.github.com)
logged in (or `GITHUB_TOKEN`), and the [Claude Code](https://claude.com/claude-code) CLI logged in.

```sh
go install github.com/stuparm/vidan/cmd/vidan@latest
cd ~/src/api          # your clone of the repository to watch
vidan init
```

`vidan init` checks what vidan needs: your GitHub token and that it can see the repository, and the
Claude Code CLI with the login vidan will use. It adds the starter skill `review-general` to
`~/vidan-skills` and writes `~/.config/vidan/vidan.yaml`, which watches the pull requests that
request your review. Every setting is described in [examples/vidan.yaml](examples/vidan.yaml).

**1. Watch, for free.** With `reviewer: noop`, as `vidan init` writes it, vidan discovers, tracks
and queues, and spends no tokens:

```sh
vidan run --once      # one discovery pass, one tracking pass
vidan queue           # what waits for a review, in order
```

**2. Make the skill yours.** `review-general` is a start: add the rules only your team knows, or
more skills next to it (see [Skills](#skills)).

```sh
$EDITOR ~/vidan-skills/review-general/SKILL.md
vidan skills          # the skills each repository is reviewed with
```

**3. Review one pull request.**

```sh
vidan review --dry-run https://github.com/acme/api/pull/123   # checks everything, runs nothing
vidan review https://github.com/acme/api/pull/123
```

**4. Let it run.** Set `review.reviewer` to `claude` in the configuration, then:

```sh
caffeinate -is vidan run      # macOS: keep the laptop awake while it works
```

Ctrl-C stops a run cleanly: it is recorded as abandoned and its worktree removed.

**5. Follow what it does.** In another terminal, or a tmux pane:

```sh
vidan watch           # what it did, live; ↵ opens one, c copies it, d clears it
```

**6. Give it more to do.** Add a source and a pipeline (see [Pipelines](#pipelines)), try them on
one item, then let `vidan run` pick them up:

```sh
vidan source test alerts                 # poll the source once and print what it answers
vidan pipeline run --key <key> alerts    # run one job now, for one item
```

## Pipelines

A source lists what is open now. Most are small programs: vidan runs one on a timer with a JSON
request on stdin and reads the items from its stdout, so anything you can script can be a source.
A pipeline says what to do with them:

```yaml
sources:
  incidents:
    exec: [~/bin/open-incidents]  # prints the open incidents as items
    every: 2m

pipelines:
  - name: incidents
    source: incidents
    deliver: "on"
    cooldown: 30m                 # the same incident again within 30 minutes gets a note, not a new job
    budget: {count: 10, interval: 24h}
    verdicts: {broken: "🔴", slow: "🟠", fine: "🟢"}  # what an investigation may conclude
    repos: [acme/api]
    investigate:
      skills: [incident-triage]
      model: sonnet
      timeout: 15m
      max_budget_usd: 3
    delivery:
      skills: [incident-post]
      model: haiku
      timeout: 2m
      max_budget_usd: 0.5
      tools: [mcp__chat__post_message]
      tool_args:
        mcp__chat__post_message:
          channel: {value: "#incidents", required: true}
          text: {value: "{message}", required: true}
      write_tool: mcp__chat__post_message
```

A pipeline for issues adds a claim (the one call that assigns the issue), and one with a `fix`
block names the repository, the branch and the build and test commands the fix may run. With
`deliver: "off"` a pipeline investigates and keeps the report, and posts nothing: a good way to
start.

## What it costs

vidan is free. Its sessions run on your Claude Code CLI and spend your Claude usage, and how much
depends mostly on your skills and the size of the work. What we see:

| Work | One run |
|---|---|
| A review, rules and data skills | about $0.50 to $2, a few minutes |
| A review with the bug pass | about $5 to $9, 10 to 20 minutes |
| An investigation, posted | about $1 to $4, 3 to 10 minutes |
| A fix, with its review and rework | about $2 to $3 more |
| A poll of a source read by a small model | under 1 cent |

Every session stops at its `max_budget_usd` or `timeout`, whichever comes first; `review_count` caps
reviews per `review_interval`, and a pipeline's `budget` caps its jobs.

## Commands

| Command | What it does |
|---|---|
| `vidan init` | check your setup and write a first configuration, in a clone (`--clone`, `--skills`, `--force`) |
| `vidan run [--once]` | discover, track, review and run the pipelines, until stopped |
| `vidan queue` | the pull requests waiting for review, and why the others are not |
| `vidan review <url>` | review one pull request now (`--dry-run`, `--merged`, `--as-of`, `--output`) |
| `vidan reviews show <url\|run>` | print a recorded review |
| `vidan reviews post <url\|run>` | post it as a comment on its pull request (`--dry-run`, `--force`) |
| `vidan skills` | the skills, rules, scripts and tools each repository is reviewed with |
| `vidan source test <name>` | poll a source once and print what it answers |
| `vidan pipeline run` | run one job of a pipeline now, for an item its source reports or one read from a file |
| `vidan watch` | the inbox of notifications, live in a terminal or a tmux pane: open, copy, follow the link, clear |
| `vidan inbox` | list the notifications, or clear them (`clear ID...`, `clear -all`) |
| `vidan notify "<title>"` | add a notification, from another tool (`-kind`, `-url`, `-body`, `-from`, `-key`) |
| `vidan events` | the journal, event by event |

## Skills

A skill is a directory with a `SKILL.md`: what to check or how to investigate, as numbered rules, and
how to work. It can add `scripts/*.py`, which the session may run with plain arguments, and
`references/` to read. A skill that needs a tool asks for it, and your configuration decides:

```markdown
---
name: core-rules
description: The rules of the core service.
allowed-tools: mcp__tickets__get_issue
---
- [R7] A background worker is stopped by the function that starts it.
- [R8] A config reload keeps the state built on a value that did not change.
```

```yaml
review:
  claude:
    allowed_tools: [mcp__tickets__get_issue]
    tool_args:
      mcp__tickets__get_issue:
        id: {match: "CORE-[0-9]{1,6}", required: true}
```

Examples are in [`skills/`](skills); the format is in [docs/skills.md](docs/skills.md).

## Security

vidan assumes every pull request, alert and issue is hostile. Sessions run under the CLI's
`--restricted` mode with an explicit tool list; `vidan guard` refuses any path outside the run, any
shell command but your skills' scripts (no pipes, no `&&`, no `$`, no globs), any script changed
since the run started, and any MCP argument your rules do not allow. A delivery's write tool has
every argument pinned and may be called once. A fix runs inside the CLI's sandbox with only the
commands you list, and with `publish: "off"` nothing of it leaves your machine. Scripts get a minimal
environment, with your shell configuration kept out. The details are in
[docs/reviews.md](docs/reviews.md#tools), and how to report a way around them is in
[SECURITY.md](SECURITY.md).

## Documentation

- [Discovery](docs/discovery.md) and [tracking](docs/tracking.md): how pull requests are found and followed
- [The review queue](docs/queue.md): who waits, in which order, and why
- [Review asks](docs/asks.md): ask for a review with a reaction, read by a command or a session
- [Reviews](docs/reviews.md): the budget, a run, the guard, what is recorded
- [Skills](docs/skills.md): the format, the configuration, tools
- [Notifications](docs/notifications.md): the inbox, `vidan watch`, and `vidan notify` for other tools
- [ADR 0001](docs/adr/0001-event-journal.md): why an append-only journal is the source of truth

## License

[Apache-2.0](LICENSE)
