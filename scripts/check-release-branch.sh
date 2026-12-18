#!/usr/bin/env bash
# Git flow guard for pull requests into main (docs/GIT_FLOW.md):
#   - the head branch must be release/X.Y.Z or hotfix/X.Y.Z
#   - VERSION must equal X.Y.Z and be greater than the latest vX.Y.Z tag
#   - CHANGELOG.md must contain a non-empty section for X.Y.Z
#   - README.md must name vX.Y.Z as the latest release: the documents are
#     brought up to date before a release (docs/GIT_FLOW.md §5), and this
#     line is the one every release must touch
# Usage: scripts/check-release-branch.sh <head-branch>
set -euo pipefail

head="${1:?usage: check-release-branch.sh <head-branch>}"
semver='[0-9]+\.[0-9]+\.[0-9]+'

if [[ ! "$head" =~ ^(release|hotfix)/($semver)$ ]]; then
  echo "error: only release/X.Y.Z or hotfix/X.Y.Z branches may target main (got '$head')" >&2
  exit 1
fi
branch_version="${BASH_REMATCH[2]}"

version="$(tr -d '[:space:]' < VERSION)"
if [[ "$version" != "$branch_version" ]]; then
  echo "error: VERSION is '$version' but the branch is for '$branch_version'" >&2
  exit 1
fi

latest="$(git tag --list 'v*' --sort=-v:refname | grep -E "^v$semver$" | head -1 || true)"
if [[ -n "$latest" ]]; then
  highest="$(printf '%s\n%s\n' "${latest#v}" "$version" | sort -V | tail -1)"
  if [[ "$highest" != "$version" || "${latest#v}" == "$version" ]]; then
    echo "error: VERSION $version must be greater than the latest tag $latest" >&2
    exit 1
  fi
fi

"$(dirname "$0")/changelog-section.sh" "$version" > /dev/null

if ! grep -qF "Latest release: [v$version](" README.md; then
  echo "error: README.md does not name v$version as the latest release: update the documents before the release (docs/GIT_FLOW.md §5)" >&2
  exit 1
fi
echo "ok: $head releases v$version (previous: ${latest:-none})"
