#!/usr/bin/env bash
# A dependency manifest that no automated update covers goes stale silently
# until a scanner fails on a published vulnerability (a nested Go module kept
# a vulnerable golang.org/x/net while the root module was current). Every
# directory holding a tracked go.mod, package.json or OpenTofu lock file must
# be listed under the matching ecosystem in .github/dependabot.yml.
# Usage: scripts/check-dependency-updates.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"
config=.github/dependabot.yml
[[ -f "$config" ]] || { echo "$config is missing" >&2; exit 1; }
# Directories listed for an ecosystem: "directory:" or "directories: [...]"
# lines of the block that starts with that package-ecosystem.
listed() {
  awk -v eco="$1" '
    /^  - package-ecosystem:/ { gsub(/["\047]/, ""); on = ($3 == eco); next }
    on && /^    director(y|ies):/ {
      sub(/^    director(y|ies):[ \t]*/, ""); gsub(/[][",\047]/, " ")
      for (i = 1; i <= NF; i++) print $i
    }' "$config"
}
bad=0
check() { # ecosystem, file name pattern
  local eco="$1" pattern="$2" dirs d
  dirs="$(listed "$eco")"
  while IFS= read -r f; do
    [[ -n "$f" ]] || continue
    d="/$(dirname "$f")"; d="${d%/.}"; [[ -n "$d" ]] || d=/
    if ! grep -qxF -- "$d" <<<"$dirs"; then
      echo "$config: $f is not covered; add \"$d\" to the $eco entry" >&2
      bad=1
    fi
  done < <(git ls-files | grep -E "$pattern" | grep -v node_modules || true)
}
check gomod '(^|/)go\.mod$'
check npm '(^|/)package\.json$'
check opentofu '(^|/)\.terraform\.lock\.hcl$'
if git ls-files | grep -qE '^\.github/workflows/' && ! listed github-actions | grep -qx /; then
  echo "$config: workflows exist but github-actions \"/\" is not listed" >&2
  bad=1
fi
exit "$bad"
