#!/usr/bin/env bash
# Tests scripts/check-migration-order.sh against a throwaway repository (run
# by preflight and CI): a branch whose migrations are numbered above the
# base passes; one that lands below migrations the base gained meanwhile,
# or that reuses a version, fails.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-migration-order.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
g() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=develop "$@"; }
dir=internal/core/store/postgres/migrations
add() { mkdir -p "$dir" && echo "-- $1" > "$dir/$1" && g add "$dir/$1" && g commit -q -m "add $1"; }
cd "$tmp" && g init -q .
add 00001_core.sql && add 00002_more.sql
g switch -q -c feature/a develop && add 00003_a.sql && add 00004_a.sql
bash "$script" develop >/dev/null || { echo "check-migration-order: refused migrations above the base" >&2; exit 1; }
# Another branch lands 00003..00005 on develop first.
g switch -q -c feature/b develop && add 00005_b.sql
g switch -q develop && g merge -q --ff-only feature/b
g switch -q feature/a
if bash "$script" develop 2>/dev/null; then
  echo "check-migration-order: accepted migrations numbered below the base's highest" >&2; exit 1
fi
g switch -q -c feature/c develop && add 00006_c.sql && add 00006_dup.sql
if bash "$script" develop 2>/dev/null; then
  echo "check-migration-order: accepted a duplicate version" >&2; exit 1
fi
if bash "$script" no-such-base 2>/dev/null; then
  echo "check-migration-order: accepted a duplicate version without a base" >&2; exit 1
fi
echo "check-migration-order: ok"
