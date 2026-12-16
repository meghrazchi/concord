#!/usr/bin/env bash
# Enforces the strict coverage overrides of .testcoverage.yml (per file and
# per package) for the packages a change touches, before pushing. CI checks
# every file against these thresholds after merging the unit and integration
# profiles; without this step a file at 94.9% in a 95% package passed
# preflight and failed only in CI.
#
# It reads a unit profile written exactly like `make test` and CI write it
# (-coverpkg=./... over the whole suite, so helpers covered by other packages'
# tests count as they do in CI). Changed packages are held to their strict
# override, or else to the general package threshold when the package has no
# integration tests of its own (a package with them may reach the threshold
# only with integration coverage, which stays CI's job, as does the total).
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

# The general package threshold, for changed packages without a strict
# override and without integration tests. The path is anchored so that it
# does not also cover the package's subpackages.
general="$(awk '/^threshold:/ { t = 1; next } t && /^  package:/ { print $2; exit }' "$cfg")"
for p in $changed; do
  rel="${p#"$module"/}"
  [[ "$rel" != "$p" && -d "$root/$rel" ]] || continue
  strict=false
  for s in ${selected[@]+"${selected[@]}"}; do
    path="${s% *}"
    if [[ "$rel" == "$path" || "$rel" == "$path"/* ]]; then strict=true; break; fi
  done
  [[ "$strict" == false ]] || continue
  if grep -lqs -- '^//go:build.*integration' "$root/$rel"/*_test.go; then continue; fi
  selected+=("^$rel\$ $general")
done

if ((${#selected[@]} == 0)); then
  echo "coverage-changed: no changed package has a coverage threshold to check here"
  exit 0
fi

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
{
  echo "profile: $profile"
  printf 'threshold:\n  file: 0\n  package: 0\n  total: 0\n'
  echo "override:"
  for s in ${selected[@]+"${selected[@]}"}; do
    printf '  - path: %s\n    threshold: %s\n' "${s% *}" "${s#* }"
  done
  sed -n '/^exclude:/,$p' "$cfg"
} > "$tmp/cfg.yml"
echo ">> coverage-changed: $(printf '%s ' "${selected[@]%% *}")"
(cd "$root" && go tool go-test-coverage --config="$tmp/cfg.yml")
