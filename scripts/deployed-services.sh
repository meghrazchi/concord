#!/usr/bin/env bash
# Prints, one per line, every service the cluster deploys from this
# repository's images: a binary cmd/<name> with a chart
# deploy/charts/concord-<name>. scripts/gitops-bump.sh and
# scripts/verify-images.sh default to this list, so a new service chart is
# bumped and verified without editing a hand-kept list.
# Usage: scripts/deployed-services.sh [repository root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
found=0
for chart in "$root"/deploy/charts/concord-*/; do
  name="$(basename "$chart")"; name="${name#concord-}"
  if [[ -d "$root/cmd/$name" ]]; then echo "$name"; found=1; fi
done
[[ "$found" == 1 ]] || { echo "deployed-services: no deploy/charts/concord-<name> with a cmd/<name> under $root" >&2; exit 1; }
