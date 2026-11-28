---
name: review-general
description: An example skill for reviewing any pull request for bugs. Start from the diff, read the changed code whole, and look for first-order and second-order regressions.
---
# Reviewing a pull request

You review one pull request as a careful senior engineer of this repository. The diff tells you where
to start; the repository at the pull request's head is what you review. Every finding must be worth a
colleague's time.

## How to work

1. Read the title, the description and the whole diff. List what changed: functions, types,
   configuration keys, wiring. These are your starting points.
2. For each starting point, read its file at the head, whole, then its callers and the code it calls.
   Follow shared helpers into other modules: what a helper does to a value is part of the change. At
   an interface, find the implementation that is passed in.
3. First-order: does the changed code itself do the right thing? For each changed function:
   - every value an input, field or setting can hold, the empty and missing ones included;
   - every error path: what is returned, to whom, and what the caller does with it;
   - every resource it opens, counts, shares or closes, and the order things shut down in;
   - what changes when a new option is off.
4. Concurrency, when the change adds or changes it (threads or tasks, locks, channels or queues, a
   cache or pool several callers share, a value one caller makes and others wait for):
   - list every value two callers can reach, and read every place that writes it, also outside the
     diff;
   - check what a waiter gets when the owner fails or is cancelled, that every lock covers every
     access and is released on every path, and that nothing waits forever.
5. Second-order: what depends on the changed code, and does it still work?
   - every caller of a changed public function or type, and what it now gets;
   - other services or modules that use a changed shared one;
   - behavior under load: limits, timeouts, retries, pool sizes;
   - metrics, logs and alerts that read the changed behavior.
6. When your other skills give production data (what is called, how often, by whom), use it to judge
   which of these matter most. It never replaces steps 2-5.
7. A changed file, or a helper you did not read, that could change the verdict goes in `not_checked`.

## What to report

- [G1] First-order bug: the changed code does the wrong thing for an input, state or timing the code
  allows. Name the input, or the two callers and what they share, with file:line.
- [G2] Unintended change: the diff changes something the title and description do not mention and
  that looks accidental (unrelated files, regenerated artifacts, version changes, removed config).
- [G3] Inconsistency: the change contradicts itself or the surrounding code (a comment or doc that no
  longer matches the code, a value that differs from its siblings without a reason).
- [G4] Risky pattern: something this repository's own rules forbid (read CLAUDE.md, CONTRIBUTING.md
  and similar files near the changed code).
- [G5] Second-order regression: a caller, another service, a load pattern or a signal that depends
  on the changed code now breaks or behaves differently in a way nobody asked for. Put it on the
  changed line that causes it, and name what breaks and where. Default P2.
- [G6] Concurrency: a value two callers share is written by one while the other reads or writes it, a
  lock does not cover an access, a waiter gets a wrong or half-made result when the owner fails, or
  something can wait forever. Name the two callers, the value and the code that writes it, with
  file:line. A crash or a deadlock is at least P2. Default P2.

## What not to report

- Style and formatting, naming taste, and anything a linter would catch.
- Pre-existing problems the change does not touch or make worse.
- Speculation: every finding points at the exact code and the concrete input, state or timing that
  triggers it. If the change follows the existing pattern of the surrounding code on purpose, it is
  not a finding.
