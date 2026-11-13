# Tracking pull requests

Once a pull request is discovered (see [discovery](discovery.md)), `vidan run`
reads its timeline every `track_every` (default `1m`) and records what changed
as events, until the pull request is merged, closed or deleted.

Only pull requests of the repositories listed in `github.repos` are read.
When a repository is removed from the list, its open pull requests are skipped
and their tracking state is left as it was; each pass logs how many were
skipped as `unwatched`. When the repository is listed again, tracking resumes
where it stopped:

- timeline items and reviews from the pause are recorded with GitHub's times
  (reviews: the latest 50 of a pull request);
- pushes from the pause are recorded one by one with their times, as long as
  they are among the latest 100 pushes of the branch;
- mergeability and checks are recorded as they are at resumption: their
  changes during the pause are not seen.

## What is recorded

| Event | When | Payload |
|---|---|---|
| `pr.review_requested` | a review was requested | `reviewer`: `kind` (user, team, bot, mannequin, unknown) and `login` (`org/slug` for a team) |
| `pr.review_request_removed` | a review request was withdrawn or satisfied | same as above |
| `review.submitted` | a review was submitted | `review_id`, `state`, `commit_sha` (the head it was made on), `on_behalf_of` (the teams, as `org/slug`, whose review request it answered; `[]` for none; missing in schema version 1). `state` is `DISMISSED` when the review was dismissed before vidan first saw it: that is not a verdict, and the matching `review.dismissed` carries the original one |
| `review.dismissed` | a review was dismissed | `review_id`, `review_author`, `previous_state` |
| `pr.converted_to_draft`, `pr.ready_for_review` | the draft state changed | none |
| `pr.merged` | merged | `merge_commit_sha` |
| `pr.closed`, `pr.reopened` | closed or reopened | `state_reason` for closed |
| `pr.base_changed` | the base branch was changed | `from`, `to`, `automatic` (GitHub retargeted it after the old base was deleted) |
| `pr.base_force_pushed` | the base branch was rewritten | `ref`, `before`, `after` |
| `pr.head_changed` | the pull request's branch got a new head | `before`, `after`, `forced`, `activity` (push, force_push, pr_merge, branch_creation), `time_source` |
| `pr.mergeability_changed` | GitHub's merge check of the head changed | `head_sha`, `mergeable` (MERGEABLE, CONFLICTING, UNKNOWN while computing), `merge_commit_sha` (GitHub's test merge, what tests should run on) |
| `ci.changed` | the combined state of the head's checks changed | `head_sha`, `state` (SUCCESS, FAILURE, ERROR, PENDING, EXPECTED, or `none` without checks), counts by state |

Each event's dedup key is GitHub's node ID of the timeline item or review, so
reading the same item twice records it once.

Reviews are the latest 50 of a pull request plus each reviewer's latest
approval or change request, so that an approval on a busy pull request is not
lost. The teams of a review are read once, when vidan first sees it, with a
separate query: inside the tracking query they would cost about twelve times
more on every pass. If that read fails, the new reviews wait for the next
pass; the rest of the pull request is recorded. `occurred_at` is GitHub's
timestamp of the item; for a review, the moment it was submitted.

## The head, its mergeability and its checks

- **Pushes come from the repository activity API**, the only GitHub source
  with the time of a normal (not forced) push; the timeline has only forced
  pushes, and commit dates are set by the committer's machine. The same
  GraphQL query that reads the timeline also reads the current head, so the
  activity API is asked only when the head changed: once per pull request when
  it is first tracked, then once each time the head is seen to have changed,
  which may cover several pushes.
- **Pushes are followed by their commits, not by time.** From the current head,
  vidan follows each push's `before` commit back to the head it recorded last,
  so several pushes between two reads are recorded one by one, and pushes of an
  older pull request on a reused branch name are not mixed in. When a pull
  request is first tracked, its pushes are recorded back to the head it was
  opened with.
- **A head waits for its push.** GitHub can show a new head a few seconds
  before the activity API shows the push. vidan then records nothing for that
  head, and none of its checks, until the push appears. If it has not appeared
  after five minutes, or the head's repository cannot be read (a deleted or
  inaccessible fork), the change is recorded with the time vidan first saw the
  head, and `time_source: observed` says so. A waiting head that is replaced
  before it is recorded (for example while vidan was stopped) starts a new
  wait, for the new head.
- **Mergeability and checks** come from the same query, at no extra cost, and
  are recorded when they change for the current head, with the time vidan read
  them and `github` as the actor. A state that comes back (checks re-run:
  PENDING, SUCCESS, PENDING) is recorded every time: these events are keyed by
  a per-pull-request change counter that is written in the same transaction.
  Checks of a commit other than the head (a read in the middle of a push) are
  skipped until the next read. Neither is recorded once a pull request is
  merged or closed.
- **`UNKNOWN` mergeability can last.** It usually resolves within seconds, but
  GitHub can leave a pull request `UNKNOWN` for days, even when asked again
  through the REST API. Anything that waits for a test merge must give up
  after a while.
- Within one read, events are written in the order they happened on GitHub,
  since the journal's order is the order in which they are applied.

## How it reads

- **Batched.** One GraphQL query reads up to 25 pull requests. Larger queries
  are priced cheaply but time out. A pass over 64 pull requests costs about 3
  points of the 5,000-point hourly budget.
- **Incremental.** Each pull request has a cursor, stored next to the journal
  and written in the same transaction as the events it led to. The next read
  starts two minutes before the newest item already recorded; items read
  again are dropped by their dedup keys. When a pull request has more than a
  page of new items, the next read continues exactly at the last one, so a
  burst of items cannot be read forever.
- **Reviews are read apart from the timeline.** A review's timeline time is
  when its author started it, while it was pending and invisible to others.
  Filtering by that time would skip a review started before the last read and
  submitted after it. vidan reads the latest 50 submitted reviews on every pass
  instead. On a pull request that already had more than 50 reviews when it was
  first tracked, the older ones are not recorded.
- **A dismissed review keeps its verdict.** If a review is submitted and
  dismissed between two reads, it is first seen as `DISMISSED`; the
  `review.dismissed` event carries the state it had before.
- **Tracking stops** when a pull request is merged, closed or deleted, after
  recording the events of that read. If discovery later finds a closed pull
  request open again, tracking resumes where it stopped, and the reopening is
  recorded.
- **Team reviewers** are visible only for organizations the token can see;
  others are recorded as `unknown`.
- **Rate limits** delay only the activity that hit them: discovery and
  tracking use separate budgets.
