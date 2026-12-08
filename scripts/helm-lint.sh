#!/usr/bin/env bash
# Lints, renders and validates every chart the way Argo CD deploys it.
#
#  1. Every chart in deploy/charts: `helm lint --strict` and `helm template`
#     with its defaults and once per values file in its ci/ directory, so
#     templates behind a toggle that is off by default run too. `helm lint`
#     reports a template's `fail` only as INFO; `helm template` fails on it.
#  2. Every environment in deploy/gitops/envs: render the app-of-apps chart
#     with that environment's apps.yaml, then render every Application that
#     points at a chart in this repository with exactly its valueFiles and
#     valuesObject, into the namespace Argo CD would use.
#  3. Every rendered manifest goes through kubeconform (strict, Kubernetes
#     schemas plus a CRD catalog pinned by commit; a kind without a schema
#     fails), and every pod template rendered for an environment goes
#     through the admission policies in deploy/policies with the kyverno CLI.
#  4. Settings that must agree across charts are compared per environment
#     (CONCORD_ENV, OAuth resource and issuer, unsubscribe base URL), the
#     egress inventory must equal deploy/infra/envs/<env>/egress-inventory.json
#     when that exists, and every values file an Application requires must
#     exist.
#
# One script for preflight, `make helm-check` and CI. Tools: helm, plus
# kubeconform, yq and kyverno at the versions scripts/hooks/tool.sh pins.
set -euo pipefail
root="$(git rev-parse --show-toplevel)"
cd "$root"
tool="$root/scripts/hooks/tool.sh"
k8s_version=1.34.0
crd_catalog='https://raw.githubusercontent.com/datreeio/CRDs-catalog/b47880ea17febcd167ee477066b2dee882a5c37a/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT; [[ -n "${HELM_LINT_KEEP:-}" ]] && trap - EXIT && echo "work: $work" >&2
mkdir -p "$work/schemas"
status=0
fail() { echo "helm-lint: $*" >&2; status=1; }

yq() { "$tool" yq "$@"; }
conform() { # conform <label> <file>
  "$tool" kubeconform -strict -kubernetes-version "$k8s_version" \
    -schema-location default -schema-location "$crd_catalog" \
    -cache "$work/schemas" "$2" >"$work/kc.out" 2>&1 ||
    { fail "kubeconform failed: $1"; cat "$work/kc.out" >&2; }
}

# --- 1. every chart with its defaults and ci/ values ------------------------
for c in deploy/charts/*/; do
  c="${c%/}"
  if [[ "$(yq '.type // "application"' "$c/Chart.yaml")" == library ]]; then
    helm lint --strict "$c" >/dev/null || fail "helm lint failed: $c"
    continue
  fi
  # Local file:// dependencies are rebuilt every run so a stale archive of
  # the library chart can never be what gets linted.
  if [[ "$(yq '.dependencies | length' "$c/Chart.yaml")" != 0 ]]; then
    helm dependency build "$c" >/dev/null || { fail "helm dependency build failed: $c"; continue; }
  fi
  for v in "" "$c"/ci/*.yaml; do
    [[ -z "$v" || -e "$v" ]] || continue
    args=("$c"); label="$c"
    if [[ -n "$v" ]]; then args+=(-f "$v"); label="$c with $v"; fi
    helm lint --strict "${args[@]}" >/dev/null || fail "helm lint failed: $label"
    if helm template lint "${args[@]}" --namespace concord >"$work/out.yaml"; then
      conform "$label" "$work/out.yaml"
    else
      fail "helm template failed: $label"
    fi
  done
done

# --- 2-4. every environment as Argo CD renders it ---------------------------
policies=(deploy/policies/*.yaml)
for envdir in deploy/gitops/envs/*/; do
  envdir="${envdir%/}"
  env="$(basename "$envdir")"
  apps="$work/$env-apps.yaml"
  helm lint --strict deploy/gitops/apps -f "$envdir/apps.yaml" >/dev/null || fail "helm lint failed: deploy/gitops/apps for $env"
  if ! helm template concord-root deploy/gitops/apps -f "$envdir/apps.yaml" >"$apps"; then
    fail "helm template failed: deploy/gitops/apps for $env"; continue
  fi
  conform "deploy/gitops/apps for $env" "$apps"

  # Upstream platform charts read their base values from this repository
  # (the per-environment file next to it is optional).
  # shellcheck disable=SC2016 # $values is Argo CD's placeholder, not a shell variable
  while IFS= read -r ref; do
    [[ -n "$ref" && "$ref" != deploy/gitops/envs/* ]] || continue
    [[ -e "$ref" ]] || fail "$env: platform values file $ref does not exist"
  done < <(yq -N 'select(.kind == "Application") | .spec.sources[]?.helm.valueFiles[]? | sub("^\$values/"; "")' "$apps")

  # The egress inventory the core syncs must be the one deploy/infra
  # allocates addresses and PTRs for.
  infra_inv="deploy/infra/envs/$env/egress-inventory.json"
  if [[ -e "$infra_inv" ]]; then
    a="$(yq -o=json -I=0 '.egressInventory // {}' "$envdir/egress-inventory.values.yaml" 2>/dev/null || echo missing)"
    b="$(yq -p=json -o=json -I=0 '.' "$infra_inv")"
    [[ "$a" == "$b" ]] || fail "$env: $envdir/egress-inventory.values.yaml differs from $infra_inv"
  fi

  pods="$work/$env-pods.yaml"; : >"$pods"
  rendered="$work/$env-rendered"; mkdir -p "$rendered"
  while IFS=$'\t' read -r name path ns; do
    [[ -n "$name" ]] || continue
    sel="select(.kind == \"Application\" and .metadata.name == \"$name\")"
    args=("$path")
    while IFS= read -r vf; do
      [[ -n "$vf" ]] || continue
      if [[ -e "$path/$vf" ]]; then args+=(-f "$path/$vf"); else fail "$env/$name: values file $path/$vf does not exist"; fi
    done < <(yq -N "$sel | .spec.source.helm.valueFiles[]?" "$apps")
    yq "$sel | .spec.source.helm.valuesObject // {}" "$apps" >"$work/vo.yaml"
    args+=(-f "$work/vo.yaml")
    out="$rendered/$name.yaml"
    if ! helm template "$name" "${args[@]}" --namespace "$ns" >"$out"; then
      fail "helm template failed: $env/$name"; continue
    fi
    conform "$env/$name" "$out"
    # Admission sees pods, not their controllers: lift each pod template
    # into a Pod in the destination namespace for the kyverno CLI.
    yq 'select(.kind == "Deployment" or .kind == "Rollout" or .kind == "StatefulSet" or .kind == "DaemonSet" or .kind == "Job")
      | {"apiVersion": "v1", "kind": "Pod",
         "metadata": {"name": (.kind | downcase) + "-" + .metadata.name, "namespace": "'"$ns"'"},
         "spec": .spec.template.spec}' "$out" >>"$pods"
    echo "---" >>"$pods"
  done < <(yq -N 'select(.kind == "Application" and ((.spec.source.path // "") | test("^deploy/charts/")))
      | [.metadata.name, .spec.source.path, .spec.destination.namespace] | @tsv' "$apps")

  # Every workload must reach kyverno as its own Pod document.
  expected="$(awk '/^kind: (Deployment|Rollout|StatefulSet|DaemonSet|Job)$/ {n++} END {print n+0}' "$rendered"/*.yaml)"
  lifted="$(awk '/^kind: Pod$/ {n++} END {print n+0}' "$pods")"
  if [[ "$expected" == 0 || "$lifted" != "$expected" ]]; then
    fail "$env: lifted $lifted pods from $expected workloads"
  elif ! "$tool" kyverno apply "${policies[@]}" --resource "$pods" --remove-color >"$work/kyverno.out" 2>&1; then
    fail "kyverno policies failed for $env"; cat "$work/kyverno.out" >&2
  elif ! grep -q "to $expected resource(s)" "$work/kyverno.out"; then
    fail "kyverno did not evaluate all $expected pods for $env"; cat "$work/kyverno.out" >&2
  fi

  # Settings several charts must agree on, read from the rendered pods.
  envval() { # envval <workload> <VAR>
    yq -N "select((.kind == \"Deployment\" or .kind == \"Rollout\") and .metadata.name == \"$1\")
      | .spec.template.spec.containers[0].env[]? | select(.name == \"$2\") | .value" "$rendered"/*.yaml | head -n1
  }
  same() { # same <what> <a> <b>
    [[ "$2" == "$3" ]] || fail "$env: $1 disagree: '$2' vs '$3'"
  }
  for w in concord-core concord-api concord-mcp concord-smtp concord-worker; do
    [[ -e "$rendered/$w.yaml" ]] || continue
    same "CONCORD_ENV of $w and the environment name" "$(envval "$w" CONCORD_ENV)" "$env"
  done
  if [[ "$(envval concord-api CONCORD_OAUTH_ENABLED)" == true ]]; then
    same "core OAuth resource and MCP public URL" \
      "$(envval concord-core CONCORD_OAUTH_RESOURCES)" "$(envval concord-mcp CONCORD_MCP_PUBLIC_URL)/mcp"
  fi
  issuer="$(envval concord-mcp CONCORD_MCP_AUTHORIZATION_SERVER)"
  [[ -z "$issuer" ]] || same "MCP authorization server and console origin" "$issuer" "$(envval concord-api CONCORD_CONSOLE_ORIGIN)"
  unsub="$(envval concord-api-edge CONCORD_UNSUBSCRIBE_BASE_URL)"
  [[ -z "$unsub" ]] || same "core and edge unsubscribe base URL" "$(envval concord-core CONCORD_UNSUBSCRIBE_BASE_URL)" "$unsub"
done

exit "$status"
