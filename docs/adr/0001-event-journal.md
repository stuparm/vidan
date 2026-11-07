# ADR 0001: An append-only event journal in SQLite is the source of truth

Status: accepted

## Context

vidan watches pull requests, reviews some of them with a local coding agent,
and acts on the result. Three needs shape how it stores what happens:

- **History is the product.** A dashboard should show which checks pass, how
  long reviews wait, and how many tokens cancelled runs wasted. An agent should
  be able to study past reviews and propose improvements. Many of those
  questions are not known yet.
- **Outcomes arrive late.** A revert or an incident can come weeks after a
  review. Judging the review needs the facts as they were when it was made.
- **It runs on a laptop.** The process sleeps, crashes and restarts. Work must
  resume without being repeated or lost.

A table that keeps only each pull request's current state answers none of
these: every update overwrites what came before.

## Decision

Every fact is appended to a journal of events. All other state (pull requests,
revisions, runs, the dashboard, the agent-facing views) is derived from it.

- **One envelope for every event:** a type with a schema version, a subject
  (repository, pull request, vidan's own object ids), a source, an actor, an
  agent (`human` or `vidan`, because vidan acts under the user's own account), a
  causation and a correlation id, and a JSON payload.
- **`seq` is the order.** It is an `AUTOINCREMENT` integer, gap-free and never
  reused. Event ids are ULIDs, but wall-clock time is not trusted for ordering:
  laptops sleep and clocks skew.
- **Appends are idempotent.** Every event carries a dedup key, built by rule:
  the source's stable id where one exists, otherwise a hash of the event's type,
  subject and the values that make it unique. Seeing the same fact twice, on the
  next poll or after a crash, appends nothing.
- **One writer.** A single goroutine owns all writes. Each batch is one
  `BEGIN IMMEDIATE` transaction that inserts the new events and, in the same
  transaction, applies them to derived state. Derived state is updated only for
  events actually inserted, so it is always equal to a rebuild from the log.
- **Readers use separate read-only connections** in WAL mode and never block
  the writer.
- **SQLite through a pure-Go driver,** so vidan is a single static binary.

## Consequences

- New questions can be answered over the whole history by adding a projection.
- Derived state can be dropped and rebuilt from the journal at any time.
- Event payloads are a long-lived contract: a type's schema version must be
  readable forever.
- Dedup keys must be chosen with care. A key that is too coarse silently drops
  real events; one that is too fine records the same fact twice.

## Notes

- `INSERT ... ON CONFLICT DO NOTHING` was not used for dedup: SQLite consumes an
  `AUTOINCREMENT` value even for a row the conflict clause drops, which leaves
  gaps in `seq`. The journal checks the key first, inside the write
  transaction.
