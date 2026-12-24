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
#  4. Every upstream platform chart of an environment is rendered with its
#     values (pinned version, from its repository), and every in-cluster
#     address anything in the environment names (collector exporters,
#     canary analyses, KEDA triggers, Grafana datasources, vmalert's
#     notifiers, S3 endpoints, probes) must be a Service some chart or
#     operator object of that environment renders, on a port it serves
#     (scripts/check-endpoints.sh). Alertmanager's rendered configuration
#     passes amtool, routes P1, P2, P3 and the Watchdog to their receivers,
#     and every receiver file it reads is a key of a mounted ExternalSecret.
#     Every committed Grafana dashboard is provisioned as a ConfigMap.
#  5. Settings that must agree across charts are compared per environment
#     (CONCORD_ENV, OAuth resource and issuer, unsubscribe base URL, PROXY
#     protocol peers), and with deploy/infra of the environment: the egress
#     inventory deploy/infra allocates, the nodes subnet, the load
#     balancers' private addresses (where deploy/infra pins them) and the
#     NodePorts they target. Every values file an Application requires must
#     exist.
#
# One script for preflight, `make helm-check` and CI. Tools: helm, plus
# kubeconform, yq, kyverno and amtool at the versions scripts/hooks/tool.sh
# pins. Rendering the upstream charts needs their repositories (network).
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
same() { # same <what> <a> <b>, inside the environment loop
  [[ "$2" == "$3" ]] || fail "$env: $1 disagree: '$2' vs '$3'"
}

yq() { "$tool" yq "$@"; }
conform() { # conform <label> <file>
  # A whole number that went through a template as a float renders in
  # scientific notation (26214400 as 2.62144e+07), which a config parser or
  # an environment variable reads as text: pass such values through `int`.
  if grep -En '(^|[^A-Za-z0-9_.+-])[0-9]+(\.[0-9]+)?e\+[0-9]+([^A-Za-z0-9_]|$)' "$2" >"$work/float.out"; then
    fail "a number renders in scientific notation (pipe it through int in the template): $1"; head -5 "$work/float.out" >&2
  fi
  "$tool" kubeconform -strict -kubernetes-version "$k8s_version" \
    -schema-location default -schema-location "$crd_catalog" \
    -cache "$work/schemas" "$2" >"$work/kc.out" 2>&1 ||
    { fail "kubeconform failed: $1"; cat "$work/kc.out" >&2; }
}

# stripe_opt_in <label> <rendered file> <on|off>: the core chart renders the
# Stripe ExternalSecret and CONCORD_STRIPE_* variables only with
# CONCORD_BILLING_DRIVER=stripe, so an environment that has not switched
# Stripe on never depends on OpenBao concord/shared/stripe.
stripe_opt_in() {
  local label="$1" file="$2" want="$3" found=off
  grep -Eq 'concord-core-stripe|CONCORD_STRIPE_' "$file" && found=on
  [[ "$found" == "$want" ]] || fail "$label: Stripe secrets are $found, want $want (the core chart must render them only with CONCORD_BILLING_DRIVER=stripe)"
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
      [[ "$c" != deploy/charts/concord-core ]] || stripe_opt_in "$label" "$work/out.yaml" "$([[ "$v" == */stripe-values.yaml ]] && echo on || echo off)"
    else
      fail "helm template failed: $label"
    fi
  done
done

# ip2int <a.b.c.d>
ip2int() { local a b c d; IFS=. read -r a b c d <<<"$1"; echo $(( (a << 24) + (b << 16) + (c << 8) + d )); }
# in_cidr <ip> <cidr>
in_cidr() {
  local ip net bits mask
  ip="$(ip2int "$1")"; net="$(ip2int "${2%/*}")"; bits="${2#*/}"
  mask=$(( bits == 0 ? 0 : (0xFFFFFFFF << (32 - bits)) & 0xFFFFFFFF ))
  (( (ip & mask) == (net & mask) ))
}
# The nodes subnet and load balancers of deploy/infra, as far as it pins
# them: apps.yaml network must agree, and the NodePorts the balancers
# target must be the ones Traefik and concord-smtp listen on.
check_network() { # check_network <env> <apps.yaml> <infra env dir>
  local env="$1" apps="$2" infra="$3" lbmod=deploy/infra/modules/load-balancers/main.tf
  local subnet ing sub infra_subnet pinned listen node want got
  subnet="$(yq '.network.nodesSubnet // ""' "$apps")"
  ing="$(yq '.network.loadBalancers.ingress // ""' "$apps")"
  sub="$(yq '.network.loadBalancers.submission // ""' "$apps")"
  infra_subnet="$(grep -Eo 'nodes_subnet *= *"[0-9./]+"' "$infra/main.tf" | grep -Eo '[0-9./]+/[0-9]+' || true)"
  [[ -n "$infra_subnet" ]] || infra_subnet="$(awk '/variable "nodes_subnet"/ {f=1} f && /default/ {gsub(/[" ]/, "", $3); print $3; exit}' deploy/infra/modules/network/main.tf)"
  [[ "$subnet" == "$infra_subnet" ]] || fail "$env: network.nodesSubnet '$subnet' is not deploy/infra's nodes subnet '$infra_subnet'"
  for lb in ingress submission; do
    want="$(yq ".network.loadBalancers.$lb // \"\"" "$apps")"
    [[ -n "$want" ]] || { fail "$env: network.loadBalancers.$lb is empty"; continue; }
    in_cidr "$want" "$subnet" || fail "$env: network.loadBalancers.$lb $want is outside $subnet"
    # Pinned in deploy/infra (hcloud_load_balancer_network ip)? Then equal.
    pinned="$(grep -Eo "private_ips *= *\{[^}]*\}" "$infra/main.tf" | grep -Eo "$lb *= *\"[0-9.]+\"" | grep -Eo '[0-9.]+' | tail -1 || true)"
    if [[ -n "$pinned" ]]; then
      [[ "$pinned" == "$want" ]] || fail "$env: network.loadBalancers.$lb $want differs from deploy/infra's $pinned"
    else
      echo "helm-lint: $env: deploy/infra does not pin the $lb load balancer's private address; it must be $want" >&2
    fi
  done
  [[ "$ing" != "$sub" ]] || fail "$env: the ingress and submission load balancers share $ing"
  # NodePorts: listen port => NodePort per balancer in modules/load-balancers.
  while read -r lb listen node; do
    case "$lb:$listen" in
      ingress:443) got="$(yq '.ports.websecure.nodePort // ""' deploy/gitops/platform/traefik.values.yaml)" ;;
      ingress:80) got="$(yq '.ports.web.nodePort // ""' deploy/gitops/platform/traefik.values.yaml)" ;;
      submission:*) got="$(yq ".ports[] | select(.port == $listen) | .nodePort // \"\"" deploy/charts/concord-smtp/values.yaml)" ;;
      *) fail "$env: no chart listens for load balancer $lb port $listen"; continue ;;
    esac
    [[ "$got" == "$node" ]] || fail "$env: load balancer $lb:$listen targets NodePort $node, the chart has '$got'"
  done < <(awk '/variable "ports"/ {f=1} f && /^ *(ingress|submission) *=/ {
      lb=$1; line=$0; while (match(line, /"[0-9]+" *= *[0-9]+/)) { kv=substr(line, RSTART, RLENGTH); gsub(/[" ]/, "", kv); split(kv, p, "="); print lb, p[1], p[2]; line=substr(line, RSTART+RLENGTH) } }
      f && /^}/ {exit}' "$lbmod")
}

# --- platform pins ------------------------------------------------------------
# Every upstream chart is pinned to one exact version (Dependabot does not
# update versions held in Application values, so a range would float).
"$root/scripts/check-chart-pins.sh" || fail "an upstream chart is not pinned (above)"

# --- operator UI access ---------------------------------------------------------
# SSO admits only the listed groups; no fallback role for everyone else.
"$root/scripts/check-sso-access.sh" || fail "single sign-on admits accounts outside the allowed groups (above)"

# --- supply chain ---------------------------------------------------------------
# The admission policy trusts the identity verify-images.sh and release.yml use.
"$root/scripts/check-image-policy-identity.sh" || fail "the image signature policy differs from the release signing identity (above)"

# --- observability wiring shared by every environment ------------------------
# The blackbox exporter runs the module set probes.yaml declares.
a="$(yq -o=json -I=0 'select(.kind == "ConfigMap" and .metadata.name == "blackbox-exporter-modules") | .data["blackbox.yml"] | from_yaml' deploy/observability/probes/probes.yaml)"
b="$(yq -o=json -I=0 '.config' deploy/gitops/platform/prometheus-blackbox-exporter.values.yaml)"
[[ "$a" == "$b" ]] || fail "deploy/gitops/platform/prometheus-blackbox-exporter.values.yaml config differs from the modules in deploy/observability/probes/probes.yaml"
# The agent's committed config with the TLS overlay the cluster adds.
c=deploy/observability/collector
K8S_NODE_NAME=validate "$tool" otelcol validate --config="$c/agent.yaml" --config="$c/pii.yaml" \
  --config=deploy/gitops/observability/agent-tls.yaml >"$work/otelcol.out" 2>&1 ||
  { fail "otelcol validate failed for the agent with deploy/gitops/observability/agent-tls.yaml"; cat "$work/otelcol.out" >&2; }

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

  # Kustomize Applications (deploy/gitops/observability per environment),
  # built the way Argo CD builds them.
  endpoints="$work/$env-endpoints"; mkdir -p "$endpoints"
  cp "$apps" "$endpoints/$(yq '.argocdNamespace // "platform"' deploy/gitops/apps/values.yaml)@concord-root.yaml"
  while IFS=$'\t' read -r kname kpath kns; do
    [[ -n "$kpath" ]] || continue
    kout="$work/$env-$(basename "$kpath").yaml"
    if "$tool" kustomize build --load-restrictor LoadRestrictionsNone "$kpath" >"$kout"; then
      conform "$env/$kpath" "$kout"
      cp "$kout" "$endpoints/$kns@$kname.yaml"
      # Every rule, probe and scrape object of deploy/observability is
      # deployed, once and under its own name: a new file left out of the
      # kustomization, or two objects with one name, would silently drop
      # monitoring.
      q='select(.kind == "PrometheusRule" or .kind == "Probe" or .kind == "PodMonitor") | .kind + "/" + .metadata.name'
      same "deploy/observability objects and the rendered $kpath" \
        "$(find deploy/observability/rules deploy/observability/probes deploy/observability/scrape -name '*.yaml' -exec "$tool" yq -N "$q" {} + | sort -u | tr '\n' ' ')" \
        "$(yq -N "$q" "$kout" | sort | tr '\n' ' ')"
      # The synthetic probes target this environment's hosts.
      for probe in api:"https://$(yq '.hosts.api' "$envdir/apps.yaml")/v1/openapi.json" \
                   mcp:"https://$(yq '.hosts.mcp' "$envdir/apps.yaml")/.well-known/oauth-protected-resource" \
                   smtp:"$(yq '.hosts.smtp' "$envdir/apps.yaml"):587"; do
        same "Probe concord-${probe%%:*} target and apps.yaml hosts" \
          "$(yq -N "select(.kind == \"Probe\" and .metadata.name == \"concord-${probe%%:*}\") | .spec.targets.staticConfig.static[0]" "$kout")" "${probe#*:}"
      done
      # Every committed dashboard reaches Grafana: one ConfigMap labelled for
      # its sidecar holds each deploy/observability/dashboards/*.json.
      same "deploy/observability/dashboards and the grafana_dashboard ConfigMaps of $kpath" \
        "$(find deploy/observability/dashboards -name '*.json' -exec basename {} \; | sort | tr '\n' ' ')" \
        "$(yq -N 'select(.kind == "ConfigMap" and .metadata.labels.grafana_dashboard == "1") | .data | keys | .[]' "$kout" | sort | tr '\n' ' ')"
    else
      fail "kustomize build failed: $env/$kpath"
    fi
  done < <(yq -N 'select(.kind == "Application" and .spec.source.kustomize != null)
      | [.metadata.name, .spec.source.path, .spec.destination.namespace] | @tsv' "$apps")

  # deploy/infra of this environment, when it has one (dev does not).
  infra="deploy/infra/envs/$env"
  if [[ -d "$infra" ]]; then
    # The egress inventory the core syncs must be the one deploy/infra
    # allocates addresses and PTRs for (egress_inventory_file).
    inv_rel="$(yq -p=json -oy '.egress_inventory_file // ""' "$infra/egress.auto.tfvars.json")"
    if [[ -z "$inv_rel" || ! -e "$infra/$inv_rel" ]]; then
      fail "$env: $infra/egress.auto.tfvars.json names no existing egress inventory"
    else
      a="$(yq -o=json -I=0 '.egressInventory // {}' "$envdir/egress-inventory.values.yaml" 2>/dev/null || echo missing)"
      b="$(yq -p=json -o=json -I=0 '.' "$infra/$inv_rel")"
      [[ "$a" == "$b" ]] || fail "$env: $envdir/egress-inventory.values.yaml differs from $infra/$inv_rel"
    fi
    check_network "$env" "$envdir/apps.yaml" "$infra"
  fi

  pods="$work/$env-pods.yaml"; : >"$pods"; : >"$work/none.yaml"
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
    if [[ "$name" == concord-core ]]; then
      stripe_on=off
      grep -A1 'name: CONCORD_BILLING_DRIVER' "$out" | grep -Eq 'value: "?stripe"?$' && stripe_on=on
      stripe_opt_in "$env/$name" "$out" "$stripe_on"
    fi
    cp "$out" "$endpoints/$ns@$name.yaml"
    # Admission sees pods, not their controllers: lift each pod template
    # into a Pod in the destination namespace for the kyverno CLI.
    yq 'select(.kind == "Deployment" or .kind == "Rollout" or .kind == "StatefulSet" or .kind == "DaemonSet" or .kind == "Job")
      | {"apiVersion": "v1", "kind": "Pod",
         "metadata": {"name": (.kind | downcase) + "-" + .metadata.name, "namespace": "'"$ns"'"},
         "spec": .spec.template.spec}' "$out" >>"$pods"
    echo "---" >>"$pods"
  done < <(yq -N 'select(.kind == "Application" and ((.spec.source.path // "") | test("^deploy/charts/")))
      | [.metadata.name, .spec.source.path, .spec.destination.namespace] | @tsv' "$apps")

  # A chart an environment keeps switched off is still rendered with that
  # environment's value files (and the resolver the app-of-apps would give
  # it), so its values and templates cannot rot while it waits to be enabled.
  # It joins the pods kyverno checks; it is not part of the environment's
  # address inventory.
  if [[ ! -e "$rendered/kumomta.yaml" && -e "$envdir/kumomta.values.yaml" ]]; then
    args=(deploy/charts/kumomta -f "$work/none.yaml")
    while IFS= read -r vf; do
      [[ -n "$vf" ]] || continue
      if [[ -e "$envdir/$vf" ]]; then args+=(-f "$envdir/$vf"); else fail "$env/kumomta: values file $envdir/$vf does not exist"; fi
    done < <(yq -N '.valueFiles.kumomta[]' deploy/gitops/apps/values.yaml)
    resolver="$(yq '.network.resolverClusterIP // ""' "$envdir/apps.yaml")"
    [[ -z "$resolver" ]] || args+=(--set "resolver.servers={$resolver:53}")
    out="$rendered/kumomta-disabled.yaml"
    if helm template kumomta "${args[@]}" --namespace concord-mail >"$out"; then
      conform "$env/kumomta (switched off)" "$out"
      yq 'select(.kind == "StatefulSet")
        | {"apiVersion": "v1", "kind": "Pod",
           "metadata": {"name": "statefulset-" + .metadata.name, "namespace": "concord-mail"},
           "spec": .spec.template.spec}' "$out" >>"$pods"
      echo "---" >>"$pods"
    else
      fail "helm template failed: $env/kumomta (switched off)"
    fi
  fi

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

  # Upstream platform charts as Argo CD renders them: the pinned chart from
  # its repository, the Application's value files (the per-environment one
  # only when it exists) and its valuesObject. Their objects join the
  # environment's inventory for the address and Alertmanager checks.
  # shellcheck disable=SC2016 # $values is Argo CD's placeholder, not a shell variable
  while IFS=$'\t' read -r name repo chart version ns; do
    [[ -n "$name" ]] || continue
    sel="select(.kind == \"Application\" and .metadata.name == \"$name\")"
    args=()
    while IFS= read -r vf; do
      [[ -n "$vf" && -e "$vf" ]] && args+=(-f "$vf")
    done < <(yq -N "$sel | .spec.sources[0].helm.valueFiles[]? | sub(\"^\\\$values/\"; \"\")" "$apps")
    yq "$sel | .spec.sources[0].helm.valuesObject // {}" "$apps" >"$work/vo.yaml"
    ref=("$chart" --repo "$repo")
    [[ "$repo" == oci://* ]] && ref=("${repo%/}/$chart")
    # Fetched from the upstream repository: a dropped connection is retried
    # (scripts/retry-network.sh), a missing chart or a render error is not.
    if ! "$root/scripts/retry-network.sh" helm template "$name" "${ref[@]}" --version "$version" --namespace "$ns" --kube-version "$k8s_version" \
        ${args[@]+"${args[@]}"} -f "$work/vo.yaml" >"$endpoints/$ns@$name.yaml" 2>"$work/up.err"; then
      fail "helm template failed: $env/$name ($chart $version from $repo)"; cat "$work/up.err" >&2
    fi
  done < <(yq -N 'select(.kind == "Application" and .spec.sources != null)
      | [.metadata.name, .spec.sources[0].repoURL, .spec.sources[0].chart, .spec.sources[0].targetRevision, .spec.destination.namespace] | @tsv' "$apps")
  "$root/scripts/check-endpoints.sh" --allow scripts/endpoint-allowlist.txt --env "$env" "$endpoints" || fail "$env: an in-cluster address names no rendered Service (above)"
  "$root/scripts/check-alertmanager.sh" "$endpoints" || fail "$env: Alertmanager configuration (above)"

  # Settings several charts must agree on, read from the rendered pods.
  envval() { # envval <workload> <VAR>
    yq -N "select((.kind == \"Deployment\" or .kind == \"Rollout\") and .metadata.name == \"$1\")
      | .spec.template.spec.containers[0].env[]? | select(.name == \"$2\") | .value" "$rendered"/*.yaml | head -n1
  }
  for w in concord-core concord-api concord-mcp concord-smtp concord-worker concord-console concord-staff-console; do
    [[ -e "$rendered/$w.yaml" ]] || continue
    same "CONCORD_ENV of $w and the environment name" "$(envval "$w" CONCORD_ENV)" "$env"
  done
  if [[ "$(envval concord-api CONCORD_OAUTH_ENABLED)" == true ]]; then
    same "core OAuth resource and MCP public URL" \
      "$(envval concord-core CONCORD_OAUTH_RESOURCES)" "$(envval concord-mcp CONCORD_MCP_PUBLIC_URL)/mcp"
  fi
  issuer="$(envval concord-mcp CONCORD_MCP_AUTHORIZATION_SERVER)"
  [[ -z "$issuer" ]] || same "MCP authorization server and console origin" "$issuer" "$(envval concord-api CONCORD_CONSOLE_ORIGIN)"
  # concord-smtp trusts the PROXY header from exactly the submission
  # balancer, behind a NodePort Service that keeps its address.
  sub="$(yq '.network.loadBalancers.submission // ""' "$envdir/apps.yaml")"
  if [[ -e "$rendered/concord-smtp.yaml" ]]; then
    same "concord-smtp PROXY peers and the submission load balancer" \
      "$(envval concord-smtp CONCORD_SMTP_PROXY_TRUSTED_CIDRS)" "${sub:+$sub/32}"
    same "concord-smtp Service externalTrafficPolicy" \
      "$(yq -N 'select(.kind == "Service" and .metadata.name == "concord-smtp") | .spec.externalTrafficPolicy' "$rendered/concord-smtp.yaml")" Local
  fi
  # The one resolver address (docs/DNS.md section 9): inside the Service CIDR,
  # the address of Unbound's Service, and what the core and KumoMTA query.
  if [[ -e "$rendered/unbound.yaml" ]]; then
    resolver="$(yq '.network.resolverClusterIP // ""' "$envdir/apps.yaml")"
    in_cidr "$resolver" "$(yq '.network.serviceCIDR // "0.0.0.0/32"' "$envdir/apps.yaml")" ||
      fail "$env: network.resolverClusterIP $resolver is outside network.serviceCIDR"
    same "Unbound Service address and network.resolverClusterIP" \
      "$(yq -N 'select(.kind == "Service" and .metadata.name == "unbound") | .spec.clusterIP' "$rendered/unbound.yaml")" "$resolver"
    same "core CONCORD_RESOLVER_SERVER and the Unbound Service" "$(envval concord-core CONCORD_RESOLVER_SERVER)" "$resolver:53"
    if [[ -e "$rendered/kumomta.yaml" ]]; then
      same "KumoMTA KUMO_RESOLVER_SERVERS and the Unbound Service" \
        "$(yq -N 'select(.kind == "StatefulSet" and .metadata.name == "kumomta") | .spec.template.spec.containers[0].env[] | select(.name == "KUMO_RESOLVER_SERVERS") | .value' "$rendered/kumomta.yaml")" "$resolver:53"
    fi
  elif [[ -e "$rendered/kumomta.yaml" ]]; then
    fail "$env: KumoMTA is enabled without Unbound (its MX and TLSA lookups would not be DNSSEC-validated)"
  fi
  unsub="$(envval concord-api-edge CONCORD_UNSUBSCRIBE_BASE_URL)"
  [[ -z "$unsub" ]] || same "core and edge unsubscribe base URL" "$(envval concord-core CONCORD_UNSUBSCRIBE_BASE_URL)" "$unsub"
done

exit "$status"
