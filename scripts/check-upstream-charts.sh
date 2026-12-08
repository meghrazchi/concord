#!/usr/bin/env bash
# Checks that every pinned upstream chart in deploy/gitops/apps/values.yaml
# (platform.<name>.repoURL, chart, version) can still be downloaded.
#
# Upstream projects move or retire their chart repositories (Istio's
# storage.googleapis.com repository started answering 403 when it moved to
# blob.istio.io). Pull requests only notice when they happen to touch the
# charts, and then fail for a reason unrelated to the change. The nightly
# workflow runs this check, so a moved source opens an issue first.
# Usage: scripts/check-upstream-charts.sh [values file]
#   HELM  helm command (default: helm)
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
values="${1:-$root/deploy/gitops/apps/values.yaml}"
helm="${HELM:-helm}"

# One "repoURL chart version" line per platform entry.
entries="$(awk '
  /^platform:/ { p = 1; next }
  p && /^[^ #]/ { p = 0 }
  p && /^  [a-z0-9-]+:/ { name = $1; repo = chart = ver = "" }
  p && /^    repoURL:/ { repo = $2 }
  p && /^    chart:/ { chart = $2 }
  p && /^    version:/ { ver = $2 }
  p && repo != "" && chart != "" && ver != "" { print name, repo, chart, ver; repo = chart = ver = "" }
' "$values" | sort -u)"
[[ -n "$entries" ]] || { echo "check-upstream-charts: no platform charts found in $values" >&2; exit 1; }

bad=0
while read -r name repo chart ver; do
  # A dropped connection is retried, so only a source that stays
  # unreachable or a chart it no longer serves is reported.
  if out="$("$root/scripts/retry-network.sh" "$helm" show chart --repo "$repo" "$chart" --version "$ver" 2>&1)"; then
    echo "ok: ${name%:} $chart $ver ($repo)"
  else
    echo "!! ${name%:} $chart $ver cannot be downloaded from $repo: $(tail -1 <<<"$out")" >&2
    echo "   The project may have moved its chart repository: check its release notes and update repoURL." >&2
    bad=1
  fi
done <<<"$entries"
exit "$bad"
