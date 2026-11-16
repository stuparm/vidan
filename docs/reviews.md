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
| `run.started` | `head_sha`, `reviewer`, `attempt` (1 for the reviewer's first run of this head), `versions`, and the inputs of the decision: `position` in the queue, `last_activity`, `last_push`, `quiet`, `review_count`, `review_interval`, `interval_start`, `runs_before` |
| `run.finished` | `head_sha`, `status` (`succeeded`, `failed`, `abandoned`, `cancelled`), `error_kind`, `error` (for people) |

Both come from source `engine` with agent `vidan`; the actor is the account
vidan watches GitHub as. The subject carries the run ID, `run.started` points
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

`vidan review` reviews one pull request named by its URL, outside the queue.
For now it only checks everything a review needs and prints what it would
review (`--dry-run`); the review itself comes next.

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
