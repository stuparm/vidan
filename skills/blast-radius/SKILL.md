---
name: blast-radius
description: An example of a review that looks beyond the diff, at how far a change reaches in production, from profiles, metrics and real usage data.
---
# Blast radius of a change

Estimate how much of production a change can affect, so that its author and reviewers know where a
mistake would hurt. This example only names the kinds of evidence. Your copy of it names your data
sources: exactly which profiles, metrics and usage data to read, and how.

## What to report

- [B1] Hot path: a changed function that CPU or allocation profiles of a production service show on a
  hot path. Name the service, the profile and the function's share.
- [B2] Real callers: who calls the changed code in production, and with which inputs, from request logs
  or analytics. Report a change in behavior that frequent callers or inputs would hit.
- [B3] Traffic: the request rate, error rate and latency of the endpoints or jobs the change touches,
  from metrics, so that a reader knows how much traffic a mistake would reach.

## How to work

1. List the changed functions, endpoints and jobs from the diff.
2. Look each one up in the profiles, metrics and usage data available to you, over a recent window that
   ends when the review starts.
3. Give every number with its source and time range. When you find no data, say so; never estimate
   without data.
