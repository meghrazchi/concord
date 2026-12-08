#!/usr/bin/env bash
# Changelog entries live in changelog.d/ fragments (changelog.d/README.md):
# branches merged in parallel all edited the same [Unreleased] block of
# CHANGELOG.md and conflicted on every merge. This check fails when
#   - a fragment is badly named, empty, or not Markdown bullet points, or
#   - CHANGELOG.md gained lines under [Unreleased] since <base> (add a
#     fragment instead; scripts/changelog-release.sh writes CHANGELOG.md).
# Usage: scripts/check-changelog.sh [--fragments-only] [repo root] [base]
set -euo pipefail
only=false
if [[ "${1:-}" == --fragments-only ]]; then only=true; shift; fi
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
base="${2:-origin/develop}"
cd "$root"
bad=0
for f in changelog.d/*; do
  [[ -e "$f" ]] || continue
  name="$(basename "$f")"
  [[ "$name" == README.md ]] && continue
  if [[ ! "$name" =~ ^[a-z0-9][a-z0-9-]*\.(added|changed|deprecated|removed|fixed|security)\.md$ ]]; then
    echo "$f: name must be <topic>.<added|changed|deprecated|removed|fixed|security>.md" >&2; bad=1; continue
  fi
  if ! grep -q '[^[:space:]]' "$f"; then
    echo "$f: empty fragment" >&2; bad=1; continue
  fi
  if [[ "$(grep -v '^[[:space:]]*$' "$f" | head -1)" != "- "* ]]; then
    echo "$f: must start with a Markdown bullet (\"- \")" >&2; bad=1
  fi
  if grep -nE '^#' "$f" >/dev/null; then
    echo "$f: no headings; the file name gives the section" >&2; bad=1
  fi
done
$only && exit "$bad"

unreleased() { awk '/^## \[Unreleased\]/ {on = 1; next} on && /^## \[/ {exit} on && NF && !/^### / {print}'; }
if ! git rev-parse -q --verify "$base^{commit}" >/dev/null; then
  echo "base $base not found: fetch it (a shallow checkout cannot run this check)" >&2; exit 1
fi
if git cat-file -e "$base:CHANGELOG.md" 2>/dev/null; then
  added="$(comm -13 <(git show "$base:CHANGELOG.md" | unreleased | sort -u) <(unreleased <CHANGELOG.md | sort -u))"
  if [[ -n "$added" ]]; then
    echo "CHANGELOG.md: new lines under [Unreleased] since $base; put them in a changelog.d/ fragment instead (changelog.d/README.md):" >&2
    printf '  %s\n' "${added:0:300}" >&2
    bad=1
  fi
fi
exit "$bad"
