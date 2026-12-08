#!/usr/bin/env bash
# Checks observability-as-code in deploy/observability (ADR-024), the same way
# in `make lint`, preflight and CI:
#   1. the rule tools' own Go tests pass (deploy/observability/tools);
#   2. the generated files are current: Sloth's PrometheusRules in rules/slo
#      and the Grafana dashboards (drift check, like buf and sqlc output);
#   3. rulecheck: every alert has severity, priority, summary and a
#      runbook_url to an existing docs/runbooks/*.md with the standard
#      sections; every metric a rule or dashboard reads is exported by the Go
#      code (or recorded by a rule, or allow-listed in external-metrics.txt);
#      every histogram bucket a rule selects exists;
#      every probe_* selector names a job and probe the Probes define;
#   4. promtool check rules and promtool test rules (tests/*.yaml);
#   5. the OpenTelemetry Collector configs validate, and the agent's log
#      pipeline really redacts addresses, keys and tokens (collector/testdata).
#
# Usage: scripts/check-observability.sh [--generate]
#   --generate  rewrite rules/slo and dashboards instead of checking them
# Environment (script tests point these at a copy):
#   OBS_ROOT       tree that holds deploy/observability and docs/runbooks (default: this repository)
#   OBS_CODE_DIRS  comma-separated Go source directories (default: $OBS_ROOT/{internal,cmd,pkg})
#   OBS_BUCKETS_FILE Go file declaring the central histogram buckets
#                  (default: $OBS_ROOT/internal/platform/telemetry/views.go)
#   OBS_SKIP_UNIT  set to 1 to skip step 1
#   OBS_SKIP_DRIFT set to 1 to skip step 2
#   OBS_SKIP_COLLECTOR set to 1 to skip step 5
#   SLOTH          Sloth command (default: pinned `go run`, as in the Makefile)
set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root="${OBS_ROOT:-$repo}"
root="$(cd "$root" && pwd)"
obs="$root/deploy/observability"
tools="$repo/deploy/observability/tools"
code="${OBS_CODE_DIRS:-$root/internal,$root/cmd,$root/pkg}"
buckets="${OBS_BUCKETS_FILE:-$root/internal/platform/telemetry/views.go}"
read -r -a sloth <<<"${SLOTH:-go run github.com/slok/sloth/cmd/sloth@v0.16.0}"

generate=false
for a in "$@"; do
  case "$a" in
    --generate) generate=true ;;
    *) echo "usage: $0 [--generate]" >&2; exit 2 ;;
  esac
done

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# gen <slo-out> <dashboards-out>
gen() {
  # Chained with &&: called from step (inside `if !`), set -e is off, so a
  # failing command would otherwise be ignored.
  mkdir -p "$1" "$2" \
    && "${sloth[@]}" generate --no-log -i "$obs/slos" -o "$1" \
    && go -C "$tools" run ./cmd/dashboards -out "$2"
}

if $generate; then
  rm -f "$obs"/rules/slo/*.yaml
  gen "$obs/rules/slo" "$obs/dashboards" || { echo "!! generation failed; restore the deleted files with: git checkout -- deploy/observability/rules/slo" >&2; exit 1; }
  exit 0
fi

failed=()
step() {
  local name="$1"; shift
  echo ">> observability: $name"
  if ! "$@"; then failed+=("$name"); echo "!! observability: $name FAILED" >&2; fi
}

if [[ "${OBS_SKIP_UNIT:-}" != 1 ]]; then
  step "rule tools tests" sh -c 'go -C "$1" vet ./... && go -C "$1" test -count=1 ./...' _ "$tools"
fi

if [[ "${OBS_SKIP_DRIFT:-}" != 1 ]]; then
  drift() {
    # A generator that cannot run (no network to fetch it, a build error)
    # is reported as that, not as stale files.
    if ! gen "$work/slo" "$work/dashboards" >/dev/null; then
      echo "could not run the SLO or dashboard generator (error above); this is a tool failure, not drift" >&2
      return 1
    fi
    local ok=0
    diff -ru "$work/slo" "$obs/rules/slo" || ok=1
    diff -ru "$work/dashboards" "$obs/dashboards" || ok=1
    if ((ok)); then echo "generated observability files are stale: run make observability and commit the result" >&2; fi
    return "$ok"
  }
  step "generated SLO rules and dashboards are current" drift
fi

# Kubernetes applies each PrometheusRule by namespace and name: two files
# with the same name replace each other in the cluster, and only one set of
# alerts runs (the SMTP alerts and SMTP SLO rules once shared a name).
unique_rule_names() {
  local dups
  dups="$(find "$obs/rules" -name '*.yaml' -exec awk '
    /^---/ { kind = ""; meta = 0; next }
    /^kind: PrometheusRule/ { kind = 1 }
    /^metadata:/ { meta = 1; next }
    /^[^ ]/ { meta = 0 }
    meta && /^  namespace:/ { ns = $2 }
    meta && /^  name:/ { name = $2 }
    kind && name != "" { print (ns == "" ? "default" : ns) "/" name "\t" FILENAME; kind = ""; name = "" }
  ' {} + | sort)"
  local names
  names="$(cut -f1 <<<"$dups" | uniq -d)"
  [[ -z "$names" ]] && return 0
  while IFS= read -r n; do
    echo "PrometheusRule $n is defined more than once: $(grep -F "$n"$'\t' <<<"$dups" | cut -f2 | tr '\n' ' ')" >&2
  done <<<"$names"
  return 1
}
step "PrometheusRule names are unique" unique_rule_names

plain="$work/plain"
step "rulecheck (runbooks, labels, metric names)" go -C "$tools" run ./cmd/rulecheck \
  -rules "$obs/rules" -runbooks "$root/docs/runbooks" -code "$code" \
  -external "$obs/external-metrics.txt" -buckets "$buckets" -dashboards "$obs/dashboards" \
  -probes "$obs/probes/probes.yaml" -out "$plain/rules"

promtool() { go -C "$tools" tool promtool "$@"; }
if [[ -d "$plain/rules" ]]; then
  rule_files=()
  while IFS= read -r f; do rule_files+=("$f"); done < <(find "$plain/rules" -name '*.yaml' | sort)
  step "promtool check rules" promtool check rules "${rule_files[@]}"
  mkdir -p "$plain/tests"
  test_files=()
  for f in "$obs"/tests/*.yaml; do
    [[ -e "$f" ]] || continue
    cp "$f" "$plain/tests/" && test_files+=("$plain/tests/$(basename "$f")")
  done
  if ((${#test_files[@]} == 0)); then
    echo "no promtool tests in $obs/tests" >&2; failed+=("promtool test rules")
  else
    step "promtool test rules" promtool test rules "${test_files[@]}"
  fi
fi

otelcol() { (cd "$repo" && scripts/hooks/tool.sh otelcol "$@"); }
# pipeline_processors <file> <pipeline>: the processors of a pipeline, one
# per line (the configs keep each list on one line).
pipeline_processors() {
  awk -v p="    $2:" '$0 == p {f = 1; next} f && /^      processors: \[/ {sub(/.*\[/, ""); sub(/\].*/, ""); gsub(/, */, "\n"); print; exit}' "$1"
}
collector_validate() {
  local c="$obs/collector" f p bad=0 want
  # Every trace and log pipeline that leaves a pod redacts.
  for f in agent gateway; do
    for p in traces logs; do
      for want in attributes/drop-pii redaction/values; do
        pipeline_processors "$c/$f.yaml" "$p" | grep -qx "$want" ||
          { echo "collector/$f.yaml: the $p pipeline lacks $want" >&2; bad=1; }
      done
    done
  done
  # The redaction test runs the agent's own log processors (minus the ones
  # that need a cluster or only batch).
  if [[ "$(pipeline_processors "$c/agent.yaml" logs | grep -vxE 'memory_limiter|k8s_attributes|batch')" != \
    "$(pipeline_processors "$c/testdata/overlay.yaml" logs)" ]]; then
    echo "collector/testdata/overlay.yaml: the logs processors differ from agent.yaml's" >&2; bad=1
  fi
  ((bad == 0)) || return 1
  K8S_NODE_NAME=validate otelcol validate --config="$c/agent.yaml" --config="$c/pii.yaml" &&
    otelcol validate --config="$c/gateway.yaml" --config="$c/pii.yaml"
}
# Runs the agent's log pipeline on testdata/pod.log (at a kubelet log path)
# and checks what reaches the exporter.
collector_redacts() {
  local c="$obs/collector" logs="$work/collector/var/log/pods/concord_concord-core-7d9f_0a1b2c3d-0000-4000-8000-000000000001/concord-core"
  local out="$work/collector/out.json" pid i bad=0
  mkdir -p "$logs" && cp "$c/testdata/pod.log" "$logs/0.log"
  FIXTURE="$logs/0.log" OUT="$out" K8S_NODE_NAME=test otelcol \
    --config="$c/agent.yaml" --config="$c/pii.yaml" --config="$c/testdata/overlay.yaml" >"$work/collector/run.log" 2>&1 &
  pid=$!
  for ((i = 0; i < 60; i++)); do
    [[ -s "$out" ]] && grep -q 'delivery to' "$out" && break
    sleep 0.5
  done
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  if [[ ! -s "$out" ]]; then
    echo "the collector wrote nothing; its log:" >&2; tail -20 "$work/collector/run.log" >&2; return 1
  fi
  # Must never reach a backend.
  for s in jane.doe@example.com bob@example.org concord_live_abcdefghijkl_fakefakefakefake \
    fake-token-for-tests 'Quarterly numbers' '"key":"subject"'; do
    if grep -qF -- "$s" "$out"; then echo "collector output still contains: $s" >&2; bad=1; fi
  done
  # Platform data the redaction must keep.
  for s in '"stringValue":"192.0.2.10"' '"stringValue":"egress ip listed on a dns blocklist"' '"stringValue":"org_123"'; do
    if ! grep -qF -- "$s" "$out"; then echo "collector output lost: $s" >&2; bad=1; fi
  done
  return "$bad"
}
if [[ "${OBS_SKIP_COLLECTOR:-}" != 1 ]]; then
  step "collector configs validate" collector_validate
  step "collector redacts PII" collector_redacts
fi

if ((${#failed[@]})); then
  printf '!! observability check failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
echo ">> observability: all checks passed"
