#!/usr/bin/env bash
# Migration order guard (docs/DEVELOPMENT.md, data-access skill). goose
# refuses to apply a migration numbered below the database's current
# version, so a branch that lands after another branch's higher-numbered
# migrations would block the core rollout. Fails when:
#   - a migration this branch adds is numbered at or below the highest
#     migration on BASE (renumber it above BASE's highest), or
#   - two migrations share a version number.
# Usage: scripts/check-migration-order.sh [BASE]   (default origin/develop)
set -euo pipefail

base="${1:-origin/develop}"
dir="internal/core/store/postgres/migrations"

version() { local n; n="$(basename "$1")"; n="${n%%_*}"; echo $((10#$n)); }

bad=0
dups="$(git ls-files -- "$dir/*.sql" | while read -r f; do version "$f"; done | sort -n | uniq -d)"
if [[ -n "$dups" ]]; then
  echo "error: migration versions used more than once: $(tr '\n' ' ' <<<"$dups")" >&2
  bad=1
fi

if git rev-parse --verify -q "$base^{commit}" >/dev/null; then
  highest=0
  while read -r f; do
    [[ "$f" == *.sql ]] || continue
    v="$(version "$f")"
    (( v > highest )) && highest="$v"
  done < <(git ls-tree -r --name-only "$base" -- "$dir/")
  while read -r f; do
    [[ -n "$f" && "$f" == *.sql ]] || continue
    v="$(version "$f")"
    if (( v <= highest )); then
      echo "error: $f is numbered $v, but $base already has migrations up to $highest; renumber it above $highest" >&2
      bad=1
    fi
  done < <(git diff --name-only --diff-filter=A "$base"...HEAD -- "$dir/")
else
  echo "warning: $base not found; only checked for duplicate versions" >&2
fi

if (( bad )); then exit 1; fi
echo "ok: migration order"
