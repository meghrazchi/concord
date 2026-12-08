#!/usr/bin/env bash
# Verify cosign signatures, SBOM and SLSA provenance of the release images.
# Usage: scripts/verify-images.sh <version>        e.g. v0.1.0
# Env:   REGISTRY        image repository prefix (default ghcr.io/<owner>/<repo> from git remote)
#        SERVICES        space separated list (default: scripts/deployed-services.sh)
#        COSIGN_IDENTITY_REGEXP  signer identity (default: release workflow of this repo)
#        COSIGN_OIDC_ISSUER      default https://token.actions.githubusercontent.com
set -euo pipefail

if [[ $# -ne 1 || ! "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "usage: $0 vX.Y.Z" >&2
  exit 2
fi
version="$1"

repo="${GITHUB_REPOSITORY:-}"
if [[ -z "$repo" ]]; then
  url="$(git config --get remote.origin.url 2>/dev/null || true)"
  repo="$(sed -E 's#^(git@github.com:|https://github.com/)##; s#\.git$##' <<<"$url")"
fi
[[ "$repo" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || { echo "verify-images: cannot determine repository; set GITHUB_REPOSITORY=owner/name" >&2; exit 2; }
repo="$(tr '[:upper:]' '[:lower:]' <<<"$repo")"

registry="${REGISTRY:-ghcr.io/$repo}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
services="${SERVICES:-$("$root/scripts/deployed-services.sh" "$root" | tr '\n' ' ')}"
identity="${COSIGN_IDENTITY_REGEXP:-^https://github.com/${repo}/\.github/workflows/release\.yml@.*$}"
issuer="${COSIGN_OIDC_ISSUER:-https://token.actions.githubusercontent.com}"

command -v cosign >/dev/null 2>&1 || { echo "verify-images: cosign is required" >&2; exit 1; }

# ko names images <repo>/<import path>, e.g. ghcr.io/o/r/github.com/o/r/cmd/core.
fail=0
for svc in $services; do
  [[ "$svc" =~ ^[a-z0-9-]+$ ]] || { echo "verify-images: invalid service '$svc'" >&2; exit 2; }
  ref="${registry}/github.com/${repo}/cmd/${svc}:${version}"
  echo ">> $ref"
  if ! cosign verify --certificate-identity-regexp "$identity" --certificate-oidc-issuer "$issuer" "$ref" >/dev/null; then
    echo "FAIL signature: $svc" >&2; fail=1; continue
  fi
  if ! cosign verify-attestation --type spdxjson --certificate-identity-regexp "$identity" --certificate-oidc-issuer "$issuer" "$ref" >/dev/null; then
    echo "FAIL sbom attestation: $svc" >&2; fail=1; continue
  fi
  if command -v gh >/dev/null 2>&1; then
    if ! gh attestation verify "oci://${ref}" --repo "$repo" >/dev/null; then
      echo "FAIL provenance: $svc" >&2; fail=1; continue
    fi
  else
    echo "warn: gh not installed, skipping SLSA provenance check for $svc" >&2
  fi
  echo "ok: $svc"
done
exit "$fail"
