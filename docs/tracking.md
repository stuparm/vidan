# Tracking pull requests

Once a pull request is discovered (see [discovery](discovery.md)), `vidan run`
reads its timeline every `track_every` (default `1m`) and records what changed
as events, until the pull request is merged, closed or deleted.

## What is recorded

| Event | When | Payload |
|---|---|---|
| `pr.review_requested` | a review was requested | `reviewer`: `kind` (user, team, bot, mannequin, unknown) and `login` (`org/slug` for a team) |
| `pr.review_request_removed` | a review request was withdrawn or satisfied | same as above |
| `review.submitted` | a review was submitted | `review_id`, `state`, `commit_sha` (the head it was made on). `state` is `DISMISSED` when the review was dismissed before vidan first saw it: that is not a verdict, and the matching `review.dismissed` carries the original one |
| `review.dismissed` | a review was dismissed | `review_id`, `review_author`, `previous_state` |
| `pr.converted_to_draft`, `pr.ready_for_review` | the draft state changed | none |
| `pr.merged` | merged | `merge_commit_sha` |
| `pr.closed`, `pr.reopened` | closed or reopened | `state_reason` for closed |
| `pr.base_changed` | the base branch was changed | `from`, `to`, `automatic` (GitHub retargeted it after the old base was deleted) |
| `pr.base_force_pushed` | the base branch was rewritten | `ref`, `before`, `after` |

Each event's dedup key is GitHub's node ID of the timeline item or review, so
reading the same item twice records it once. `occurred_at` is GitHub's
timestamp of the item; for a review, the moment it was submitted.

Commits and pushes to the pull request's own branch are not read from the
timeline. Pushes will come from the repository activity API, the only source
that also gives the time of a normal (not forced) push.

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
