#!/usr/bin/env bash
# Fails when a script runs `find "$dir"` with a `-path '*/x/*'` exclusion.
# The pattern is matched against the whole path, the root included, so a
# root that itself contains the excluded name matches every file: run from
# an agent worktree (.claude/worktrees/...), check-dead-server-tests.sh
# skipped every test, passed preflight, and failed only in CI.
# Search from inside the root instead: `cd "$root"` and `find . ...`.
# Comment lines and this check's own test fixtures are skipped.
# Usage: scripts/check-find-exclusions.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
cd "$root"
status=0
while IFS= read -r -d '' f; do
  awk -v file="$f" '
    /^[[:space:]]*#/ { next }
    /(^|[^[:alnum:]_])find[[:space:]]+"?\$/ && /-path[[:space:]]+["'"'"']\*\// {
      printf "%s:%d: find from a variable root with a */... path exclusion: the root itself can match; cd into the root and find . instead\n", file, FNR
      bad = 1
    }
    END { exit bad }' "$f" || status=1
done < <(find . -name '*.sh' -not -path './.claude/*' -not -path './node_modules/*' -not -path './web/node_modules/*' -not -path './web-staff/node_modules/*' -not -name 'test-check-find-exclusions.sh' -print0)
exit "$status"
