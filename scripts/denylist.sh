#!/bin/sh
# Fails if the working tree or the git history contains any pattern from a
# private deny-list. The list lives outside the repository, because the names
# it protects must never be committed, not even as patterns.
#
# Location: $VIDAN_DENYLIST, else ${XDG_CONFIG_HOME:-~/.config}/vidan/denylist.
# Format: one case-insensitive fixed string per line; blank lines and lines
# starting with # are ignored.
set -eu

list="${VIDAN_DENYLIST:-${XDG_CONFIG_HOME:-$HOME/.config}/vidan/denylist}"
if [ ! -f "$list" ]; then
	echo "denylist: $list not found, skipping" >&2
	exit 0
fi

patterns="$(mktemp)"
trap 'rm -f "$patterns"' EXIT
grep -v -e '^#' -e '^[[:space:]]*$' "$list" >"$patterns" || true
if [ ! -s "$patterns" ]; then
	echo "denylist: $list has no patterns, skipping" >&2
	exit 0
fi

status=0
# Tracked and untracked (but not ignored) files.
if git grep -I -n -i -F --untracked -f "$patterns" -- .; then
	status=1
fi
# Every commit message and diff on every ref.
if git rev-parse --verify -q HEAD >/dev/null; then
	if git log --all -p --no-color | grep -n -i -F -f "$patterns"; then
		status=1
	fi
fi

if [ "$status" -ne 0 ]; then
	echo "denylist: private names found (see matches above)" >&2
else
	echo "denylist: clean" >&2
fi
exit "$status"
