#!/usr/bin/env bash
# Boots a throwaway stack (PostgreSQL and Mailpit in Docker, the Concord
# services as local binaries), applies the migrations as concord_migrator, and
# runs test/e2e against it. Everything is torn down on exit.
#
# DEV ONLY: every secret below is a public development value.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
compose=(docker compose -p concord-e2e -f "$root/deploy/compose/compose.yaml")
export CONCORD_PG_PORT="${CONCORD_PG_PORT:-55432}"
pids=()

cleanup() {
  status=$?
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  if [[ $status -ne 0 ]]; then
    for f in "$work"/*.log; do echo "--- $(basename "$f")"; tail -n 40 "$f"; done
  fi
  "${compose[@]}" down -v >/dev/null 2>&1 || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT

echo ">> e2e: building services"
for c in core api mcp smtp; do go build -o "$work/$c" "$root/cmd/$c"; done
"$root/scripts/dev-tls.sh" "$work/certs" >/dev/null

echo ">> e2e: starting postgres and mailpit"
"${compose[@]}" up -d postgres mailpit >/dev/null
for _ in $(seq 1 60); do
  "${compose[@]}" exec -T postgres pg_isready -U postgres -d concord >/dev/null 2>&1 && break
  sleep 1
done
sleep 2

pg="127.0.0.1:${CONCORD_PG_PORT}/concord?sslmode=disable"
echo ">> e2e: migrating"
CONCORD_DATABASE_URL="postgres://concord_migrator:concord_migrator_dev@${pg}" "$work/core" migrate up >"$work/migrate.log" 2>&1

key="concord_live_devseedkey22_devseedsecretdevseedsecretdevseedsecretdevseedsecaaa" # gitleaks:allow
common=(CONCORD_ENV=dev CONCORD_SHUTDOWN_DRAIN_DELAY=0s)

echo ">> e2e: starting services"
env "${common[@]}" CONCORD_HTTP_ADDR=127.0.0.1:18082 CONCORD_ADMIN_ADDR=127.0.0.1:19090 \
  CONCORD_STORE_DRIVER=postgres CONCORD_BLOB_DRIVER=postgres \
  CONCORD_DATABASE_URL="postgres://concord_app:concord_app_dev@${pg}" \
  CONCORD_KEYS_DRIVER=local CONCORD_KEYS_LOCAL_KEKS="v1:Y29uY29yZC1kZXYta2VrLW5vdC1mb3ItcHJvZCEhISE=" \
  CONCORD_DISPATCH_DRIVER=inline CONCORD_RELAY_ADDR=127.0.0.1:1025 CONCORD_RELAY_TLS=none \
  CONCORD_DEV_SEED_KEY="$key" CONCORD_DEV_SEED_DOMAIN=example.test CONCORD_DNS_RECONCILE=false \
  CONCORD_MCP_HOURLY_BUDGET=5 \
  "$work/core" >"$work/core.log" 2>&1 &
pids+=($!)
for _ in $(seq 1 30); do curl -fsS 127.0.0.1:19090/readyz >/dev/null 2>&1 && break; sleep 1; done

core=(CONCORD_CORE_URL=http://127.0.0.1:18082)
env "${common[@]}" "${core[@]}" CONCORD_HTTP_ADDR=127.0.0.1:18080 CONCORD_ADMIN_ADDR=127.0.0.1:19091 \
  "$work/api" >"$work/api.log" 2>&1 &
pids+=($!)
env "${common[@]}" "${core[@]}" CONCORD_HTTP_ADDR=127.0.0.1:18081 CONCORD_ADMIN_ADDR=127.0.0.1:19092 \
  CONCORD_MCP_PUBLIC_URL=http://localhost:18081 "$work/mcp" >"$work/mcp.log" 2>&1 &
pids+=($!)
env "${common[@]}" "${core[@]}" CONCORD_HTTP_ADDR=127.0.0.1:18083 CONCORD_ADMIN_ADDR=127.0.0.1:19093 \
  CONCORD_SMTP_SUBMISSION_ADDR=127.0.0.1:15870 CONCORD_SMTP_SMTPS_ADDR=127.0.0.1:14650 \
  CONCORD_SMTP_TLS_CERT_FILE="$work/certs/tls.crt" CONCORD_SMTP_TLS_KEY_FILE="$work/certs/tls.key" \
  "$work/smtp" >"$work/smtp.log" 2>&1 &
pids+=($!)
for port in 19090 19091 19092 19093; do
  for _ in $(seq 1 30); do curl -fsS "127.0.0.1:$port/readyz" >/dev/null 2>&1 && break; sleep 1; done
  curl -fsS "127.0.0.1:$port/readyz" >/dev/null || { echo "e2e: service on admin port $port is not ready" >&2; exit 1; }
done

echo ">> e2e: running test/e2e"
CONCORD_E2E_KEY="$key" \
  CONCORD_E2E_DATABASE_URL="postgres://postgres:postgres_dev_only@${pg}" \
  go test -tags=e2e -count=1 -timeout=5m "$root/test/e2e/..."

echo ">> e2e: checking logs for errors and leaked secrets"
if grep -l '"level":"ERROR"' "$work"/*.log; then echo "e2e: a service logged an error" >&2; exit 1; fi
if grep -l -e devseedsecret -e concord_app_dev "$work"/*.log; then echo "e2e: a secret reached the logs" >&2; exit 1; fi
echo ">> e2e: passed"
