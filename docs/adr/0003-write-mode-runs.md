# ADR 0003: Write-mode runs: the sandbox runs the code, vidan commits and pushes

Status: accepted

## Context

A pipeline's fix turns a delivered triage into a change: a session edits the code in the job's
worktree, builds it and runs its tests. Building and testing run code the model wrote, steered by an
alert or a ticket that anyone who can make a service misbehave can shape. Everything vidan ran
before only read: the guard's path and argument rules were enough. They are not for a `go test` that
runs a test file the session just wrote.

## Decision

- **Two layers decide, a third confines.** The guard decides every call as before, now with write
  roots for Edit and Write and a list of commands for Bash; the CLI's own rules say the same; the
  CLI's sandbox (Seatbelt on macOS) confines what a command can reach once it runs. A write-mode
  policy without the sandbox is refused before the session starts.
- **The session never runs git.** vidan commits from a snapshot: each changed file read once from
  the worktree through a root that no link can leave, into a private index, then `commit-tree` on
  the job's base. A process the session left running cannot change what is committed. The worktree's
  `.git` is recorded before any session and checked before every git command, which runs with an
  explicit git directory and the clone's hooks and fsmonitor off.
- **A push only creates.** A fix branch is pushed by SHA with an empty lease, so a branch that
  exists is never moved. vidan opens no pull request: a person opens it from the fix line's link,
  after reading it, and that is when CI first runs the branch's code.
- **A fix runs after its triage, not instead of it.** The triage's job finishes when its overview is
  posted; the fix runs on in the pipeline's fix lane with its own `fix.started` and `fix.finished`
  events, one fix at a time, so the next triage never waits behind it.

## Consequences

- Tests that start a local server cannot run in a fix session (the sandbox refuses local ports); the
  fix says so and CI runs them.
- Fix sessions have no data tools unless a skill's script reaches a domain you allow.
- `fix.publish: off` (a shadow) runs everything up to the commit and keeps the patch and the pull
  request's text; nothing is posted or pushed.
