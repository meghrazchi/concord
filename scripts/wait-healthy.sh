#!/usr/bin/env bash
# Wait until every compose service reports ready on its admin /readyz.
# The images are shell-less, so probing happens from the host through the
# published admin ports (bound to 127.0.0.1).
# Usage: scripts/wait-healthy.sh [timeout]      e.g. 120s, 2m, or plain seconds
# Env:   CONCORD_WAIT_TARGETS="name=url ..." overrides the default targets.
set -euo pipefail

parse_duration() {
  case "$1" in
    ''|*[!0-9smh]*) return 1 ;;
    *s) echo "${1%s}" ;;
    *m) echo $(( ${1%m} * 60 )) ;;
    *h) echo $(( ${1%h} * 3600 )) ;;
    *) echo "$1" ;;
  esac
}

if [[ $# -gt 1 ]]; then
  echo "usage: $0 [timeout]" >&2
  exit 2
fi
timeout_s="$(parse_duration "${1:-120s}")" || { echo "wait-healthy: invalid timeout '${1:-}'" >&2; exit 2; }
[[ "$timeout_s" =~ ^[0-9]+$ && "$timeout_s" -gt 0 ]] || { echo "wait-healthy: timeout must be positive" >&2; exit 2; }
command -v curl >/dev/null 2>&1 || { echo "wait-healthy: curl is required" >&2; exit 1; }

default_targets="concord-core=http://127.0.0.1:9090 concord-api=http://127.0.0.1:9091 concord-mcp=http://127.0.0.1:9092 concord-smtp=http://127.0.0.1:9093 concord-worker=http://127.0.0.1:9094"
read -r -a targets <<<"${CONCORD_WAIT_TARGETS:-$default_targets}"

for t in "${targets[@]}"; do
  [[ "$t" =~ ^[a-z0-9-]+=http://(127\.0\.0\.1|localhost):[0-9]+$ ]] || {
    echo "wait-healthy: invalid target '$t' (want name=http://127.0.0.1:port)" >&2
    exit 2
  }
done

deadline=$(( $(date +%s) + timeout_s ))
pending=("${targets[@]}")
while :; do
  still=()
  for t in "${pending[@]}"; do
    if ! curl -fsS --max-time 2 -o /dev/null "${t#*=}/readyz" 2>/dev/null; then
      still+=("$t")
    else
      echo "ready: ${t%%=*}"
    fi
  done
  if [[ ${#still[@]} -eq 0 ]]; then
    echo "all services ready"
    exit 0
  fi
  pending=("${still[@]}")
  if [[ $(date +%s) -ge $deadline ]]; then
    echo "wait-healthy: timed out after ${timeout_s}s; not ready:" >&2
    for t in "${pending[@]}"; do echo "  ${t%%=*} (${t#*=}/readyz)" >&2; done
    exit 1
  fi
  sleep 2
done
