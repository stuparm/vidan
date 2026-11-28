# Example skills

These skills are examples of what a vidan review can do. vidan reads skills from one directory, the
one `review.skills_dir` names, and never from here unless you point it here. To use them, copy the
ones you want into your own skills directory, keep that directory in its own git repository, and
make them yours: say what only you know, such as what your product is and where your profiles and
metrics live.

| Skill | What it shows |
|---|---|
| `review-general` | a review for bugs: how to read a change, and rules for first-order and second-order regressions, concurrency, unintended changes and inconsistencies; `vidan init` installs it |
| `blast-radius` | a review that sizes a change's reach in production from profiles, metrics and usage data; your copy names your sources, read through scripts or MCP tools your configuration allows |

The format, the configuration and `vidan skills` are described in [docs/skills.md](../docs/skills.md).
