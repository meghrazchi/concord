#!/usr/bin/env bash
# Builds the dependencies of every chart under deploy/charts that has any
# (the concord-lib library chart, vendored into charts/, which is ignored by
# Git). Tools that read charts from disk without Helm (Trivy) skip a chart
# whose dependencies are missing.
# Usage: scripts/build-chart-deps.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
for c in "$root"/deploy/charts/*/; do
  grep -q '^dependencies:' "$c/Chart.yaml" 2>/dev/null || continue
  helm dependency build "$c" >/dev/null || { echo "build-chart-deps: helm dependency build failed: $c" >&2; exit 1; }
done
