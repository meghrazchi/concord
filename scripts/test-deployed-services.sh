#!/usr/bin/env bash
# Tests scripts/deployed-services.sh on a throwaway tree, and that the
# scripts that act on every service default to it.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
mkdir -p "$t/cmd/core" "$t/cmd/inbox" "$t/cmd/concordctl" \
  "$t/deploy/charts/concord-core" "$t/deploy/charts/concord-inbox" \
  "$t/deploy/charts/concord-lib" "$t/deploy/charts/concord-platform" "$t/deploy/charts/clamav"
got="$("$here/deployed-services.sh" "$t" | tr '\n' ' ')"
[[ "$got" == "core inbox " ]] || { echo "FAIL: listed '$got', want 'core inbox '" >&2; exit 1; }
rm -rf "$t/cmd"
if "$here/deployed-services.sh" "$t" >/dev/null 2>&1; then echo "FAIL: an empty list must fail" >&2; exit 1; fi
for s in gitops-bump.sh verify-images.sh; do
  grep -q 'deployed-services.sh' "$here/$s" || { echo "FAIL: $s does not default to deployed-services.sh" >&2; exit 1; }
  if grep -qE 'SERVICES:-[a-z]' "$here/$s"; then echo "FAIL: $s keeps a hand-written service list" >&2; exit 1; fi
done
echo "ok: deployed-services"
