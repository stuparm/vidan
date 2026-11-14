# Review skills

What vidan's reviewer checks, and how, lives in skills: markdown files the
reviewer is given before it reads a pull request. Each repository lists the
skills its pull requests are reviewed with, because each has its own product,
tests and data.

For now vidan only loads and checks skills; the reviewer that reads them comes
next.

## Where skills live

vidan reads skills from one directory, the one `review.skills_dir` names, and
from nowhere else: what a review checks is always text you chose.

- Keep your skills directory in its own git repository: vidan does not version
  it.
- [`skills/`](../skills) in vidan's repository holds examples, such as
  `review-general` and `blast-radius`. vidan never reads them unless you point
  `skills_dir` there. Copy the ones you want into your directory and make them
  yours: say what only you know, such as what your product is and where your
  profiles and metrics live.

## Configuration

```yaml
github:
  repos:
    acme/api:
      discover: ["is:pr is:open review-requested:@me"]
      review:
        until_reviewed_by: ["@me", acme/core]
        skills: [api-product, review-general, blast-radius]
review:
  skills_dir: ~/vidan-skills
```

- `skills` is required in every `review` section, in the order the reviewer
  reads them. There is no default set.
- `skills_dir` is required as soon as a repository has a `review` section,
  like `review_count`: without it the configuration does not load, for
  `vidan queue` too. `~/` is expanded, and a relative path is relative to the
  configuration file.

`vidan run` refuses to start when a listed skill is missing or broken. A broken
skill that no repository lists does not stop it. When no repository has a
`review` section, it reads no skills.

## A skill

A skill is a directory named after the skill, holding one `SKILL.md`: the
[Agent Skills](https://agentskills.io) format, of which vidan reads a subset.

```markdown
---
name: api-product
description: What the API product is, who calls it, and what a change must not break.
---
# The API product

Context the reviewer needs, in prose.

## What to report

- [P1] A change to a public endpoint's response that existing clients would not parse.
- [P2] ...
```

- The frontmatter sets `name` (the directory's name: lowercase letters, digits
  and single hyphens, at most 64 characters) and `description` (at most 1024
  characters). `license`, `compatibility` and `metadata` are allowed;
  `allowed-tools` is not, because vidan decides the reviewer's tools. Any other
  key is an error.
- A **rule** is a top-level list item that starts with an id in brackets:
  `- [G1] …`, an uppercase letter, then letters or digits, ending in a digit.
  Findings cite rules as `api-product/P1`. Indented items, items in fenced code
  blocks and other list items are prose. A skill may have no rules at all, for
  example one that only describes the product.
- vidan reads only `SKILL.md`: any other file or directory in a skill's
  directory is an error, so that nothing is silently left out of the review.
  Names that start with a dot (`.git`) are ignored, and so are files at the
  top of the skills directory (a README).
- A `SKILL.md` is UTF-8 with LF line endings, at most 64 KiB, without a byte
  order mark, and without a line that is `<skill …>` or `</skill>`.

## The set and its hash

A repository's set is the text the reviewer is given: each listed skill's
`SKILL.md`, in the listed order, between `<skill name="…">` and `</skill>`
lines, the skills separated by an empty line. It is at most 256 KiB. Its hash,
the SHA-256 of that text, identifies the set: the same skills in the same
order give the same hash, and any change gives a new one.

## `vidan skills`

```
$ vidan skills
skills dir: /home/me/vidan-skills

REPO      SKILL           SHA       RULES  SIZE
acme/api  api-product     5e6f7a8b  2      1.2 KB
          review-general  1a2b3c4d  4      1.6 KB
          blast-radius    9f8e7d6c  3      2.4 KB
          set 3a4b5c6d                     5.3 KB

not used by any repository: draft-ideas
```

`vidan skills -repo acme/api -print` prints the set's text exactly as the
reviewer gets it. The command exits with an error when a set cannot be built
or a skill is broken, even one no repository uses.
