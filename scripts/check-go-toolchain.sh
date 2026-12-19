#!/usr/bin/env bash
# Every Go module pins the same patched toolchain. CI's setup-go reads
# go.mod and runs with GOTOOLCHAIN=local, so a go.mod without a "toolchain"
# line (Dependabot drops it when a dependency raises the "go" line) builds and
# runs govulncheck with whatever Go the runner image ships, which may carry
# standard-library vulnerabilities. The toolchain must also be at least the
# "go" line, and all modules must name the same one.
# Usage: scripts/check-go-toolchain.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"
bad=0
fail() { echo "check-go-toolchain: $1: $2" >&2; bad=1; }
newest_of() { printf '%s\n%s\n' "$1" "$2" | sort -V | tail -1; }
expected=""
while IFS= read -r mod; do
  language="$(awk '$1 == "go" { print $2 }' "$mod")"
  toolchain="$(awk '$1 == "toolchain" { sub(/^go/, "", $2); print $2 }' "$mod")"
  if [[ -z "$toolchain" ]]; then
    fail "$mod" "has no toolchain line; add 'toolchain go<patched release>' (CI uses GOTOOLCHAIN=local)"
    continue
  fi
  if [[ "$(newest_of "$language" "$toolchain")" != "$toolchain" ]]; then
    fail "$mod" "toolchain go$toolchain is older than 'go $language'"
  fi
  expected="${expected:-$toolchain}"
  [[ "$toolchain" == "$expected" ]] || fail "$mod" "toolchain go$toolchain differs from go$expected in the other modules"
done < <(git ls-files | grep -E '(^|/)go\.mod$')
exit "$bad"
