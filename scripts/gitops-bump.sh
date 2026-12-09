#!/usr/bin/env bash
# Rewrite image digests in deploy/gitops/envs/<env> for a released version.
# Usage: scripts/gitops-bump.sh <dev|staging|prod> <vX.Y.Z>
# Reads digests from the release image refs (refs.txt from release.yml, via IMAGE_REFS_FILE)
# or resolves them with `crane digest`.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <dev|staging|prod> <vX.Y.Z>" >&2
  exit 2
fi
env_name="$1"; version="$2"
[[ "$env_name" =~ ^(dev|staging|prod)$ ]] || { echo "gitops-bump: ENV must be dev, staging or prod" >&2; exit 2; }
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "gitops-bump: VERSION must look like v1.2.3" >&2; exit 2; }

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dir="$root/deploy/gitops/envs/$env_name"
if [[ ! -d "$dir" ]]; then
  echo "gitops-bump: not configured: $dir does not exist (deploy/gitops arrives with the infrastructure phase)" >&2
  exit 3
fi

services="${SERVICES:-$("$root/scripts/deployed-services.sh" "$root" | tr '\n' ' ')}"
registry="${REGISTRY:-ghcr.io/${GITHUB_REPOSITORY:-meghrazchi/concord}}"
registry="$(tr '[:upper:]' '[:lower:]' <<<"$registry")"

digest_for() {
  local svc="$1" ref
  if [[ -n "${IMAGE_REFS_FILE:-}" ]]; then
    ref="$(grep -E "/(cmd/)?${svc}(-[0-9a-f]{32})?[:@]" "$IMAGE_REFS_FILE" | head -n1 || true)"
    [[ "$ref" == *@sha256:* ]] && { echo "${ref##*@}"; return; }
  fi
  command -v crane >/dev/null 2>&1 || { echo "gitops-bump: need IMAGE_REFS_FILE or crane to resolve digests" >&2; return 1; }
  crane digest "${registry}/github.com/${GITHUB_REPOSITORY:-meghrazchi/concord}/cmd/${svc}:${version}"
}

for svc in $services; do
  [[ "$svc" =~ ^[a-z0-9-]+$ ]] || { echo "gitops-bump: invalid service '$svc'" >&2; exit 2; }
  file="$dir/concord-${svc}.values.yaml"
  [[ -f "$file" ]] || { echo "gitops-bump: missing $file" >&2; exit 1; }
  digest="$(digest_for "$svc")"
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "gitops-bump: bad digest for $svc" >&2; exit 1; }
  tmp="$(mktemp)"
  # Rewrite digest and tag only inside the top-level "image:" block (a line
  # starting in column 0 ends the block), so unrelated keys are untouched.
  awk -v digest="$digest" -v tag="$version" '
    /^[^[:space:]#]/ { in_image = ($0 ~ /^image:/) }
    in_image && /^[[:space:]]+digest:/ { sub(/digest:.*/, "digest: " digest) }
    in_image && /^[[:space:]]+tag:/ { sub(/tag:.*/, "tag: " tag) }
    { print }' "$file" >"$tmp"
  cat "$tmp" >"$file"
  rm -f "$tmp"
  echo "bumped $svc -> $version ($digest)"
done
