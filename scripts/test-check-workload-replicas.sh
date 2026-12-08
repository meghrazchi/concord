#!/usr/bin/env bash
# Tests scripts/check-workload-replicas.sh: replicas, HPA and KEDA minimums,
# declared singletons, and the workloads that fall short.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-workload-replicas.sh"
status=0
expect() { # expect <pass|fail> <label> <manifests>
  local out rc=0
  out="$("$check" <<<"$3" 2>&1)" || rc=$?
  if [[ "$1" == pass && $rc -ne 0 ]] || [[ "$1" == fail && $rc -eq 0 ]]; then
    echo "FAIL: $2: want $1, exit $rc: $out" >&2; status=1
  fi
}
dep() { printf 'kind: Deployment\nmetadata:\n  name: %s\n%s\nspec:\n  replicas: %s\n---\n' "$1" "${3:-}" "$2"; }
roll() { printf 'kind: Rollout\nmetadata:\n  name: %s\nspec: {}\n---\n' "$1"; }
hpa() { printf 'kind: HorizontalPodAutoscaler\nmetadata:\n  name: %s\nspec:\n  scaleTargetRef: {name: %s}\n  minReplicas: %s\n---\n' "$1" "$1" "$2"; }
keda() { printf 'kind: ScaledObject\nmetadata:\n  name: %s\nspec:\n  scaleTargetRef: {name: %s}\n  minReplicaCount: %s\n---\n' "$1" "$1" "$2"; }
single='  annotations:
    concord.io/singleton: "true"'

expect pass "two replicas" "$(dep a 2)"
expect fail "one replica" "$(dep a 1)"
expect pass "rollout with an HPA minimum of 3" "$(roll a; hpa a 3)"
expect fail "rollout with an HPA minimum of 1" "$(roll a; hpa a 1)"
expect fail "rollout without replicas or autoscaler" "$(roll a)"
expect pass "KEDA minimum of 2" "$(dep a '' ; keda a 2)"
expect fail "KEDA minimum of 1" "$(dep a '' ; keda a 1)"
expect pass "declared singleton" "$(dep a 1 "$single")"
expect fail "an autoscaler of another workload does not count" "$(dep a 1; hpa b 3)"
expect fail "one short workload among good ones" "$(dep a 2; dep b 1; roll c; hpa c 2)"
expect pass "no workloads" "kind: ConfigMap"
[[ $status -eq 0 ]] && echo "ok: check-workload-replicas"
exit "$status"
