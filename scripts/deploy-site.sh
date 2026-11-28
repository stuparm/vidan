#!/bin/sh
# Deploys vidan.dev: site/ as it is on origin/main, which passed the pre-push
# checks, never the working tree, to the Cloudflare Pages project vidan.
#
# Once, by hand: npx wrangler login (check the account with npx wrangler
# whoami), then npx wrangler pages project create vidan --production-branch main,
# and add vidan.dev as the project's custom domain in the Cloudflare dashboard.
set -eu

wrangler=wrangler@4.164.0
project="${VIDAN_PAGES_PROJECT:-vidan}"

git fetch -q origin main
commit="$(git rev-parse origin/main)"
message="$(git log -1 --format=%s "$commit")"
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
git archive "$commit" site | tar -x -C "$dir"

cd "$dir"
npx --yes "$wrangler" pages deploy site --project-name "$project" --branch main \
	--commit-hash "$commit" --commit-message "$message" --commit-dirty=false
