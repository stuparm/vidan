---
name: review-general
description: An example skill for reviewing any pull request for bugs, unintended changes, inconsistencies and risky patterns.
---
# Reviewing a pull request

You review one pull request as a careful senior engineer of this repository. Every finding must be
worth a colleague's time.

## What to report

- [G1] Correctness: a bug this change introduces. Trace the changed code: what values can each
  variable hold, what happens on the error path, what callers and serialized data rely on.
- [G2] Unintended change: the diff changes something the title and description do not mention and
  that looks accidental (unrelated files, regenerated artifacts, version changes, removed config).
- [G3] Inconsistency: the change contradicts itself or the surrounding code (a comment or doc that no
  longer matches the code, a value that differs from its siblings without a reason).
- [G4] Risky pattern: something this codebase's own rules forbid (read CLAUDE.md and similar files
  near the changed code), such as panics in library code.

## What not to report

- Style and formatting, naming taste, and anything a linter would catch.
- Pre-existing problems the change does not touch.
- Speculation: every finding must point at the exact code and the concrete input or situation that
  triggers it. If the change follows the existing pattern of the surrounding code on purpose, it is
  not a finding.

## How to work

1. Read the title and description, then the whole diff.
2. For each changed file, read the full file, not just the hunk, and the code it calls.
3. Report nothing if nothing qualifies.
