#!/usr/bin/env bash
# Checks that single sign-on to the operator UIs refuses everyone outside
# the listed groups. An identity provider authenticates every account in
# the organization; a role rule with a fallback role ("... || 'Viewer'")
# admits them all, and role_attribute_strict cannot refuse anyone when the
# rule always yields a role.
#
# For Grafana (generic OAuth): allowed_groups is set, role_attribute_strict
# is true, and every alternative of role_attribute_path is guarded by a
# group test (the last one is '' or a guarded role).
# Usage: scripts/check-sso-access.sh [grafana values file]
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
f="${1:-$root/deploy/gitops/platform/grafana.values.yaml}"
bad=0
section="$(awk '/^  auth\.generic_oauth:/ {s = 1; next} s && /^  [^ ]/ {exit} s' "$f")"
if ! grep -qE '^    enabled: true' <<<"$section"; then
  echo "check-sso-access: $f: generic OAuth is not enabled; nothing to check"; exit 0
fi
grep -qE '^    allowed_groups: *[^ ]' <<<"$section" \
  || { echo "!! $f: auth.generic_oauth has no allowed_groups: every account the identity provider signs in is admitted" >&2; bad=1; }
grep -qE '^    role_attribute_strict: true' <<<"$section" \
  || { echo "!! $f: auth.generic_oauth needs role_attribute_strict: true, so a user without a role is refused" >&2; bad=1; }
path="$(sed -nE 's/^    role_attribute_path: *//p' <<<"$section")"
if [[ -n "$path" ]]; then
  # Split on ||; every alternative must test a group, except a final ''.
  while IFS= read -r alt; do
    alt="$(sed -E 's/^ +| +$//g' <<<"$alt")"
    [[ "$alt" == "''" ]] && continue
    grep -q 'contains(groups' <<<"$alt" \
      || { echo "!! $f: role_attribute_path alternative \"$alt\" grants a role without a group test" >&2; bad=1; }
  done <<<"${path//||/$'\n'}"
fi
exit "$bad"
