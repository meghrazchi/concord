#!/usr/bin/env bash
# Tests scripts/check-sso-access.sh: the committed Grafana values pass; a
# fallback role, a missing allowed_groups and a missing strict flag fail.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
check="$root/scripts/check-sso-access.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
real="$root/deploy/gitops/platform/grafana.values.yaml"
fail() { echo "test-check-sso-access: $1" >&2; exit 1; }

"$check" "$real" >/dev/null || fail "rejected the committed values"

sed -E "s/ \|\| ''$/ || 'Viewer'/" "$real" >"$tmp/fallback.yaml"
grep -q "|| 'Viewer'$" "$tmp/fallback.yaml" || fail "test setup: fallback not inserted"
out="$("$check" "$tmp/fallback.yaml" 2>&1)" && fail "accepted a fallback role"
grep -q "\"'Viewer'\" grants a role without a group test" <<<"$out" || fail "wrong message: $out"

grep -v '^    allowed_groups:' "$real" >"$tmp/nogroups.yaml"
out="$("$check" "$tmp/nogroups.yaml" 2>&1)" && fail "accepted missing allowed_groups"
grep -q 'no allowed_groups' <<<"$out" || fail "wrong message: $out"

sed 's/^    role_attribute_strict: true/    role_attribute_strict: false/' "$real" >"$tmp/loose.yaml"
out="$("$check" "$tmp/loose.yaml" 2>&1)" && fail "accepted role_attribute_strict: false"
grep -q 'role_attribute_strict' <<<"$out" || fail "wrong message: $out"
echo "test-check-sso-access: ok"
