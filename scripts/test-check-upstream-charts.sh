#!/usr/bin/env bash
# Tests scripts/check-upstream-charts.sh with a fake helm: every platform
# chart is asked for with its repo, chart and version; a chart that cannot
# be downloaded fails the check and is named.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/values.yaml" <<'V'
repoURL: https://example.org/concord.git
platform:
  good:
    wave: -10
    repoURL: https://charts.example.org
    chart: good
    version: 1.2.3
  moved:
    namespace: x
    repoURL: https://old.example.org/charts
    chart: moved
    version: 4.5.6
apps:
  concord-api:
    repoURL: https://not-a-platform.example.org
    chart: no
    version: 0.0.0
V
cat >"$tmp/helm" <<H
#!/bin/sh
echo "\$*" >> "$tmp/calls"
case "\$*" in *old.example.org*) echo "Error: 403 Forbidden" >&2; exit 1 ;; esac
H
chmod +x "$tmp/helm"

rc=0
out="$(HELM="$tmp/helm" "$root/scripts/check-upstream-charts.sh" "$tmp/values.yaml" 2>&1)" || rc=$?
fail() { echo "test-check-upstream-charts: $1" >&2; echo "$out" >&2; exit 1; }
((rc != 0)) || fail "accepted a chart that cannot be downloaded"
grep -q 'moved moved 4.5.6 cannot be downloaded from https://old.example.org/charts: Error: 403 Forbidden' <<<"$out" || fail "did not name the moved chart"
grep -q 'ok: good good 1.2.3' <<<"$out" || fail "did not check the good chart"
grep -qx 'show chart --repo https://charts.example.org good --version 1.2.3' "$tmp/calls" || fail "wrong helm call: $(cat "$tmp/calls")"
grep -q not-a-platform "$tmp/calls" && fail "checked an entry outside platform"

sed -i.bak '/moved:/,/version: 4.5.6/d' "$tmp/values.yaml"
HELM="$tmp/helm" "$root/scripts/check-upstream-charts.sh" "$tmp/values.yaml" >/dev/null || fail "rejected downloadable charts"
echo "test-check-upstream-charts: ok"
