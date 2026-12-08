#!/usr/bin/env bash
# Reads rendered Kubernetes manifests on stdin and fails when a workload
# (Deployment, Rollout, StatefulSet) runs fewer than two pods: neither its
# replicas nor the minimum of the HPA or KEDA ScaledObject that scales it
# reach 2, and it is not a declared singleton (annotation
# concord.io/singleton: "true", which concord-lib sets). Prints the short
# workloads on stderr. Used by scripts/launch-check.sh.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
yq="${YQ:-$root/scripts/hooks/tool.sh yq}"
# shellcheck disable=SC2086 # "$yq" may be a command with arguments
rows="$($yq -N '
  (select(.kind == "HorizontalPodAutoscaler") | ["min", .spec.scaleTargetRef.name, .spec.minReplicas] | @tsv),
  (select(.kind == "ScaledObject") | ["min", .spec.scaleTargetRef.name, (.spec.minReplicaCount // 1)] | @tsv),
  (select(.kind == "Deployment" or .kind == "Rollout" or .kind == "StatefulSet") |
    ["wl", .metadata.name, (.spec.replicas // ""), (.metadata.annotations["concord.io/singleton"] // "")] | @tsv)')"
short="$(awk -F'\t' '
  $1 == "min" { min[$2] = $3; next }
  $1 == "wl"  { n[++k] = $2; reps[$2] = $3; single[$2] = $4 }
  END {
    for (i = 1; i <= k; i++) {
      w = n[i]
      scaled = (w in min)
      if (single[w] == "true" || reps[w] + 0 >= 2 || (scaled && min[w] + 0 >= 2)) continue
      printf "%s(%s) ", w, (scaled ? "min " min[w] : "replicas " (reps[w] == "" ? "none" : reps[w]))
    }
  }' <<<"$rows")"
[[ -z "$short" ]] && exit 0
echo "${short% }" >&2
exit 1
