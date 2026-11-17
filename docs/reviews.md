# Reviews

`vidan run` reviews the pull requests that wait in the [review queue](queue.md),
one at a time, within a review budget. For now the reviewer is `noop`: it
reviews nothing and spends no tokens, so the journal shows what vidan would
review, and when.

## Configuration

```yaml
review:
  review_count: 5        # required once a repository has a review section
  review_interval: 24h
  quiet: 30m
```

Each repository's `review` section also lists the skills its pull requests
are reviewed with ([skills.md](skills.md)); `vidan run` checks them at start.

- `review_count` is how many reviews vidan starts per `review_interval`:
  `-1` without limit, `0` none. It has no default, so that reviews never start
  by themselves.
- `review_interval` is at least `1h`, and required when `review_count` is
  above 0. Intervals are counted from when `vidan run` starts, and a restart
  starts a new one with a fresh budget. For reviews spread evenly, use a count
  of 1 and a shorter interval: `4h48m` gives five a day.
- `quiet` is how long a pull request must go without a push before vidan
  reviews its head. Default `30m`.

## When vidan reviews

After every successful tracking pass, vidan takes the first pull request in
queue order (the one idle the longest) that:

- has a head: its latest push is recorded;
- has a head vidan has not reviewed yet: a new push makes it ready again;
- has been quiet for `quiet` since its last push.

It starts a run when no other run is open and the budget of the current
interval allows. A failed run counts against the budget but does not mark the
head as reviewed.

`vidan queue` shows the budget and, for each waiting pull request, one of:
`next`, `ready` (another goes first), `reviewing`, `reviewed this head`,
`quiet until …`, `no head yet`, `over budget`, `off`.

## What is recorded

| Event | Payload |
|---|---|
| `run.started` (v2) | `head_sha`, `reviewer`, `versions`, and `decision`: the inputs of the decision, `attempt` (1 for the reviewer's first run of this head), `position` in the queue, `last_activity`, `last_push`, `quiet`, `review_count`, `review_interval`, `interval_start`, `runs_before`. Version 1 had the decision's fields at the top level. |
| `run.finished` (v2) | `head_sha`, `status` (`succeeded`, `failed`, `abandoned`, `cancelled`), `error_kind`, `error` (for people); for a reviewer that ran, what its session cost and returned (see below) |

The daemon's run events come from source `engine` with agent `vidan`; the
actor is the account vidan watches GitHub as. The subject carries the run ID, `run.started` points
to the `pr.head_changed` that set the head (`causation_id`), and `run.finished`
to its `run.started`.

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
- For now the reviewer reads only: it gets the Read, Grep and Glob tools
  under `--restricted`, no MCP server, skill or slash command, and the run
  stops if the session it starts has anything more. A skill with scripts
  needs tools it does not get yet, so leave such skills out with `--skills`.
- The skills' text goes into the reviewer's system prompt; the prompt names
  only paths. The pull request's text reaches the reviewer only as files it
  reads, and its instructions tell it that this text is data, not orders.
- A finding must cite one of the skills' rules and a file the diff touches;
  vidan keeps the others in the run as rejected, with the reason.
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
  `max_version`, and that the login in `config_dir` belongs to `expect_org`.
  It reads the pull request with one GitHub API call and writes nothing.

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
  report (`result.json`).
- `context/`: `pr.json` (the pull request in the shape `gh pr view --json`
  prints, with its commits), `pr.diff` (merge base to head, at most 4 MiB:
  a bigger pull request is refused) and `meta.json` (what was reviewed, as of
  when, and from which commits).

git runs with your global and system git configuration ignored, so a URL
rewrite there does not apply; the clone's own `.git/config` does.

### What a review records

A run is recorded in the journal when it ends, in one batch, so it is never
open there: the daemon cannot take it for a run left by a crash. Dry runs,
and failures before the run is prepared, are not recorded. A run killed
outright (a second Ctrl-C, `kill -9`) keeps its directory but is not recorded.

| Event | Source | Payload |
|---|---|---|
| `run.started` (v2) | `cli` | `head_sha`, `reviewer` (`claude`), `versions` (vidan's and the CLI's), and `review`: `title`, `url`, `kind`, `merge_base`, `review_at`, `skills`, `set_hash`, `model` (as configured) |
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
