#!/usr/bin/env bash
# Lints and renders every chart in deploy/charts: once with its defaults
# and once per values file in its ci/ directory, so templates behind a
# toggle that is off by default (the concord-api edge role) are executed
# too. `helm lint` reports a template's `fail` only as INFO, so each case is
# also rendered with `helm template`, which fails on it. One script for
# preflight and `make helm-check`.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
status=0
for c in deploy/charts/*/; do
  helm lint --strict "$c" >/dev/null || { echo "helm lint failed: $c" >&2; status=1; }
  helm template lint "$c" >/dev/null || { echo "helm template failed: $c" >&2; status=1; }
  for v in "$c"ci/*.yaml; do
    [[ -e "$v" ]] || continue
    helm lint --strict "$c" -f "$v" >/dev/null || { echo "helm lint failed: $c with $v" >&2; status=1; }
    helm template lint "$c" -f "$v" >/dev/null || { echo "helm template failed: $c with $v" >&2; status=1; }
  done
done
exit "$status"
