#!/usr/bin/env bash
# A workflow that runs on a schedule only fails after its change is merged,
# when nothing can be fixed before it runs again. Every scheduled workflow
# must therefore also run on the pull requests that change it (a paths filter
# is fine), and its failure alerts must fire only for the schedule, never for a
# pull request. An alert is a job whose if: runs it on failure() (an issue, a
# page); a step that uploads logs or crash inputs on failure is not one.
# Usage: scripts/check-scheduled-workflows.sh [workflow dir]
set -euo pipefail
dir="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.github/workflows}"
bad=0
for f in "$dir"/*.yml "$dir"/*.yaml; do
  [[ -f "$f" ]] || continue
  # The trigger block: from "on:" to the next top-level key.
  triggers="$(awk '/^on:/{on=1; next} on && /^[^ #]/{exit} on' "$f")"
  grep -qE '^  schedule:' <<<"$triggers" || continue
  if ! grep -qE '^  pull_request:' <<<"$triggers"; then
    echo "$f: runs on a schedule but not on pull_request; add a pull_request trigger (with paths) so its jobs run before merge" >&2
    bad=1
  fi
  while IFS= read -r line; do
    echo "$f:${line%%:*}: a failure alert in a scheduled workflow must also require github.event_name == 'schedule'" >&2
    bad=1
  done < <(grep -nE '^    if:.*failure\(\)' "$f" | grep -v "event_name" || true)
done
exit "$bad"
