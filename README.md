<h1 align="center">vidan</h1>

<p align="center">
  <b>Code review that does its homework.</b><br>
  A daemon on your machine that picks up your team's pull requests and reviews them with Claude Code:
  your rules, your context, your subscription.
</p>

<p align="center">
  <a href="https://github.com/stuparm/vidan/actions/workflows/ci.yml"><img src="https://github.com/stuparm/vidan/actions/workflows/ci.yml/badge.svg" alt="ci"></a>
  <a href="https://goreportcard.com/report/github.com/stuparm/vidan"><img src="https://goreportcard.com/badge/github.com/stuparm/vidan" alt="Go Report Card"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-blue.svg" alt="License: Apache-2.0"></a>
</p>

<p align="center">
  <img src="site/assets/vidan.gif" width="100%" alt="A pull request opens on GitHub; vidan, on your machine, picks it up, checks it out in a worktree, asks Claude whether it fixes the ticket and how far it reaches, runs the tests and comments on the pull request.">
</p>

vidan runs on your machine and watches GitHub for the pull requests waiting for you. When one opens,
it checks it out in its own worktree and asks Claude Code what a careful reviewer would ask: does it
do what the ticket asks, how far does it reach, do the tests pass. Then it reports back on the pull
request.

> **Status.** vidan is young. Today it finds the pull requests, checks them out, reviews them with
> your skills, keeps every review on your machine (`vidan reviews show`) and posts it as a comment:
> when you ask (`vidan reviews post`), or by itself for a repository you set to post (`review.post`).
> Running the tests comes next: see the [roadmap](#roadmap).

## How it works

1. **Watch.** vidan follows your GitHub searches (`review-requested:@me`, your team) from your
   machine, every few minutes. Nothing runs on GitHub's side.
2. **Pick up.** A pull request that waits for you, and has gone quiet for a while, is next, within the
   review budget you set.
3. **Check out.** It gets its own worktree of your local clone, removed afterwards. Your branches and
   working tree are never touched.
4. **Ask Claude.** `claude -p` reviews it with your skills: does it fix the ticket, how far does it
   reach, which of your rules does it break. Optionally a bug pass first lists candidate bugs, and
   the review verifies each one. Every tool call passes `vidan guard` first.
5. **Report.** Every finding cites one of your rules and a line of the diff, and the review is
   recorded on your machine, ready to read again, and posted as a comment on the pull request when
   you ask, or right away for a repository set to post.

## Why vidan

- 🧠 **Your reviewer, not a generic one.** What a review checks lives in skills: markdown files in the
  open [Agent Skills](https://agentskills.io) format, per repository. A finding that cites no rule of
  yours, or no file of the diff, is rejected and kept on record with the reason, and so is one below
  your `min_severity`: a review holds what is worth fixing, not nits.
- 🔎 **Context beyond the diff.** Skills ship scripts (the history behind the changed lines, the
  references a change touches) and ask for read-only MCP tools (your tickets, your metrics). You
  allow each tool by name, and every argument it may get, with a pattern it must match.
- 🛡️ **Safe to leave alone.** Every tool call passes `vidan guard` before it runs, and every result is
  audited against the guard's log: a call that slipped past stops the run. The pull request's text is
  data, never instructions, and a pull request cannot rewrite `CLAUDE.md`, `AGENTS.md` or `.claude/`
  for its own review: those come from the merge base.
- ✋ **Hands off your clone.** Each review gets its own worktree, removed afterwards. Your clone's
  branches, index, working tree and hooks are never touched.
- 💸 **Spending you decide.** A budget of reviews per interval, a cost and a time limit per review,
  caps on retries of one head, and a breaker that stops reviewing after three failures in a row.
- 📼 **Everything on the record.** An append-only event journal in SQLite holds what was discovered,
  who reviewed what and when, what each run was given, what it cost and what it found.
- 🏠 **Your machine, your subscription.** vidan drives the Claude Code CLI you already use, on the
  login you choose, and checks that login's organization and the CLI's version before every review.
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
logged in (or `GITHUB_TOKEN`), and, for reviews, the [Claude Code](https://claude.com/claude-code) CLI
logged in.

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

Ctrl-C stops a review cleanly: it is recorded as abandoned and its worktree removed.

**5. Watch what it does.** In another terminal, or a tmux pane:

```sh
vidan watch           # reviews posted, done or failed, live; ↵ opens one, d clears it
```

## What it costs

vidan is free. A review runs on your Claude Code CLI and spends your Claude usage, and how much
depends mostly on your skills and the size of the change. What we see:

| Setup | One review |
|---|---|
| Rules and data skills | about $0.50 to $2, a few minutes |
| The same, with the bug pass | about $5 to $9, 10 to 20 minutes |

Every review stops at `review.claude.max_budget_usd` or `timeout`, whichever comes first, and
`review_count` caps how many run per `review_interval`.

## Commands

| Command | What it does |
|---|---|
| `vidan init` | check your setup and write a first configuration, in a clone (`--clone`, `--skills`, `--force`) |
| `vidan run [--once]` | discover, track and review, until stopped |
| `vidan queue` | the pull requests waiting for review, and why the others are not |
| `vidan review <url>` | review one pull request now (`--dry-run`, `--merged`, `--as-of`, `--output`) |
| `vidan reviews show <url\|run>` | print a recorded review |
| `vidan reviews post <url\|run>` | post it as a comment on its pull request (`--dry-run`, `--force`) |
| `vidan skills` | the skills, rules, scripts and tools each repository is reviewed with |
| `vidan watch` | the inbox of notifications, live in a terminal or a tmux pane: open, follow the link, clear |
| `vidan inbox` | list the notifications, or clear them (`clear ID...`, `clear -all`) |
| `vidan notify "<title>"` | add a notification, from another tool (`-kind`, `-url`, `-body`, `-from`, `-key`) |
| `vidan events` | the journal, event by event |

## Skills

A skill is a directory with a `SKILL.md`: what to check, as numbered rules, and how to work. It can
add `scripts/*.py`, which the reviewer may run with plain arguments, and `references/` to read. A
skill that needs a tool asks for it, and your configuration decides:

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

vidan assumes every pull request is hostile. The reviewer runs read-only under the CLI's
`--restricted` mode with an explicit tool list; `vidan guard` refuses any path outside the run, any
shell command but your skills' scripts (no pipes, no `&&`, no `$`, no globs), any script changed
since the review started, and any MCP argument your rules do not allow. Scripts get a minimal
environment, with your shell configuration kept out. The details are in
[docs/reviews.md](docs/reviews.md#tools), and how to report a way around them is in
[SECURITY.md](SECURITY.md).

## Roadmap

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="site/assets/roadmap-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="site/assets/roadmap-light.svg">
  <img src="site/assets/roadmap-light.svg" alt="vidan's roadmap: what is done, what is being built now, and what comes next.">
</picture>

The roadmap is drawn from [docs/roadmap.yaml](docs/roadmap.yaml).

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
