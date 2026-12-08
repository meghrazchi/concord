#!/usr/bin/env bash
# Checks that every upstream chart of the app of apps is pinned to one exact
# version (Dependabot does not update versions held in Application values, so
# a range or a "latest" would float), names its repository and chart, and
# gets its base values from an existing deploy/gitops/platform/<name>.values.yaml.
#
# Usage: scripts/check-chart-pins.sh [apps values file] [platform values dir]
#   defaults: deploy/gitops/apps/values.yaml, deploy/gitops/platform
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
values="${1:-$repo/deploy/gitops/apps/values.yaml}"
platform="${2:-$repo/deploy/gitops/platform}"
values="$(cd "$(dirname "$values")" && pwd)/$(basename "$values")"
platform="$(cd "$platform" && pwd)"
yq() { if [[ -n "${YQ:-}" ]]; then "$YQ" "$@"; else (cd "$repo" && "$repo/scripts/hooks/tool.sh" yq "$@"); fi; }

status=0
fail() { echo "check-chart-pins: $values: $*" >&2; status=1; }
# "|"-separated: read collapses empty tab-separated fields.
while IFS='|' read -r name version repoURL chart; do
  [[ -n "$name" ]] || continue
  [[ "$version" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "platform.$name.version '$version' is not one exact version"
  [[ "$repoURL" =~ ^(https|oci):// ]] || fail "platform.$name.repoURL '$repoURL' is not an https:// or oci:// repository"
  [[ -n "$chart" ]] || fail "platform.$name.chart is empty"
  [[ -e "$platform/$name.values.yaml" ]] || fail "platform.$name has no values file $platform/$name.values.yaml"
done < <(yq -N '.platform | to_entries | .[] | [.key, (.value.version // ""), (.value.repoURL // ""), (.value.chart // "")] | join("|")' "$values")
exit "$status"
