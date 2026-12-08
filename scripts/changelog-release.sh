#!/usr/bin/env bash
# Builds the CHANGELOG.md section for a release from the changelog.d/
# fragments plus any entries still under [Unreleased], leaves an empty
# [Unreleased] above it, and deletes the fragments.
# Usage: scripts/changelog-release.sh X.Y.Z [YYYY-MM-DD] [repo root]
set -euo pipefail
version="${1:?usage: $0 X.Y.Z [YYYY-MM-DD] [repo root]}"
date="${2:-$(date -u +%F)}"
root="${3:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "not a version: $version" >&2; exit 2; }
[[ "$date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || { echo "not a date: $date" >&2; exit 2; }
cd "$root"
changelog=CHANGELOG.md
if grep -qE "^## \[$version\]" "$changelog"; then
  echo "$changelog already has a section for $version" >&2; exit 1
fi
"$root/scripts/check-changelog.sh" --fragments-only "$root"

types=(added changed deprecated removed fixed security)
titles=(Added Changed Deprecated Removed Fixed Security)
work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT

# Entries already under [Unreleased], per section.
awk -v dir="$work" '
  /^## \[Unreleased\]/ { on = 1; next }
  on && /^## \[/ { exit }
  on && /^### / { sec = tolower($2); next }
  on && sec != "" && NF { print > (dir "/" sec ".old") }
' "$changelog"

section="$work/section.md"
: >"$section"
for i in "${!types[@]}"; do
  t="${types[$i]}"
  body="$work/$t.body"
  : >"$body"
  [[ -f "$work/$t.old" ]] && cat "$work/$t.old" >>"$body"
  for f in changelog.d/*."$t".md; do
    [[ -f "$f" ]] || continue
    grep -v '^[[:space:]]*$' "$f" >>"$body"
  done
  [[ -s "$body" ]] || continue
  { echo "### ${titles[$i]}"; echo; cat "$body"; echo; } >>"$section"
done
if [[ ! -s "$section" ]]; then
  echo "nothing to release: no fragments in changelog.d and an empty [Unreleased]" >&2; exit 1
fi

# Replace the [Unreleased] block with an empty one followed by the release.
awk -v head="## [$version] - $date" -v sec="$section" '
  /^## \[Unreleased\]/ {
    print; print ""; print head; print ""
    while ((getline l < sec) > 0) print l
    skip = 1; next
  }
  skip && /^## \[/ { skip = 0 }
  !skip { print }
' "$changelog" >"$work/out.md"
mv "$work/out.md" "$changelog"
for t in "${types[@]}"; do rm -f changelog.d/*."$t".md; done
echo "CHANGELOG.md: [$version] - $date written; fragments removed"
