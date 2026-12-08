#!/usr/bin/env bash
# Runs govulncheck (pinned) on every Go module in the repository, not only
# the root one: a nested module (a tools module) has its own dependencies.
# Usage: scripts/check-vulns.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
version="${GOVULNCHECK_VERSION:-v1.10.0}"
cd "$root"
bad=0
while IFS= read -r mod; do
  dir="$(dirname "$mod")"
  echo ">> govulncheck $dir"
  (cd "$dir" && go run "golang.org/x/vuln/cmd/govulncheck@$version" ./...) || bad=1
done < <(git ls-files | grep -E '(^|/)go\.mod$')
exit "$bad"
