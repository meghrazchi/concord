#!/usr/bin/env bash
# Checks that the Kyverno image signature policy trusts exactly what the
# release pipeline signs and what scripts/verify-images.sh verifies:
#   - the OIDC issuer and the signer identity equal verify-images.sh's defaults;
#   - the policy matches every image repository the Concord charts deploy;
#   - it denies (fails closed) and is enabled in staging and prod, not in dev.
# A policy that trusted another identity would reject every release image, and
# one that trusted a wider identity would admit images this repository never
# signed; both are caught here, offline, because the Kyverno CLI cannot verify
# a cosign signature without the registry.
#
# Usage: scripts/check-image-policy-identity.sh [repo root]
set -euo pipefail
root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
policy="$root/deploy/policies/signed-images/verify-image-signatures.yaml"
verify_script="$root/scripts/verify-images.sh"
yq() { if [[ -n "${YQ:-}" ]]; then "$YQ" "$@"; else (cd "$root" && "$root/scripts/hooks/tool.sh" yq "$@"); fi; }

status=0
fail() { echo "check-image-policy-identity: $*" >&2; status=1; }

policy_issuer="$(yq -N '.spec.attestors[0].cosign.keyless.identities[0].issuer' "$policy")"
policy_subject="$(yq -N '.spec.attestors[0].cosign.keyless.identities[0].subjectRegExp' "$policy")"
image_glob="$(yq -N '.spec.matchImageReferences[0].glob' "$policy")"

# ghcr.io/<owner>/<repo>/github.com/<owner>/<repo>/cmd/*  ->  <owner>/<repo>
repository=""
if [[ "$image_glob" =~ ^ghcr\.io/([^/]+/[^/]+)/github\.com/([^/]+/[^/]+)/cmd/\*$ && "${BASH_REMATCH[1]}" == "${BASH_REMATCH[2]}" ]]; then
  repository="${BASH_REMATCH[1]}"
fi
[[ -n "$repository" ]] || fail "matchImageReferences glob '$image_glob' is not ghcr.io/<owner>/<repo>/github.com/<owner>/<repo>/cmd/*"

verify_issuer="$(sed -nE 's#^issuer="\$\{COSIGN_OIDC_ISSUER:-([^}]*)\}"$#\1#p' "$verify_script")"
verify_subject_template="$(sed -nE 's#^identity="\$\{COSIGN_IDENTITY_REGEXP:-(.*)\}"$#\1#p' "$verify_script")"
[[ -n "$verify_issuer" && -n "$verify_subject_template" ]] || fail "cannot read the default issuer and identity from scripts/verify-images.sh"
verify_subject="${verify_subject_template//\$\{repo\}/$repository}"

[[ "$policy_issuer" == "$verify_issuer" ]] || fail "policy issuer '$policy_issuer' differs from verify-images.sh '$verify_issuer'"
[[ "$policy_subject" == "$verify_subject" ]] || fail "policy subject '$policy_subject' differs from verify-images.sh '$verify_subject'"

# The signer is the release workflow, and the policy must name that file.
[[ -f "$root/.github/workflows/release.yml" ]] || fail "policy trusts release.yml but .github/workflows/release.yml does not exist"
[[ "$policy_subject" == *'workflows/release\.yml@'* ]] || fail "policy subject '$policy_subject' does not name the release workflow"

[[ "$(yq -N '.spec.validationActions | join(",")' "$policy")" == "Deny" ]] || fail "policy must have validationActions: [Deny] (fail closed)"

# Every Concord chart deploys an image the policy matches.
glob_prefix="${image_glob%\*}"
for values in "$root"/deploy/charts/concord-*/values.yaml; do
  image_repository="$(yq -N '.image.repository // ""' "$values")"
  [[ -z "$image_repository" ]] && continue
  [[ "$image_repository" == "$glob_prefix"* ]] || fail "$values: image.repository '$image_repository' is outside the policy's '$image_glob'"
done

for environment in staging prod; do
  [[ "$(yq -N '.enabled."concord-image-signatures" // false' "$root/deploy/gitops/envs/$environment/apps.yaml")" == "true" ]] \
    || fail "concord-image-signatures is not enabled in $environment"
done
[[ "$(yq -N '.enabled."concord-image-signatures" // false' "$root/deploy/gitops/envs/dev/apps.yaml")" == "false" ]] \
  || fail "concord-image-signatures must not be enabled in dev (locally built images are unsigned)"
exit "$status"
