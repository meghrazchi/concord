#!/usr/bin/env bash
# A job without timeout-minutes runs for GitHub's default of six hours when
# something hangs (a test waiting on a handler that never answers, a stuck
# network call), holding a runner and hiding the failure behind "pending".
# Every job that runs steps must set timeout-minutes, at most MAX_MINUTES
# (default 120). Jobs that call a reusable workflow (uses:) are exempt; the
# called workflow's own jobs are checked.
# Usage: scripts/check-workflow-timeouts.sh [workflow dir]
set -euo pipefail
dir="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.github/workflows}"
max="${MAX_MINUTES:-120}"
bad=0
for f in "$dir"/*.yml "$dir"/*.yaml; do
  [[ -f "$f" ]] || continue
  while IFS= read -r line; do
    echo "$f: $line" >&2
    bad=1
  done < <(awk -v max="$max" '
    function flush() {
      if (job == "" || reusable) return
      if (timeout == "") print "job " job " has no timeout-minutes"
      else if (timeout !~ /^[0-9]+$/ || timeout + 0 < 1 || timeout + 0 > max)
        print "job " job " has timeout-minutes " timeout " (want 1-" max ")"
    }
    /^jobs:/ { in_jobs = 1; next }
    in_jobs && /^[^ #]/ { flush(); job = ""; in_jobs = 0 }
    in_jobs && /^  [A-Za-z0-9_-]+:[ \t]*$/ {
      flush(); job = $1; sub(/:$/, "", job); timeout = ""; reusable = 0; next
    }
    in_jobs && job != "" && /^    uses:/ { reusable = 1 }
    in_jobs && job != "" && /^    timeout-minutes:/ {
      timeout = $0; sub(/^    timeout-minutes:[ \t]*/, "", timeout); sub(/[ \t]*#.*$/, "", timeout)
    }
    END { if (in_jobs) flush() }
  ' "$f")
done
exit "$bad"
