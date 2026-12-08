#!/usr/bin/env bash
# Tests scripts/check-observability.sh on a copy of deploy/observability and
# docs/runbooks: the real tree passes; an alert without a runbook_url, with a
# runbook that does not exist, reading a metric the code does not export, a
# histogram bucket it does not have or a probe no Probe defines, a failing
# promtool unit test, a hand-edited generated SLO rule file and a collector
# pipeline that lets PII through are each rejected.
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
script="$repo/scripts/check-observability.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
export OBS_ROOT="$tmp/root" OBS_SKIP_UNIT=1
export OBS_CODE_DIRS="$repo/internal,$repo/cmd,$repo/pkg"
export OBS_BUCKETS_FILE="$repo/internal/platform/telemetry/views.go"
alerts="$OBS_ROOT/deploy/observability/rules/alerts"

fresh() {
  rm -rf "$OBS_ROOT"
  mkdir -p "$OBS_ROOT/deploy/observability" "$OBS_ROOT/docs"
  for d in slos rules tests dashboards probes scrape collector external-metrics.txt; do
    cp -R "$repo/deploy/observability/$d" "$OBS_ROOT/deploy/observability/"
  done
  cp -R "$repo/docs/runbooks" "$OBS_ROOT/docs/"
}
# expect <pass|fail> <what> [message the output must contain]
expect() {
  local out rc=0
  out="$("$script" 2>&1)" || rc=$?
  case "$1" in
    pass) ((rc == 0)) || { echo "check-observability: rejected $2" >&2; echo "$out" >&2; exit 1; } ;;
    fail)
      ((rc != 0)) || { echo "check-observability: accepted $2" >&2; exit 1; }
      if [[ -n "${3:-}" ]] && ! grep -qF -- "$3" <<<"$out"; then
        echo "check-observability: $2 failed without \"$3\":" >&2; echo "$out" >&2; exit 1
      fi ;;
  esac
}
# edit <file> <sed expression>: in-place edit that works with BSD and GNU sed.
edit() { sed -e "$2" "$1" >"$1.new" && mv "$1.new" "$1"; }

fresh
expect pass "the committed tree (with the drift check)"

# A generator that cannot run is a tool failure, never reported as drift.
fresh
SLOTH=false expect fail "a generator that cannot run" "tool failure, not drift"
if SLOTH=false "$script" 2>&1 | grep -qF "are stale"; then
  echo "check-observability: a generator failure was reported as stale files" >&2; exit 1
fi

export OBS_SKIP_DRIFT=1 OBS_SKIP_COLLECTOR=1

fresh
edit "$alerts/concord-jobs.yaml" 's/^  name: concord-jobs$/  name: concord-delivery/'
expect fail "two PrometheusRules with the same name" "PrometheusRule monitoring/concord-delivery is defined more than once"

fresh
edit "$alerts/concord-delivery.yaml" '/runbook_url: .*delivery-queue.md/d'
expect fail "an alert without runbook_url" "annotations.runbook_url is missing"

fresh
edit "$alerts/concord-delivery.yaml" 's#runbooks/webhook-dispatch.md#runbooks/no-such-runbook.md#'
expect fail "a runbook_url to a missing file" "no-such-runbook.md does not exist"

fresh
edit "$OBS_ROOT/docs/runbooks/service-down.md" '/^## Verification/d'
expect fail "a runbook without the standard sections" "lacks the sections Verification"

fresh
edit "$alerts/concord-delivery.yaml" 's/concord_outbox_dispatches_total{outcome="gave_up_exhausted"}/concord_outbox_dispatchez_total{outcome="gave_up_exhausted"}/'
expect fail "a metric the code does not export" "concord_outbox_dispatchez_total is not exported"

fresh
cat >>"$alerts/concord-smtp.yaml" <<'Y'
        - alert: ConcordSMTPSlow
          expr: sum(rate(concord_smtp_data_duration_seconds_bucket{le="0.3"}[5m])) < 1
          labels: {severity: warning, priority: P3}
          annotations:
            summary: s
            runbook_url: https://github.com/meghrazchi/concord/blob/main/docs/runbooks/smtp-submission.md
Y
expect fail "a histogram bucket the code does not export" 'concord_smtp_data_duration_seconds_bucket{le="0.3"}'

fresh
edit "$alerts/concord-delivery.yaml" 's/> 0.05/> 0.5/'
expect fail "an alert whose unit test no longer holds" "promtool test rules FAILED"

fresh
edit "$alerts/concord-smtp.yaml" 's/expr: sum(rate(concord_smtp_auth_total/expr: sum(rate(concord_smtp_auth_total[/'
expect fail "invalid PromQL" "invalid PromQL"

fresh
edit "$alerts/concord-availability.yaml" 's/probe="mcp"/probe="imap"/'
expect fail "a probe no Probe defines" 'probe_success{probe="imap"}: no Probe defines this probe'

unset OBS_SKIP_COLLECTOR
fresh
edit "$OBS_ROOT/deploy/observability/collector/testdata/overlay.yaml" 's/processors: \[attributes\/drop-pii, redaction\/values, transform\/redact-body\]/processors: [attributes\/drop-pii]/'
expect fail "a log pipeline without value redaction" "collector output still contains: jane.doe@example.com"

fresh
edit "$OBS_ROOT/deploy/observability/collector/gateway.yaml" 's/processors: \[memory_limiter, attributes\/drop-pii, redaction\/values, tail_sampling, batch\]/processors: [memory_limiter, tail_sampling, batch]/'
expect fail "a trace pipeline without redaction" "collector/gateway.yaml: the traces pipeline lacks redaction/values"

unset OBS_SKIP_DRIFT
fresh
edit "$OBS_ROOT/deploy/observability/rules/slo/concord-smtp.yaml" 's/sloth_window: 5m/sloth_window: 6m/'
expect fail "a hand-edited generated SLO rule file" "generated observability files are stale"

echo "test-check-observability: ok"
