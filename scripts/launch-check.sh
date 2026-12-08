#!/usr/bin/env bash
# Assert the automated items of the production readiness checklist (PLAN.md §8).
# Usage: scripts/launch-check.sh <dev|staging|prod>
# Checks that can run from the repository run always; checks that need a live
# cluster or provider are reported as SKIP (not configured) and make prod fail.
set -euo pipefail

if [[ $# -ne 1 || ! "$1" =~ ^(dev|staging|prod)$ ]]; then
  echo "usage: $0 <dev|staging|prod>" >&2
  exit 2
fi
env_name="$1"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

failed=0; skipped=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1" >&2; failed=$((failed + 1)); }
skip() { echo "SKIP  $1 (not configured)"; skipped=$((skipped + 1)); }

# Every workload runs >= 2 pods (its replicas, or the minimum of the HPA or
# KEDA ScaledObject that scales it) unless it is a declared singleton
# (concord.io/singleton, concord-lib), and every chart has a
# PodDisruptionBudget and resource requests.
if compgen -G "deploy/charts/*/Chart.yaml" >/dev/null; then
  if command -v helm >/dev/null 2>&1; then
    for c in deploy/charts/*/; do
      name="$(basename "$c")"
      [[ "$(grep -E '^type:' "$c/Chart.yaml" | awk '{print $2}')" == library ]] && continue
      # Rebuild local dependencies, so a stale archive of the library chart
      # is never what gets checked (as scripts/helm-lint.sh does).
      if grep -q '^dependencies:' "$c/Chart.yaml"; then
        helm dependency build "$c" >/dev/null 2>&1 || { fail "$name dependencies build"; continue; }
      fi
      rendered="$(helm template "$name" "$c" 2>/dev/null)" || { fail "$name renders"; continue; }
      if short="$(scripts/check-workload-replicas.sh <<<"$rendered" 2>&1)"; then short=""; fi
      if [[ -z "$short" ]]; then pass "$name workloads run >= 2 pods"; else fail "$name workloads run >= 2 pods: ${short% }"; fi
      if grep -q '^kind: PodDisruptionBudget' <<<"$rendered"; then pass "$name has PodDisruptionBudget"; else fail "$name has PodDisruptionBudget"; fi
      if grep -q 'requests:' <<<"$rendered"; then pass "$name has resource requests"; else fail "$name has resource requests"; fi
    done
  else
    skip "chart replica/PDB/requests checks (helm missing)"
  fi
else
  skip "chart replica/PDB/requests checks (no charts)"
fi

# Alerts need runbook URLs.
alert_files=()
if [[ -d deploy/gitops ]]; then
  while IFS= read -r f; do alert_files+=("$f"); done < <(grep -rIl 'alert:' deploy/gitops 2>/dev/null || true)
fi
if [[ ${#alert_files[@]} -gt 0 ]]; then
  for f in "${alert_files[@]}"; do
    if grep -q 'runbook_url' "$f"; then pass "alerts carry runbook_url: $f"; else fail "alerts without runbook_url: $f"; fi
  done
else
  skip "alert runbook_url check (no alert rules)"
fi

# Items that need a running environment.
for item in "backups newer than RPO and restore test < 30 days" \
            "no critical/high CVEs in running images" \
            "chaos suite green 7 nights" \
            "deliverability gate green 14 days" \
            "production IP warmup complete, DMARC p=reject"; do
  skip "$item"
done

echo "summary: env=${env_name} failed=${failed} skipped=${skipped}"
[[ "$failed" -eq 0 ]] || exit 1
if [[ "$env_name" == "prod" && "$skipped" -gt 0 ]]; then
  echo "launch-check: prod requires every automated check to be configured and passing" >&2
  exit 1
fi
