#!/usr/bin/env bash
# Tests scripts/check-chart-pins.sh: exact versions pass; a range, a
# "latest", a missing version, a plain-http repository and a chart without
# its deploy/gitops/platform values file fail.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-chart-pins.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

setup() {
  rm -rf "$tmp/w"; mkdir -p "$tmp/w/platform"
  cat >"$tmp/w/values.yaml" <<'Y'
platform:
  loki:
    repoURL: https://charts.example/community
    chart: loki
    version: 21.6.6
  cert-manager:
    repoURL: oci://registry.example/charts
    chart: cert-manager
    version: v1.21.3
Y
  touch "$tmp/w/platform/loki.values.yaml" "$tmp/w/platform/cert-manager.values.yaml"
}
run() { "$script" "$tmp/w/values.yaml" "$tmp/w/platform" >/dev/null 2>"$tmp/err"; }
pass() { run || { echo "check-chart-pins: rejected $1:" >&2; cat "$tmp/err" >&2; exit 1; }; }
fail() {
  local want="$1" what="$2"
  if run; then echo "check-chart-pins: accepted $what" >&2; exit 1; fi
  grep -qF -- "$want" "$tmp/err" || { echo "check-chart-pins: $what: expected '$want' in:" >&2; cat "$tmp/err" >&2; exit 1; }
}
edit() { sed -i.bak "$1" "$tmp/w/values.yaml" && rm -f "$tmp/w/values.yaml.bak"; }

setup; pass "exact versions"
setup; edit 's/version: 21.6.6/version: 21.6.x/'
fail "platform.loki.version '21.6.x' is not one exact version" "a version range"
setup; edit 's/version: 21.6.6/version: ">=21.0.0"/'
fail "is not one exact version" "a constraint"
setup; edit 's/version: 21.6.6/version: latest/'
fail "platform.loki.version 'latest'" "latest"
setup; edit '/version: 21.6.6/d'
fail "platform.loki.version '' is not one exact version" "no version"
setup; edit 's|https://charts.example|http://charts.example|'
fail "is not an https:// or oci:// repository" "a plain-http repository"
setup; rm "$tmp/w/platform/loki.values.yaml"
fail "platform.loki has no values file" "a chart without its values file"

echo "check-chart-pins: ok"
