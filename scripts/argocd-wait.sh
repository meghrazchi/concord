#!/usr/bin/env bash
# Wait until the Argo CD applications of an environment are Synced and Healthy.
# Usage: scripts/argocd-wait.sh <dev|staging|prod> [timeout]   e.g. 20m
# Env:   ARGOCD_AUTH_TOKEN (required), ARGOCD_SERVER (host[:port]); app label selector
#        is app.kubernetes.io/part-of=concord,concord.io/env=<env>.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: $0 <dev|staging|prod> [timeout]" >&2
  exit 2
fi
env_name="$1"
[[ "$env_name" =~ ^(dev|staging|prod)$ ]] || { echo "argocd-wait: ENV must be dev, staging or prod" >&2; exit 2; }
raw="${2:-20m}"
case "$raw" in
  *[!0-9smh]*|'') echo "argocd-wait: invalid timeout '$raw'" >&2; exit 2 ;;
  *s) timeout_s="${raw%s}" ;;
  *m) timeout_s=$(( ${raw%m} * 60 )) ;;
  *h) timeout_s=$(( ${raw%h} * 3600 )) ;;
  *) timeout_s="$raw" ;;
esac
[[ "$timeout_s" =~ ^[0-9]+$ && "$timeout_s" -gt 0 ]] || { echo "argocd-wait: timeout must be positive" >&2; exit 2; }

if [[ -z "${ARGOCD_SERVER:-}" || -z "${ARGOCD_AUTH_TOKEN:-}" ]]; then
  echo "argocd-wait: not configured: set ARGOCD_SERVER and ARGOCD_AUTH_TOKEN (Argo CD is provisioned by deploy/infra)" >&2
  exit 3
fi
command -v argocd >/dev/null 2>&1 || { echo "argocd-wait: argocd CLI is required" >&2; exit 1; }

selector="app.kubernetes.io/part-of=concord,concord.io/env=${env_name}"
echo "waiting up to ${timeout_s}s for apps matching ${selector}"
argocd app wait --selector "$selector" --sync --health --timeout "$timeout_s" --grpc-web
