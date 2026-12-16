#!/usr/bin/env bash
# Tests scripts/check-coverage-changed.sh with synthetic profiles: a file of
# a strict-threshold package with no covered statement fails, the same file
# fully covered passes, a package without a strict threshold or integration
# tests is held to the general package threshold, and a change that touches
# no Go package passes.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
script="$root/scripts/check-coverage-changed.sh"
module="$(cd "$root" && go list -m)"
pkg="$(sed -n 's/^  - path: *//p' "$root/.testcoverage.yml" | head -1)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# A real profile of the package's own tests, then every block forced to
# uncovered or to covered.
(cd "$root" && go test -short -count=1 -covermode=atomic -coverprofile="$tmp/real.cov" "./$pkg" >/dev/null)
sed -E '2,$ s/ [0-9]+$/ 0/' "$tmp/real.cov" > "$tmp/uncovered.cov"
sed -E '2,$ s/ [0-9]+$/ 1/' "$tmp/real.cov" > "$tmp/covered.cov"

if COVERAGE_CHANGED_PACKAGES="$module/$pkg" "$script" "$tmp/uncovered.cov" > "$tmp/out" 2>&1; then
  echo "check-coverage-changed: an uncovered file in $pkg passed" >&2; cat "$tmp/out" >&2; exit 1
fi
COVERAGE_CHANGED_PACKAGES="$module/$pkg" "$script" "$tmp/covered.cov" > "$tmp/out" 2>&1 \
  || { echo "check-coverage-changed: a covered file in $pkg failed" >&2; cat "$tmp/out" >&2; exit 1; }
# A package without a strict override or integration tests: the general
# package threshold applies.
general_pkg=internal/billing/memory
if grep -qs -- "path: $general_pkg" "$root/.testcoverage.yml" || grep -lqs -- '^//go:build.*integration' "$root/$general_pkg"/*_test.go; then
  echo "check-coverage-changed: pick a test package without a strict threshold or integration tests" >&2; exit 1
fi
(cd "$root" && go test -short -count=1 -covermode=atomic -coverprofile="$tmp/general.cov" "./$general_pkg" >/dev/null)
sed -E '2,$ s/ [0-9]+$/ 0/' "$tmp/general.cov" > "$tmp/general-uncovered.cov"
if COVERAGE_CHANGED_PACKAGES="$module/$general_pkg" "$script" "$tmp/general-uncovered.cov" > "$tmp/out" 2>&1; then
  echo "check-coverage-changed: an uncovered package below the general threshold passed" >&2; cat "$tmp/out" >&2; exit 1
fi
COVERAGE_CHANGED_PACKAGES="$module/$general_pkg" "$script" "$tmp/general.cov" > "$tmp/out" 2>&1 \
  || { echo "check-coverage-changed: a covered package failed the general threshold" >&2; cat "$tmp/out" >&2; exit 1; }
COVERAGE_CHANGED_PACKAGES="$module/cmd/none" "$script" "$tmp/uncovered.cov" > "$tmp/out" 2>&1 \
  || { echo "check-coverage-changed: a change without Go packages failed" >&2; cat "$tmp/out" >&2; exit 1; }
echo "check-coverage-changed: ok"
