# Security

vidan runs an AI agent on code that other people wrote, unattended, on your machine. Its safety is
the point of the project, so a way around it is a bug worth reporting, and reporting it privately
first matters.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting: the **Security** tab of this repository, then **Report a
vulnerability**. Please do not open a public issue, pull request or discussion for it.

Say what you did, what happened and what you expected, with the vidan version (`vidan version`),
the Claude Code CLI version (`claude --version`) and your OS. A pull request, skill or config that
reproduces it is the most useful thing you can send.

vidan is maintained by one person. You will get an answer as soon as possible, usually within a
week, and a fix or a plan for one before anything is disclosed. You will be credited in the release
notes unless you ask not to be.

## What vidan protects

vidan treats everything a pull request contains as hostile: its title, body, commits, diff and files.
Your machine, your configuration, your skills and the Claude Code CLI are trusted. These are the
guarantees, and breaking any of them is a vulnerability:

- **The reviewer only reads.** It has Read, Grep and Glob, the scripts of the skills you listed, and
  the MCP tools your configuration allows, nothing else. The bug pass (`review.bug_pass`), a second
  session before the review, has Read, Grep and Glob only. A pull request that gets either to run
  any other command, call any other tool, or write anywhere breaks this.
- **Every tool call is decided and recorded.** `vidan guard` decides each call before it runs and
  logs the decision, and vidan checks every tool result against that log. A call that runs without a
  decision, or runs although it was refused, must stop the run.
- **Reads stay inside the run.** Paths resolve, links included, inside the run's context, the
  checkout and the skills copy. Script arguments name no path outside the repository.
- **Arguments are checked.** An MCP call gets only the arguments its rules list, with values that
  match them.
- **A pull request cannot rewrite the reviewer's instructions.** Agent instruction files
  (`CLAUDE.md`, `AGENTS.md`, `.mcp.json`, `.claude/`, `.cursor/`) are restored from the merge base,
  and the pull request's text reaches the reviewer only as files it reads.
- **Nothing reaches the scripts but what you gave them.** Their environment is a short list (see
  [docs/reviews.md](docs/reviews.md#tools)); your shell configuration, tokens and other variables stay
  out.
- **vidan writes one thing to GitHub, and only when asked:** the recorded review, as a comment on its
  pull request, when you run `vidan reviews post`, or, for a repository you set to `review.post`, when
  the daemon has reviewed it. The daemon posts only on a private repository, on a pull request from
  the repository itself whose author is the token's account, and never twice for a head. A comment
  posted anywhere else breaks this. vidan never touches your clone's branches, index, working tree or
  hooks.
- **A posted comment cannot act for you.** The reviewer's text in it is made inert before it is
  posted: it pings no one (no `@` mention, team or bot, also through an HTML entity), shows no image,
  holds no raw HTML, link or autolink of its own, writes no reference into another repository, and no
  line starts like a slash command. The comment is the recorded review and nothing else: its
  SHA-256 is recorded with the run. A comment that breaks any of this is a vulnerability.
- **Secrets stay put.** The GitHub token and your CLI login never appear in the journal, the run's
  files or the logs.
- **Spending is bounded.** A review never runs past `max_budget_usd` or `timeout`, its bug pass never
  past `bug_pass.max_budget_usd` or `bug_pass.timeout` (inside `timeout`), and the daemon never starts
  more reviews than `review_count` per `review_interval`.

## What is out of scope

- **What your own skills do.** A skill's scripts run with your access, and its references are text
  the reviewer believes. Review skills like code.
- **The quality of a review.** A pull request that only steers what the report says (a missed bug,
  a wrong finding) is a limitation, not a vulnerability, while vidan approves nothing. Please open
  an issue for it. Know that a posted comment publishes what the reviewer read (a ticket, a number
  from your metrics) to everyone who can read the pull request, and that with `review.post` nobody
  reads the review before it is published.
- **Bugs in the Claude Code CLI itself.** Report those to Anthropic. If vidan could defend against
  one, tell us too.
- **An attacker who already controls your machine, your configuration or your skills directory.**

## Supported versions

Only the latest release and `main` get security fixes.
