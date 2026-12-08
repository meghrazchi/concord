#!/usr/bin/env bash
# A normaliser (an exported Canonical*/Normalize*/Normalise* function) turns
# input into the form that is stored and compared. Its output must itself be a
# valid input that maps to the same value (idempotence); a bound or rule that
# is checked on the input but broken by the transform (escaping, IDNA,
# re-encoding) breaks that. Every normaliser must therefore be called from a
# Fuzz test, which asserts idempotence (see the testing skill).
# Usage: scripts/check-normalizer-fuzz.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"
dirs=()
for d in internal pkg cmd; do [[ -d "$d" ]] && dirs+=("$d"); done
((${#dirs[@]})) || exit 0
# Bodies of every Fuzz function in the repository's tests.
fuzz="$(find "${dirs[@]}" -name '*_test.go' -type f -exec awk '/^func Fuzz/{p=1} p{print} p&&/^}/{p=0}' {} +)"
bad=0
while IFS=: read -r file _ name; do
  [[ -n "$name" ]] || continue
  if ! grep -qE "(^|[^A-Za-z0-9_])${name}\(" <<<"$fuzz"; then
    echo "$file: $name is a normaliser without a Fuzz test that calls it; add one asserting idempotence (f(f(x)) == f(x), and f(x) is accepted)" >&2
    bad=1
  fi
done < <(find "${dirs[@]}" -name '*.go' ! -name '*_test.go' -type f -exec grep -HnoE '^func (\([^)]*\) )?(Canonical|Normali[sz]e)[A-Za-z0-9_]*\(' {} + |
  sed -E 's/^([^:]*:[0-9]+):func (\([^)]*\) )?/\1:/; s/\($//')
exit "$bad"
