# Discovering pull requests

`vidan run` finds the pull requests you care about with GitHub search, and
records each one in the journal the first time it sees it.

## Configuration

vidan reads `~/.config/vidan/vidan.yaml` (or `$XDG_CONFIG_HOME/vidan/vidan.yaml`,
or the file `$VIDAN_CONFIG` names). See [`examples/vidan.yaml`](../examples/vidan.yaml).

```yaml
github:
  discover:
    - "is:pr is:open user-review-requested:@me"
    - "is:pr is:open team-review-requested:acme/core"
  discover_every: 5m
```

- `discover` lists GitHub search queries. Use any qualifier that search
  supports. `user-review-requested:@me` matches review requests addressed to
  you; `review-requested:@me` also matches requests to your teams.
- `discover_every` is how often the queries run: at least `1m`, `5m` when unset.
  GitHub search allows 30 requests per minute.

Unknown keys are errors, so a typo does not silently fall back to a default.

The token comes from `$GITHUB_TOKEN`, or else from the GitHub CLI
(`gh auth token`). It is never written to logs.

The journal lives in `~/.local/state/vidan/vidan.db` (or
`$XDG_STATE_HOME/vidan/`, or `$VIDAN_STATE_DIR`).

## How discovery works

On every pass, each query runs once. For every pull request it returns that is
not in the journal yet, vidan fetches the pull request and appends a
`pr.discovered` event with its title, author, branches, head SHA and the query
that found it.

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
[tracking](tracking.md).
