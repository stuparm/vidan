# Discovering pull requests

`vidan run` finds the pull requests you care about with GitHub search, and
records each one in the journal the first time it sees it.

## Configuration

vidan reads `~/.config/vidan/vidan.yaml` (or `$XDG_CONFIG_HOME/vidan/vidan.yaml`,
or the file `$VIDAN_CONFIG` names). See [`examples/vidan.yaml`](../examples/vidan.yaml).

```yaml
github:
  repos:
    acme/api:
      discover:
        - "is:pr is:open user-review-requested:@me"
        - "is:pr is:open team-review-requested:acme/core"
    acme/web:
      discover:
        - "is:pr is:open user-review-requested:@me"
  discover_every: 5m
```

- `repos` lists the repositories you watch, as `owner/name`, each with its own
  GitHub search queries. Queries are per repository because what you look for
  differs between them: a team may review one repository and not exist in
  another. Use any qualifier that search supports, except the ones that pick
  repositories (`repo:`, `org:`, `user:`): vidan adds `repo:owner/name` to
  every query itself. `user-review-requested:@me` matches review requests
  addressed to you; `review-requested:@me` also matches requests to your teams.
- Pull requests of repositories that are not listed are neither discovered nor
  tracked. Removing a repository pauses tracking of its open pull requests;
  listing it again resumes it (see [tracking](tracking.md)).
- Names are compared without regard to case, as on GitHub. Only exact
  repository names are accepted: no wildcards and no whole organizations.
- `discover_every` is how often the queries run: at least `1m`, `5m` when unset.
  Each query is one search request, and GitHub search allows 30 requests per
  minute, so all repositories together may have at most 30 queries.

The top-level `github.discover` list of earlier versions is an error: move its
queries under the repositories they are meant for.

Unknown keys are errors, so a typo does not silently fall back to a default.

The token comes from `$GITHUB_TOKEN`, or else from the GitHub CLI
(`gh auth token`). It is never written to logs.

The journal lives in `~/.local/state/vidan/vidan.db` (or
`$XDG_STATE_HOME/vidan/`, or `$VIDAN_STATE_DIR`).

## How discovery works

On every pass, each query runs once, limited to its repository. For every pull
request it returns that is not in the journal yet, vidan fetches the pull
request and appends a `pr.discovered` event with its title, author, branches,
head SHA and the query that found it, as sent to GitHub (with the `repo:`
qualifier).

- **Once per pull request, ever.** The event's dedup key is derived from the
  repository and number only. A pull request that leaves a query (for example
  after you review it) and comes back is not discovered again.
- **Known pull requests cost nothing.** The journal is checked before fetching,
  so a pass that finds nothing new makes one search request per query and no
  other request.
- **Search lags.** GitHub's search index can be a few minutes behind. Discovery
  tolerates this; tracking a pull request's changes does not use search.
- **100 per query.** vidan reads the first page, most recently updated first,
  and logs a warning when a query matches more.
- **Only the query's repository.** A pull request of another repository in a
  query's result (for example after a repository was renamed) is skipped with
  a warning.
- **A repository that cannot be searched** (a typo in its name, or no access)
  fails its queries on every pass: GitHub answers 422, saying the repository
  does not exist or cannot be viewed. The other queries still run.
- **`OR`, `AND` and `NOT` apply to text only.** GitHub rejects a query that
  combines qualifiers with them (for example `author:@me OR
  review-requested:@me`) with 422; write two queries instead.
- **Rate limits.** A failing query does not stop the others. A rate limit stops
  the pass, and the next pass waits until GitHub allows requests again.
  Missing permissions (for example an organization that enforces SAML SSO for
  your token) are reported as errors and never mistaken for rate limits.

## Time

Events record when something happened on GitHub's clock, not the laptop's:
vidan follows the `Date` header of GitHub's responses. A `pr.discovered` event
carries the moment of discovery; the pull request's own creation time is in its
payload.

## Who did it

For every event vidan observes on GitHub, `actor` is the GitHub login that
caused the fact (for `pr.discovered`, the pull request's author) and `agent` is
`human`, also when the login is a bot. `agent: vidan` is reserved for what
vidan itself does under your account. A deleted account appears as `ghost`, as
it does on GitHub.

After discovery, vidan follows the pull request's timeline: see
[tracking](tracking.md). Which pull requests wait for your review: see
[the review queue](queue.md).
