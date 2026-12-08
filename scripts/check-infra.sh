#!/usr/bin/env bash
# Offline checks of deploy/infra, the same in preflight and infra.yml: format,
# validate every root without a backend (lock files must already list every
# provider and platform), the module tests (tofu test with mocked providers:
# one PTR per egress hostname, SMTP only from mail nodes), tflint and a trivy
# misconfiguration scan. Needs no credentials; tools are the pinned versions
# of scripts/hooks/tool.sh.
# Usage: scripts/check-infra.sh
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tool="$root/scripts/hooks/tool.sh"
infra="$root/deploy/infra"
export TF_PLUGIN_CACHE_DIR="${TF_PLUGIN_CACHE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/concord-tools/tofu-plugins}"
export TF_IN_AUTOMATION=1 TF_INPUT=0
mkdir -p "$TF_PLUGIN_CACHE_DIR"

failed=()
step() {
  local name="$1"; shift
  echo ">> check-infra: $name"
  if ! "$@"; then failed+=("$name"); echo "!! check-infra: $name FAILED" >&2; fi
}
tofu() { "$tool" tofu "$@"; }

step "tofu fmt" tofu fmt -check -recursive -diff "$infra"
for dir in "$infra"/envs/*/ "$infra"/bootstrap/; do
  rel="${dir#"$root"/}"
  # -lockfile=readonly: a provider change must come with its regenerated
  # lock file (tofu providers lock for linux and darwin, amd64 and arm64).
  step "tofu validate $rel" sh -c '"$1" tofu -chdir="$2" init -backend=false -lockfile=readonly -no-color >/dev/null && "$1" tofu -chdir="$2" validate -no-color' _ "$tool" "$dir"
done
for tests in "$infra"/modules/*/tests/; do
  dir="${tests%tests/}"
  rel="${dir#"$root"/}"
  step "tofu test $rel" sh -c '"$1" tofu -chdir="$2" init -backend=false -no-color >/dev/null && "$1" tofu -chdir="$2" test -no-color' _ "$tool" "$dir"
done
step "tflint" "$tool" tflint --chdir="$infra" --recursive --config="$infra/.tflint.hcl"
step "trivy config" "$tool" trivy config --quiet --exit-code 1 --severity HIGH,CRITICAL "$infra"

if ((${#failed[@]})); then
  printf '!! check-infra failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
echo ">> check-infra: all checks passed"
