#!/usr/bin/env bash
# Enforces the strict coverage overrides of .testcoverage.yml (per file and
# per package) for the packages a change touches, before pushing. CI checks
# every file against these thresholds after merging the unit and integration
# profiles; without this step a file at 94.9% in a 95% package passed
# preflight and failed only in CI.
#
# It reads a unit profile written exactly like `make test` and CI write it
# (-coverpkg=./... over the whole suite, so helpers covered by other packages'
# tests count as they do in CI). Only overrides of changed packages apply:
# the general package and total thresholds, and packages that reach their
# threshold only with integration coverage, stay CI's job.
# Usage: scripts/check-coverage-changed.sh <unit profile> [base-ref]
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
profile="${1:?usage: $0 <unit profile> [base-ref]}"
base="${2:-origin/develop}"
cfg="$root/.testcoverage.yml"
module="$(cd "$root" && go list -m)"

# COVERAGE_CHANGED_PACKAGES replaces the git selection (for this script's test).
changed=" ${COVERAGE_CHANGED_PACKAGES:-$("$root/scripts/changed-go-packages.sh" "$base")} "
selected=()
while IFS=' ' read -r path threshold; do
  [[ -n "$path" ]] || continue
  for p in $changed; do
    rel="${p#"$module"/}"
    if [[ "$rel" == "$path" || "$rel" == "$path"/* ]]; then selected+=("$path $threshold"); break; fi
  done
done < <(awk '/^  - path:/ { p = $3 } /^    threshold:/ && p { print p, $2; p = "" }' "$cfg")

if ((${#selected[@]} == 0)); then
  echo "coverage-changed: no changed package has a strict coverage threshold"
  exit 0
fi

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
{
  echo "profile: $profile"
  printf 'threshold:\n  file: 0\n  package: 0\n  total: 0\n'
  echo "override:"
  for s in "${selected[@]}"; do
    printf '  - path: %s\n    threshold: %s\n' "${s% *}" "${s#* }"
  done
  sed -n '/^exclude:/,$p' "$cfg"
} > "$tmp/cfg.yml"
echo ">> coverage-changed: $(printf '%s ' "${selected[@]%% *}")"
(cd "$root" && go tool go-test-coverage --config="$tmp/cfg.yml")
