#!/usr/bin/env bash
# Fails when the REST contract (internal/httpapi/openapi.json) breaks clients
# of the released one: it compares the working tree's spec with the spec at
# BASE (default origin/main, the last release) using oasdiff, the REST twin
# of `buf breaking`. Without a spec at BASE there is nothing to break yet.
# Usage: scripts/check-openapi-breaking.sh [base-ref] [spec path]
set -euo pipefail
OASDIFF="${OASDIFF:-go run github.com/oasdiff/oasdiff@v1.42.0}"
base="${1:-origin/main}"
spec="${2:-internal/httpapi/openapi.json}"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
if ! git show "$base:$spec" > "$tmp/base.json" 2>/dev/null; then
  echo "openapi-breaking: $base has no $spec; nothing to compare"
  exit 0
fi
# shellcheck disable=SC2086 # OASDIFF is a command with arguments
if ! $OASDIFF breaking --fail-on ERR "$tmp/base.json" "$spec"; then
  echo "openapi-breaking: $spec breaks the contract released in $base." >&2
  echo "Make the change additive, or version it (docs/API.md versioning and deprecation)." >&2
  exit 1
fi
echo "openapi-breaking: ok against $base"
