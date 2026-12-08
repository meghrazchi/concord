#!/usr/bin/env bash
# Print the CHANGELOG.md section for one version (Keep a Changelog format).
# Usage: scripts/changelog-section.sh 1.2.3 [CHANGELOG.md]
set -euo pipefail

version="${1:?usage: changelog-section.sh <version> [file]}"
file="${2:-CHANGELOG.md}"

section="$(awk -v v="$version" '
  $0 ~ "^## \\[" v "\\]" { found = 1; next }
  found && /^## \[/       { exit }
  found                   { print }
' "$file")"

# grep, not ${section//[[:space:]]/}: bash 3.2 (macOS) replaces in
# quadratic time and spins for minutes on a large section.
if ! grep -q '[^[:space:]]' <<<"$section"; then
  echo "error: no non-empty section for [$version] in $file" >&2
  exit 1
fi
printf '%s\n' "$section"
