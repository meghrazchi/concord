#!/usr/bin/env bash
# Tests scripts/check-image-policy-identity.sh: the real layout passes; another
# issuer, another workflow, another repository, a chart image outside the
# policy, an audit-only policy, and the policy missing in prod or present in
# dev each fail.
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
work="$tmp/w"
# The fixture tree is not a git checkout, so run the pinned yq from the real one.
printf '#!/usr/bin/env bash\ncd "%s" && exec scripts/hooks/tool.sh yq "$@"\n' "$repo" >"$tmp/yq"
chmod +x "$tmp/yq"
export YQ="$tmp/yq"

setup() {
  rm -rf "$work"; mkdir -p "$work/scripts" "$work/deploy/policies" "$work/deploy/gitops/envs" "$work/deploy/charts" "$work/.github"
  cp "$repo/scripts/check-image-policy-identity.sh" "$repo/scripts/verify-images.sh" "$work/scripts/"
  ln -s "$repo/scripts/hooks" "$work/scripts/hooks"
  cp -R "$repo/deploy/policies/signed-images" "$work/deploy/policies/"
  for environment in dev staging prod; do
    mkdir -p "$work/deploy/gitops/envs/$environment"
    cp "$repo/deploy/gitops/envs/$environment/apps.yaml" "$work/deploy/gitops/envs/$environment/"
  done
  mkdir -p "$work/deploy/charts/concord-core" "$work/.github/workflows"
  cp "$repo/deploy/charts/concord-core/values.yaml" "$work/deploy/charts/concord-core/"
  touch "$work/.github/workflows/release.yml"
}
run() { "$work/scripts/check-image-policy-identity.sh" "$work" >/dev/null 2>"$tmp/err"; }
pass() { run || { echo "check-image-policy-identity: rejected $1:" >&2; cat "$tmp/err" >&2; exit 1; }; }
fail() {
  local want="$1" what="$2"
  if run; then echo "check-image-policy-identity: accepted $what" >&2; exit 1; fi
  grep -qF -- "$want" "$tmp/err" || { echo "check-image-policy-identity: $what: expected '$want' in:" >&2; cat "$tmp/err" >&2; exit 1; }
}
edit_policy() { sed -i.bak "$1" "$work/deploy/policies/signed-images/verify-image-signatures.yaml" && rm -f "$work/deploy/policies/signed-images/verify-image-signatures.yaml.bak"; }

setup; pass "the repository layout"
setup; edit_policy 's#token.actions.githubusercontent.com#accounts.example.com#'
fail "policy issuer" "another OIDC issuer"
setup; edit_policy 's#release\\.yml#other\\.yml#'
fail "policy subject" "another workflow"
setup; edit_policy 's#github.com/meghrazchi/concord/\\.github#github.com/someone/concord/\\.github#'
fail "policy subject" "another repository"
setup; edit_policy 's#subjectRegExp: .*#subjectRegExp: ".*"#'
fail "policy subject" "a wildcard identity"
setup; edit_policy 's#\[Deny\]#[Audit]#'
fail "fail closed" "an audit-only policy"
setup; sed -i.bak "s#repository: ghcr.io/meghrazchi#repository: ghcr.io/someone#" "$work/deploy/charts/concord-core/values.yaml"
fail "outside the policy" "a chart image outside the glob"
setup; sed -i.bak '/concord-image-signatures/d' "$work/deploy/gitops/envs/prod/apps.yaml"
fail "not enabled in prod" "the policy missing in prod"
setup; sed -i.bak 's/^  concord-policies: true$/  concord-policies: true\n  concord-image-signatures: true/' "$work/deploy/gitops/envs/dev/apps.yaml"
fail "must not be enabled in dev" "the policy enabled in dev"

echo "check-image-policy-identity: ok"
