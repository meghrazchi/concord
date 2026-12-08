#!/usr/bin/env bash
# Runs Trivy's configuration scan the way security.yml does (repository root,
# trivy.yaml, accepted findings in .trivyignore.yaml) and fails on any
# finding of medium severity or above, and on any chart or file Trivy could
# not read. Trivy skips a chart it cannot render (a missing dependency, a
# schema that refuses the values) with only a warning, so a skipped chart
# looks clean: every service chart was skipped this way until its library
# dependency was built first. Exclusions belong in trivy.yaml, with a reason.
# Usage: scripts/check-trivy-config.sh [root]
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="${1:-$(git rev-parse --show-toplevel)}"
trivy=("$here/hooks/tool.sh" trivy)
[[ -n "${TRIVY:-}" ]] && trivy=("$TRIVY")   # tests substitute a fake
"$here/build-chart-deps.sh" "$root"
cd "$root"
log="$(mktemp)"; out="$(mktemp)"; trap 'rm -f "$log" "$out"' EXIT
status=0
"${trivy[@]}" config --quiet --severity MEDIUM,HIGH,CRITICAL --exit-code 1 . >"$out" 2>"$log" || status=$?
[[ $status -eq 0 ]] || cat "$out" "$log" >&2
if grep -E 'Skipping chart|Failed to parse|failed to (parse|render)' "$log" >&2; then
  echo "check-trivy-config: Trivy could not scan the files above; fix them or exclude them in trivy.yaml with a reason" >&2
  status=1
fi
[[ $status -eq 0 ]] || echo "check-trivy-config: fix the findings, or accept one in .trivyignore.yaml with a statement" >&2
exit "$status"
