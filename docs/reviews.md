# Reviews

`vidan run` reviews the pull requests that wait in the [review queue](queue.md),
one at a time, within a review budget. The reviewer is `review.reviewer`:

- `noop` (the default) reviews nothing and spends no tokens, so the journal
  shows what vidan would review, and when.
- `claude` reviews each head as [`vidan review`](#one-pull-request-vidan-review)
  does: the pull request checked out as a worktree of `local_dir`, the
  reviewer run read-only with the repository's skills, and the findings and
  sections recorded with the run. `vidan reviews show <url>` prints the result.

## Configuration

```yaml
review:
  reviewer: claude       # or noop, the default
  review_count: 4        # required once a repository has a review section
  review_interval: 1h
  quiet: 30m
  min_severity: P2       # P3, the default, shows every finding
  claude: { ... }        # required with reviewer claude; see below
```

Each repository's `review` section also lists the skills its pull requests
are reviewed with ([skills.md](skills.md)); `vidan run` checks them at start.

- `review_count` is how many reviews vidan starts in any `review_interval`:
  `-1` without limit, `0` none. It has no default, so that reviews never start
  by themselves. The runs are counted from the journal over the last
  `review_interval`, so a restart does not refill the budget. `-1` is refused
  with `reviewer: claude`, since every review spends money.
- `review_interval` is at least `1h`, and required when `review_count` is
  above 0.
- `quiet` is how long a pull request must go without a push before vidan
  reviews its head. Default `30m`.
- `min_severity` is the least severe finding a review shows, `P0` to `P3`;
  default `P3`, every finding. It applies to `vidan review` too. The reviewer
  is not told about it: it rates each finding by the scale alone (P0 breaks
  production or loses data, P1 a bug normal use hits, P2 an edge-case bug or
  a risky gap, P3 minor), and vidan keeps a finding below the threshold in the
  run as rejected, with the reason `below min_severity`. The text output
  counts those in one line; `--output json` lists them. The threshold is
  recorded with the run (`run.started`'s `review.min_severity`).
- With `reviewer: claude`, every reviewed repository needs `local_dir`, and
  `vidan run` checks what `vidan review` checks (skills, the clone's origin,
  the CLI's version and login) for all of them before it starts; any problem
  refuses the start. At start it logs the worst case: `review_count` times
  `review.claude.max_budget_usd` per `review_interval`.

## When vidan reviews

After every successful tracking pass, vidan takes the first pull request in
queue order (the one idle the longest) that:

- has a head: its latest push is recorded;
- has a head vidan has not reviewed yet: a new push makes it ready again;
- has a head that has not failed too often (below);
- has been quiet for `quiet` since its last push.

It starts a run when no other run is open and the budget allows. A failed run
counts against the budget but does not mark the head as reviewed.

With `reviewer: claude`, a run is prepared before it is recorded: vidan reads
the pull request from GitHub, checks that it is still open, not a draft, and
at the same head, checks the CLI again, and checks the head out. If any of
that fails for now (the head moved, GitHub or git failed, the login expired),
nothing is recorded, no budget is spent, and vidan tries the next pull request
in the queue (but none after a CLI or login problem). A head whose diff is
over the limit is recorded as a failed run (`error_kind` `prepare`).

A review runs inside the tick, so discovery and tracking wait for it (up to
`review.claude.timeout`); afterwards both passes are due at once.

### What stops vidan from spending again

- **Per head.** A head stops being reviewed (`failed` in `vidan queue`) until
  a new push when:
  - a run failed with `error_kind` `budget`, `timeout` or `prepare`: the same
    input would fail, and spend, the same again;
  - two runs failed after their session ran (it took a turn or cost
    something);
  - four runs were started, whatever their status.
- **In a row.** Three failed reviews in a row halt the scheduler until vidan
  restarts, with an ERROR in the log: the environment is broken (the CLI was
  upgraded past `max_version`, the login expired, a usage limit), not the pull
  requests. Discovery and tracking go on.
- **One daemon.** `vidan run` holds a lock on `<state dir>/run.lock` and a
  second one refuses to start: it would abandon the first one's run and
  review the head again. If a run's `run.finished` turns out to be written by
  another process anyway, the scheduler halts.

A manual `vidan review` may run at the same time as the daemon, also on the
same clone: each run holds a lock on its own directory, and a run's
worktree is removed by another run only when the run that made it is dead.

### Running it

Start the daemon in a terminal, with the log in the state directory:

```
caffeinate -is vidan run 2>> ~/.local/state/vidan/vidan.log
```

`caffeinate -i` keeps the Mac from sleeping while idle, `-s` from sleeping
on AC power; closing the lid on battery still sleeps it, and vidan goes on
when it wakes. The first Ctrl-C (or closing the terminal) stops a review in
progress (it is recorded as `abandoned`, its worktree removed) and then
vidan; a second Ctrl-C kills it at once. A CLI or login problem found before a
review logs `reviews blocked` at ERROR on every tick until it is fixed. The log has a `review started` and a `review run` line per review,
with the status, findings, turns, cost and run ID.

`vidan queue` shows the budget and, for each waiting pull request, one of:
`next`, `ready` (another goes first), `reviewing`, `reviewed this head`,
`failed (n runs), waits for a push`, `quiet until …`, `no head yet`,
`over budget`, `off`.

## What is recorded

| Event | Payload |
|---|---|
| `run.started` (v2) | `head_sha`, `reviewer`, `versions`, and `decision`: the inputs of the decision, `attempt` (1 for the reviewer's first run of this head), `position` in the queue, `last_activity`, `last_push`, `quiet`, `review_count`, `review_interval`, `interval_start`, `runs_before`. Version 1 had the decision's fields at the top level. |
| `run.finished` (v2) | `head_sha`, `status` (`succeeded`, `failed`, `abandoned`, `cancelled`), `error_kind`, `error` (for people); for a reviewer that ran, what its session cost and returned (see below) |

The daemon's run events come from source `engine` with agent `vidan`; the
actor is the account vidan watches GitHub as. The subject carries the run ID,
`run.started` points to the `pr.head_changed` that set the head
(`causation_id`), and `run.finished` to its `run.started`.

With `reviewer: claude`, `run.started` also carries `review` and the CLI's
version in `versions`, and the run ends with one batch: a `finding.reported`
per accepted finding and a `section.reported` per section (source `reviewer`,
caused by the `run.started`), then `run.finished` with what the session cost
and returned, as for [`vidan review`](#what-a-review-records). If that batch
cannot be written, `run.finished` is written alone (`failed`, `vidan`), so
that a paid run is never left open. Daemon runs are named like one-shot runs,
`<time>-<owner>-<repo>-<number>-<head>`, and their directories are in
`<state dir>/runs/` too.

Only the configured reviewer's runs count: switching from `noop` to a real
reviewer starts with every head unreviewed. A run left open by a crash or a
kill is finished as `abandoned` at the next tick; the first `run.finished` of a
run is the one that counts.

## One pull request: `vidan review`

```
vidan review --dry-run https://github.com/acme/api/pull/123
vidan review --dry-run --merged https://github.com/acme/api/pull/98
```

`vidan review` reviews one pull request named by its URL, outside the queue:
it checks everything a review needs, prepares the run (below), runs the
reviewer and prints the report. `--dry-run` only checks and describes.

- The report goes to stdout, in the form `--output` names: `text` (the
  default), `markdown` (as the pull request comment would read) or `json`.
  What vidan does meanwhile (the description, one line per file the reviewer
  reads) goes to stderr; `--quiet` turns that off. `--dry-run --output json`
  prints the description as JSON.
- `--skills a,b` reviews with only those of the repository's skills.
- The reviewer runs under `--restricted`, with Read, Grep and Glob, plus the
  tools its skills are allowed ([Tools](#tools)), and no skill or slash
  command; the run stops if the session it starts has anything more.
- The skills' text goes into the reviewer's system prompt; the prompt names
  only paths. The pull request's text reaches the reviewer only as files it
  reads, and its instructions tell it that this text is data, not orders.
- A finding must cite one of the skills' rules and a file the diff touches,
  and be at least as severe as `review.min_severity`; vidan keeps the others
  in the run as rejected, with the reason.
- The answer is short: a section is a few lines (one when its skill found
  nothing that changes the verdict), there are no suggestions or follow-ups
  outside the findings, `not_checked` has at most three items, and the
  summary two sentences. These limits win over a skill's own "what to write".
- The run is recorded in the journal (below), also when it fails or is
  stopped. The first Ctrl-C stops the reviewer: the run is recorded as
  `abandoned`, its worktree removed and what it got done printed. A second
  Ctrl-C kills vidan at once.

- The URL is a pull request's page, `https://github.com/<owner>/<repo>/pull/<number>`,
  optionally with a tab (`/files`, `/commits`, `/checks`, `/changes`), a query
  or a fragment. The repository must be in `github.repos` with a `review`
  section (its skills) and a `local_dir` (its local clone), and
  `review.claude` must be set (see [examples/vidan.yaml](../examples/vidan.yaml)).
- An open pull request is reviewed as of now, a draft too. A merged one only
  with `--merged`, and then as of its merge, so that the production data a
  skill reads describes the code before it shipped. A pull request closed
  without merge is refused. `--as-of <RFC 3339 time>` sets the review time
  instead. A review time more than 30 days back gets a warning: metrics,
  profiles and logs from then may be gone.
- It checks that the skills load, that `local_dir` is a work tree whose origin
  is the repository, that the CLI's version is within `min_version` and
  `max_version`, and that the login in `config_dir` (the CLI's default one when
  `config_dir` is not set) belongs to `expect_org`.
  It reads the pull request with one GitHub API call and writes nothing.

### Tools

The reviewer reads the pull request and the code with Read, Grep and Glob.
A skill can give it more ([skills.md](skills.md)):

- **Scripts.** A skill's `scripts/*.py`, run with Bash as
  `python3 <the script in the run's skills copy>` and arguments. Listing the
  skill for a repository is what allows them.
- **MCP tools.** The tools a skill asks for in `allowed-tools`, if
  `review.claude.allowed_tools` lists them, with ToolSearch to load them.
  `review.claude.tool_args` lists every argument each may get, with a
  regular expression its value must match (`match`), the exact string it
  must be (`value`), or its JSON type; a call with any other argument, or a
  value that does not fit, is refused.

Before every tool call the CLI runs `vidan guard` (a PreToolUse hook, with
the run's policy in `review/policy.json`). The guard only refuses:

- a tool the run does not have;
- a path outside the context directory, the checkout and the skills copy,
  after links are resolved;
- a Bash command that is not one of the run's scripts with plain or
  single-quoted arguments: no pipe, redirect, `&&`, `;`, `$`, backtick, glob,
  `~`, `=word`, or second command, and no argument that is a path outside the
  repository;
- a script whose content changed since the review started;
- an MCP call with an argument its rules do not allow.

A call the guard lets through must still pass the CLI's own rules, which vidan
sets to the same tools. The guard logs every decision (`review/guard.jsonl`),
and vidan checks each tool result against that log: a call that ran without a
decision, or ran although refused, stops the run (`error_kind` `vidan`). The
guard never exits with 1, which the CLI reads as "go on".

The scripts' environment is minimal: `PATH`, `HOME`, `USER`, `LOGNAME`,
`LANG`, `review.claude.env`, and what vidan sets: `TMPDIR` (the run's `tmp/`),
`SHELL=/bin/zsh` with `ZDOTDIR` an empty directory of the run (the CLI runs
Bash after loading a snapshot of the user's shell configuration; this keeps
yours out), and where things are, so that the scripts take no paths from the
reviewer: `VIDAN_CONTEXT`, `VIDAN_CHECKOUT`, `VIDAN_GIT_DIR` (the local
clone's git directory), `VIDAN_MERGE_BASE`, `VIDAN_REVIEW_AT` (RFC 3339).

Without MCP tools the run also passes `--strict-mcp-config`, which keeps the
account's connectors out entirely. With them, the connectors are offered, and
the CLI's rules and the guard refuse every tool but the allowed ones.

### The run

Without `--dry-run`, `vidan review` prepares a run in
`<state dir>/runs/<time>-<owner>-<repo>-<number>-<head>/`:

- `checkout/`: the pull request's head, checked out as a worktree of
  `local_dir`. Only what the clone lacks is fetched (the head and base
  commits, by SHA, over HTTPS with vidan's GitHub token); no branch or ref is
  created and no `FETCH_HEAD` written, and the clone's branches, index and
  working tree are never touched. The clone's hooks do not run, and symbolic
  links are checked out as plain files. The files that instruct coding agents
  (`CLAUDE.md`, `AGENTS.md`, `.mcp.json`, and everything under `.claude/` and
  `.cursor/`, at any depth) are restored from the merge base, so that a pull
  request cannot change what the reviewer is told. The worktree is removed at
  the end unless `--keep`; worktrees left by a run that died are removed by
  the next one.
- `review/`: what the reviewer was given (`instructions.md`, `prompt.md`,
  `schema.json`), what it did (`events.jsonl`, the CLI's event stream) and the
  report (`result.json`); with a bug pass, the same for the pass in
  `review/bugpass/`.
- `context/`: `pr.json` (the pull request in the shape `gh pr view --json`
  prints, with its commits), `pr.diff` (merge base to head, at most 4 MiB:
  a bigger pull request is refused) and `meta.json` (what was reviewed, as of
  when, and from which commits).

git runs with your global and system git configuration ignored, so a URL
rewrite there does not apply; the clone's own `.git/config` does.

### The bug pass: `review.bug_pass`

```yaml
review:
  bug_pass:
    effort: xhigh
    max_budget_usd: 8
    timeout: 15m
github:
  repos:
    acme/api:
      review:
        skills: [review-general, api-rules, api-data]
        bug_pass_skills: [review-general, api-rules]
```

A single review session spends most of its turns on what its skills ask for
(context, data, sections), so a bug that needs a value followed through
several files is easy to miss. With `review.bug_pass`, every review with
Claude starts with a second session whose only job is to list candidate bugs,
for recall:

- It gets Read, Grep and Glob, behind the same guard, with the context and
  the checkout as its only roots: no skill scripts, no MCP tools, none of
  `review.claude.env` and no `VIDAN_` variables. Its instructions are vidan's
  (angles: line by line, removed behavior, callers and callees, concurrency
  and shared values, lifecycle and wrappers, a sweep), plus the text of the
  repository's `bug_pass_skills` as context.
- It answers with at most 15 candidates: file, line, angle, summary and a
  failure scenario. vidan keeps the ones that name a regular file of the
  checkout, cleans and cuts their text, numbers them `C1`, `C2`, ... and
  writes them to `context/bugpass.json`.
- The review then reads `bugpass.json` and gives every candidate a verdict:
  `confirmed` (a serious defect this change causes, its trigger traced: a P0
  or P1 finding; serious is a crash, a hang, data loss, a security hole, or
  something that worked before and now fails every time for an input
  production can send, unless that refusal is what the change is for), `trigger_unconfirmed` (the
  mechanism holds, the trigger depends on what the code does not show: a P2
  finding that says "Trigger not confirmed"), `not_serious`, `refuted`,
  `not_caused` or `unclear`. Only the first two become findings, in the
  review's own words and on a changed line; a candidate without a verdict is
  recorded as `unclear`. The comment shows findings only, never candidates,
  and never names one by its id.
- The pass has its own `max_budget_usd`; `review.claude.timeout` covers the
  pass and the review together, so the pass's `timeout` must be shorter. A
  pass that runs out of budget or time, or returns no or bad output, leaves
  no candidates: the review runs without them and says so in what was not
  checked. A pass stopped by Ctrl-C, refused at init, caught by the audit, or
  failed in the CLI (a usage limit, for one) fails the run, so the daemon
  tries the head again.
- `result.json` has a `bug_pass` block: its status, time, turns, cost, tokens,
  the candidates and the verdicts. The run's `duration_ms`, `turns`,
  `cost_usd` and `tokens` are the two sessions' together. The journal keeps
  the totals only; `vidan review --output json` prints the block, `vidan
  reviews show` does not. Its files are in `review/bugpass/`.

### What a review records

A run is recorded in the journal when it ends, in one batch, so it is never
open there: the daemon cannot take it for a run left by a crash. Dry runs,
and failures before the run is prepared, are not recorded. A run killed
outright (a second Ctrl-C, `kill -9`) keeps its directory but is not recorded.

| Event | Source | Payload |
|---|---|---|
| `run.started` (v2) | `cli` | `head_sha`, `reviewer` (`claude`), `versions` (vidan's and the CLI's), and `review`: `title`, `url`, `kind`, `merge_base`, `review_at`, `skills`, `set_hash`, `model` (as configured), `min_severity` |
| `finding.reported` (v1) | `reviewer` | one per accepted finding: `head_sha` and the finding as the reviewer returned it. The subject's `finding_id` is `<run>/f<n>`, from 1 in severity order. |
| `section.reported` (v1) | `reviewer` | one per section: `skill`, `title`, `markdown`, `tags` |
| `run.finished` (v2) | `cli` | `status`, `error_kind`, `error`, then `model` and `cli_version` (the session's), `turns`, `duration_ms` (on vidan's clock), `cost_usd`, `tokens`, `summary`, `not_checked`, `rejected` (the findings vidan did not accept, with the reason), and `files`: the SHA-256 of each file of the run's directory except `checkout/` and `tmp/` |

The actor is `vidan`. `error_kind` is one of `timeout`, `budget` (the session
hit `max_budget_usd`), `init` (the session had more than a review may use),
`no_output`, `schema`, `cli` (the CLI failed otherwise), `stopped` (Ctrl-C;
the status is then `abandoned`) and `vidan` (vidan failed around the
session).

The scheduler leaves one-shot runs out: one may have used only some of the
skills, or another review time, so it neither marks a head as reviewed nor
uses the budget.

## The review knowledge base: `vidan reviews show`

```
vidan reviews show https://github.com/acme/api/pull/123
vidan reviews show --output json 20261117T101500Z-acme-api-123-0123456789
```

prints a recorded review in the same forms as `vidan review`: the newest run
of the pull request a URL names (the daemon's `noop` runs left out), or the
run a run ID names.

The reviews are read from tables in the journal's database (`reviews`,
`review_findings`, `review_sections`), derived from the run, finding and
section events. Every command that reads them first applies the events
recorded since; when a new vidan derives them differently, it deletes their
rows and derives them again from the whole journal, in one transaction. The
events are never touched. A database whose tables a newer vidan built is
refused.

## A comment on the pull request: `vidan reviews post`

```
vidan reviews post --dry-run https://github.com/acme/api/pull/123
vidan reviews post https://github.com/acme/api/pull/123
```

posts a recorded review as a new comment on its pull request, under the
account of vidan's GitHub token. It is the one thing vidan writes to GitHub:
when asked, or by the daemon for a repository with `review.post` (below).

- A URL posts the newest review of the pull request's current head that
  succeeded; a run ID posts that run. A run that did not succeed, or the
  daemon's `noop` run, is never posted.
- `--dry-run` reads the pull request and its comments, says what it would do,
  and prints the comment; it posts and records nothing. `vidan reviews show
  --output markdown` prints the same comment.
- A head gets one comment. Before posting, vidan looks for a comment of the
  token's own account whose last line is the marker of that head
  (`<!-- automated-review run=<run> head=<sha> -->`, hidden when rendered);
  when there is one, it posts nothing. `--force` posts another, and also
  posts a review of a head the pull request has moved past. A closed or
  merged pull request is refused.
- A lock in the state directory keeps two vidans on one machine from posting
  at once; two machines posting for one account are not covered.
- The comment's first line is `review.comment_header`, a template with
  `{head}` (the head's first 10 characters): only letters, digits, spaces,
  parentheses and hyphens, so it can carry no link or mention, and never
  vidan's own name. Default `automated review of {head}`. A comment that
  would name vidan anywhere is not posted (a failed post, in the inbox). Then the summary, the findings (with
  links to their lines at the head), the sections, what was not checked, and
  how many findings were left out below `min_severity`. A comment is at most
  65,000 bytes; a longer one is cut at a line, and says so.
- The reviewer's text is made inert first: every `@` (also as an HTML
  entity), `<`, `![`, scheme (`https:`), `www.`, reference into another
  repository (`owner/repo#12`) and line-leading `/` gets an invisible word
  joiner, and its own links keep their text only. So the comment pings no
  one, shows no image or HTML, links nowhere of its own and runs no slash
  command.
- A posted comment is recorded as `comment.posted` (v1, source `cli`, or
  `engine` when the daemon posted it; actor the token's account): `head_sha`, `comment_id`, `url`, `posted_at`,
  `body_sha256`, and `truncated`, `forced`, `backfilled`. A comment found on
  GitHub with no event for it (a crash, a request that timed out after GitHub
  took it) is recorded then, with `backfilled`. `vidan reviews show` prints
  the comments of a run.

### The daemon posts: `review.post`

```yaml
github:
  repos:
    acme/api:
      review:
        until_reviewed_by: ["@me"]
        skills: [review-general]
        post: true
```

With `post: true` (it needs `review.reviewer: claude`), `vidan run` posts every
review it runs of that repository, as `vidan reviews post` would, after the
tick that ran it. Nobody reads the review before it is published.

- Only reviews the daemon ran: a one-shot `vidan review` is never posted by
  the daemon. And only from the moment the repository started posting: a
  review from before `post` was turned on is posted only when a later
  [ask](asks.md) names its head. Each repository's place is two journal cursors, `post:<owner/name>`
  for its runs and `post-asks:<owner/name>` for its asks; turning `post` off
  and on again skips the reviews and asks in between. A review whose post a
  stop or crash cut off is posted after the restart.
- It posts only on a private repository, a pull request from the repository
  itself (not a fork), and a pull request whose author is the token's
  account, or any author's when the review answers an [ask](asks.md).
  Anything else is left for `vidan reviews post`, by hand. An asked review
  left so gets a `not posted` line in `vidan watch` that says why.
- A head whose comment is recorded in the journal is never posted again, even
  if the comment was deleted on GitHub. A head the pull request moved past, or
  a closed or merged pull request, is not posted; the daemon never forces.
- A post that fails is tried again with the next pass, up to 5 times; a
  permanent refusal (403, 404, 410, 422) is not retried, and a rate limit
  waits. The daemon never waits for the posting lock: while `vidan reviews
  post` holds it, the pass is skipped.
- The log says `review posted` with the comment's URL, or `review not posted`
  with the reason.
