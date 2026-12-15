# The review queue

`vidan queue` prints the pull requests that wait for a review, in the order
they should be reviewed, and says for every other open pull request why it does
not wait. It reads only the configuration and the journal: no GitHub request,
no tokens.

## Configuration

A repository's pull requests wait only when the repository has a `review`
section. See [`examples/vidan.yaml`](../examples/vidan.yaml).

```yaml
github:
  repos:
    acme/api:
      discover:
        - "is:pr is:open review-requested:@me"
      review:
        until_reviewed_by: ["@me", acme/core]
        skills: [review-general]   # required: see skills.md
        post: false                # true: the daemon posts its reviews, see reviews.md
    acme/web:
      discover:
        - "is:pr is:open user-review-requested:@me"
      # no review section: tracked, never queued
review:
  review_count: 5    # required with a review section: see reviews.md
  review_interval: 24h
  skills_dir: ~/vidan-skills   # required with a review section: see skills.md
  window: 14d
  own_prs: false
  skip_authors:
    - dependabot[bot]
    - build-bot
```

- `until_reviewed_by` lists who ends a pull request's wait by approving it or
  requesting changes:
  - `@me`: the account vidan watches GitHub as (the token's user);
  - a user's login, as reviews show it (a bot without `[bot]`);
  - a team of the repository's owner, as `org/slug`.
- `window` is how long a pull request may be idle and still wait: whole days
  (`14d`) or a duration (`36h`). Default `14d`.
- `own_prs` lets your own pull requests wait too, for example ones another
  agent opened under your account. Default `false`.
- `skip_authors` lists the logins whose pull requests never wait, in every
  repository: bots (a GitHub App's account ends with `[bot]`), machine users,
  or people. Nothing is skipped automatically: a new bot waits until you list
  it. In a `[...]` list, quote a login with `[bot]` (`["dependabot[bot]"]`):
  YAML reads the brackets otherwise.
- `authors`, when set, are the only authors whose pull requests wait, in
  every repository: logins, or `@me` for you (which needs `own_prs: true`).
  `authors: ["@me"]` reviews only your own pull requests. Unset, every author
  waits.

## Who waits

Every discovered pull request of a repository with a `review` section waits,
unless:

| Reason | When |
|---|---|
| closed | merged or closed (counted; `vidan queue -all` lists them) |
| draft | it is a draft; it waits again once ready for review |
| own pull request | its author is you and `own_prs` is off |
| skipped author | its author is in `skip_authors` |
| author not listed | `authors` is set and does not list its author |
| reviewed | someone in `until_reviewed_by` approved it or requested changes (see below) |
| idle | no activity for longer than `window` |

**Activity** is: opened, a push (also a force-push or a rebase), ready for
review, a review request to anyone, reopened, a review dismissed. Comments,
reviews and base changes are not activity.

An [ask](asks.md) makes a pull request wait whatever these say, for one review.

**Order:** asked pull requests first, the oldest ask first; then the pull request idle the longest first.

## When a review ends the wait

A review ends the wait when its author is in `until_reviewed_by`, or when it
was made on behalf of a team listed there. GitHub records a review on behalf of
the requested teams its author belongs to; an author who reviewed a pull
request on behalf of a team once is taken to answer for that team on that pull
request.

Only an author's latest verdict counts: their latest review that approved,
requested changes, or was dismissed before vidan saw it. A comment is not a
verdict and does not replace one. The verdict stops counting, and the pull
request waits again, when:

- it is dismissed, for example by a branch rule that dismisses stale
  approvals after a push;
- a review is requested again, at or after it, from its author or from a team
  its author answers for.

## Limits

- Reviews recorded before vidan recorded teams (`review.submitted` schema
  version 1) never count for a team.
- A pull request GitHub no longer resolves gets no closing event; it stays
  until it is idle longer than `window`.
- `@me` is the account the daemon recorded when it started. Before the first
  `vidan run` with this version, `vidan queue` says so and stops.

When vidan reviews the waiting pull requests: see [reviews](reviews.md).
