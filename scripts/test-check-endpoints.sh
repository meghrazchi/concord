#!/usr/bin/env bash
# Tests scripts/check-endpoints.sh against hand-written rendered manifests:
# an environment whose every address names a rendered (or operator-created)
# Service on a served port passes; each way a consumer can dangle fails, and
# the allowlist accepts only entries that are still needed and have a reason.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-endpoints.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# setup writes a consistent environment: a monitoring namespace with a Loki
# gateway, a VMCluster and a VMAlertmanager (operator-made Services), and
# consumers of each in every form the checker reads.
setup() {
  rm -rf "$tmp/w"; mkdir -p "$tmp/w"
  cat >"$tmp/w/monitoring@loki.yaml" <<'Y'
apiVersion: v1
kind: Service
metadata:
  name: loki-gateway
spec:
  ports:
    - {name: http, port: 80}
---
apiVersion: v1
kind: Service
metadata:
  name: tempo-distributor
  namespace: monitoring
spec:
  ports:
    - {name: otlp, port: 4317}
Y
  cat >"$tmp/w/monitoring@victoria-metrics.yaml" <<'Y'
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMCluster
metadata:
  name: vmcluster
spec:
  vmselect: {port: "8481"}
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMAlertmanager
metadata:
  name: vmcluster
---
apiVersion: operator.victoriametrics.com/v1beta1
kind: VMAlert
metadata:
  name: vmcluster
spec:
  notifiers:
    - url: http://vmalertmanager-vmcluster-0.vmalertmanager-vmcluster.monitoring.svc.cluster.local.:9093
Y
  cat >"$tmp/w/monitoring@consumers.yaml" <<'Y'
apiVersion: v1
kind: ConfigMap
metadata:
  name: otel-gateway-config
data:
  relay: |
    exporters:
      otlp_grpc/tempo:
        endpoint: ${env:TEMPO_ENDPOINT:-tempo-distributor.monitoring:4317}
      otlp_http/loki:
        endpoint: ${env:LOKI_OTLP_ENDPOINT:-http://loki-gateway.monitoring/otlp}
    # a memberlist cluster label, not an address
    cluster_label: 'tempo.monitoring'
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana
data:
  datasources.yaml: |
    - url: http://vmselect-vmcluster.monitoring.svc:8481/select/0/prometheus
---
# Names a Certificate claims are not addresses.
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: tls
spec:
  dnsNames: [nothing-here.monitoring.svc]
Y
  cat >"$tmp/w/platform@concord-platform.yaml" <<'Y'
apiVersion: argoproj.io/v1alpha1
kind: ClusterAnalysisTemplate
metadata:
  name: slo-error-rate
spec:
  metrics:
    - provider:
        prometheus:
          address: http://vmselect-vmcluster.monitoring.svc:8481/select/0/prometheus
Y
  cat >"$tmp/w/concord-data@seaweedfs.yaml" <<'Y'
apiVersion: v1
kind: Service
metadata:
  name: seaweedfs-filer
spec:
  ports:
    - {name: s3, port: 8443}
Y
  : >"$tmp/allow"
}
run() { "$script" "$@" "$tmp/w" >/dev/null 2>"$tmp/err"; }
pass() { run "${@:2}" || { echo "check-endpoints: rejected $1:" >&2; cat "$tmp/err" >&2; exit 1; }; }
fail() {
  local want="$1" what="$2"; shift 2
  if run "$@"; then echo "check-endpoints: accepted $what" >&2; exit 1; fi
  grep -qF -- "$want" "$tmp/err" || { echo "check-endpoints: $what: expected '$want' in:" >&2; cat "$tmp/err" >&2; exit 1; }
}
edit() { sed -i.bak "$2" "$tmp/w/$1" && rm -f "$tmp/w/$1.bak"; }
# add <line>: one more ConfigMap whose data holds the line.
add() { printf -- '---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\ndata:\n  extra: |\n    %s\n' "$1" >>"$tmp/w/monitoring@consumers.yaml"; }

setup; pass "a consistent environment"

setup; edit monitoring@loki.yaml 's/name: loki-gateway/name: loki-gateway-v2/'
fail "loki-gateway.monitoring names Service loki-gateway in namespace monitoring, which this environment does not render" \
  "a collector exporting to a renamed Service"

setup; edit monitoring@loki.yaml 's/port: 4317/port: 4318/'
fail "names port 4317 of Service tempo-distributor.monitoring, which serves 4318" "an exporter on a port the Service does not serve"

setup; edit monitoring@victoria-metrics.yaml 's/^  name: vmcluster$/  name: vm/'
fail "names Service vmselect-vmcluster in namespace monitoring" "a datasource and analysis on a VMCluster renamed"

setup; edit platform@concord-platform.yaml 's/svc:8481/svc:8480/'
fail "names port 8480 of Service vmselect-vmcluster.monitoring" "an analysis template on vminsert's port"

setup; edit monitoring@victoria-metrics.yaml 's/kind: VMAlertmanager/kind: VMAlertmanagerConfig/'
fail "vmalertmanager-vmcluster-0.vmalertmanager-vmcluster.monitoring.svc.cluster.local.:9093 names Service vmalertmanager-vmcluster" \
  "a vmalert notifier (pod address) without its Alertmanager"

setup; add "service: otel-gateway-headless.monitoring"
fail "otel-gateway-headless.monitoring names Service otel-gateway-headless" "a bare <service>.<namespace> as a service value"

setup; add "the tempo.monitoring ring and http://example.com"
pass "a bare <service>.<namespace> in prose"

# Allowlist.
setup; add "relay: smtp.concord-data.svc:1025"
fail "smtp.concord-data.svc:1025 names Service smtp in namespace concord-data" "an address in another namespace of the environment"
echo "prod smtp.concord-data the sink arrives later" >"$tmp/allow"
pass "an allowed address" --allow "$tmp/allow" --env prod
fail "names Service smtp in namespace concord-data" "an entry of another environment" --allow "$tmp/allow" --env dev

setup; echo "prod smtp.concord-data" >"$tmp/allow"
fail "an entry needs <environment> <service>.<namespace> <reason>" "an entry without a reason" --allow "$tmp/allow" --env prod

setup; echo "prod smtp.concord-data the sink arrives later" >"$tmp/allow"
fail "nothing names smtp.concord-data any more; remove its entry" "a stale entry" --allow "$tmp/allow" --env prod

setup; echo "prod loki-gateway.monitoring pending" >"$tmp/allow"
fail "loki-gateway.monitoring is rendered now; remove its entry" "an entry for a rendered Service" --allow "$tmp/allow" --env prod

echo "check-endpoints: ok"
