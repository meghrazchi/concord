#!/usr/bin/env bash
# Fails when the REST contract (internal/httpapi/openapi.json) breaks clients
# of the released one: it compares the working tree's spec with the spec at
# BASE (default origin/main, the last release) using oasdiff, the REST twin
# of `buf breaking`. Without a spec at BASE there is nothing to break yet.
#
# A reviewed change that oasdiff reports but that is safe for clients (such as
# a new response enum value, which docs/API.md tells clients to tolerate) is
# listed in the exceptions file. Every entry is one exact oasdiff change line
# ("METHOD /path <change text>"), with no wildcards, under a "# reason: ..."
# comment that explains why it is safe. An entry without a reason fails the
# check. An entry that no longer matches a reported change (because the
# release that shipped it is now BASE) is printed so it can be removed.
# Usage: scripts/check-openapi-breaking.sh [base-ref] [spec path] [exceptions path]
set -euo pipefail
OASDIFF="${OASDIFF:-go run github.com/oasdiff/oasdiff@v1.42.0}"
base="${1:-origin/main}"
spec="${2:-internal/httpapi/openapi.json}"
exceptions="${3:-internal/httpapi/openapi-breaking-exceptions.txt}"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
if ! git show "$base:$spec" > "$tmp/base.json" 2>/dev/null; then
  echo "openapi-breaking: $base has no $spec; nothing to compare"
  exit 0
fi

# Collect the entries, refusing any that has no reason above it. A blank line
# ends a reason's block, so each group of entries needs its own reason.
: > "$tmp/ignore.txt"
if [[ -f "$exceptions" ]]; then
  if ! awk -v file="$exceptions" '
    /^[[:space:]]*$/ { has_reason = 0; next }
    /^#[[:space:]]*reason:[[:space:]]*[^[:space:]]/ { has_reason = 1; next }
    /^#/ { next }
    !has_reason { printf "openapi-breaking: %s:%d has no \"# reason:\" comment above it\n", file, NR > "/dev/stderr"; failed = 1; next }
    { print }
    END { exit failed }
  ' "$exceptions" > "$tmp/ignore.txt"; then
    exit 1
  fi
fi

# shellcheck disable=SC2086 # OASDIFF is a command with arguments
if ! $OASDIFF breaking --fail-on ERR --err-ignore "$tmp/ignore.txt" "$tmp/base.json" "$spec"; then
  echo "openapi-breaking: $spec breaks the contract released in $base." >&2
  echo "Make the change additive, or version it (docs/API.md versioning and deprecation)." >&2
  echo "If a reviewer agrees it is safe for clients, list it in $exceptions with a reason." >&2
  exit 1
fi

if [[ -s "$tmp/ignore.txt" ]]; then
  # shellcheck disable=SC2086 # OASDIFF is a command with arguments
  $OASDIFF breaking -f singleline "$tmp/base.json" "$spec" > "$tmp/reported.txt" 2>/dev/null || true
  while IFS= read -r entry; do
    if ! grep -qF -- "$entry" "$tmp/reported.txt"; then
      echo "openapi-breaking: stale exception (no longer reported against $base), remove it: $entry"
    fi
  done < "$tmp/ignore.txt"
fi
echo "openapi-breaking: ok against $base"
