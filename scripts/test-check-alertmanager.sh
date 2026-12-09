#!/usr/bin/env bash
# Tests scripts/check-alertmanager.sh against hand-written rendered manifests
# (amtool at the version scripts/hooks/tool.sh pins): a configuration that
# routes by priority and reads its receivers from a mounted ExternalSecret
# passes; a broken configuration, a misrouted priority, a lost Watchdog
# route, and a receiver file nobody writes or mounts each fail.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-alertmanager.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

setup() {
  rm -rf "$tmp/w"; mkdir -p "$tmp/w"
  cat >"$tmp/am.yaml" <<'Y'
time_intervals:
  - name: business-hours
    time_intervals:
      - weekdays: ["monday:friday"]
        times: [{start_time: "07:00", end_time: "17:00"}]
route:
  receiver: ticket
  routes:
    - {receiver: heartbeat, matchers: ['alertname="Watchdog"']}
    - {receiver: page-p1, matchers: ['priority="P1"']}
    - {receiver: ticket, matchers: ['priority="P2"'], mute_time_intervals: [business-hours], continue: true}
    - {receiver: page-p2, matchers: ['priority="P2"'], active_time_intervals: [business-hours]}
    - {receiver: ticket, matchers: ['priority="P3"']}
    - {receiver: page-p1, matchers: ['severity="critical"']}
receivers:
  - name: heartbeat
    webhook_configs: [{url_file: /etc/vm/secrets/receivers/heartbeat_url}]
  - name: page-p1
    webhook_configs: [{url_file: /etc/vm/secrets/receivers/pager_url}]
  - name: page-p2
    webhook_configs: [{url_file: /etc/vm/secrets/receivers/pager_url}]
  - name: ticket
    webhook_configs: [{url_file: /etc/vm/secrets/receivers/ticket_url}]
Y
  write
  cat >"$tmp/w/monitoring@secrets.yaml" <<'Y'
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: receivers
spec:
  target: {name: receivers}
  data:
    - {secretKey: heartbeat_url, remoteRef: {key: k, property: heartbeat_url}}
    - {secretKey: pager_url, remoteRef: {key: k, property: pager_url}}
    - {secretKey: ticket_url, remoteRef: {key: k, property: ticket_url}}
Y
}
# write renders the VMAlertmanager and its config Secret from $tmp/am.yaml.
write() {
  {
    printf 'apiVersion: operator.victoriametrics.com/v1beta1\nkind: VMAlertmanager\nmetadata:\n  name: vm\nspec:\n'
    printf '  configSecret: vm-config\n  secrets: [%s]\n---\n' "${mounts:-receivers}"
    printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: vm-config\ntype: Opaque\nstringData:\n  alertmanager.yaml: |\n'
    sed 's/^/    /' "$tmp/am.yaml"
  } >"$tmp/w/monitoring@victoria-metrics.yaml"
}
run() { "$script" "$tmp/w" >/dev/null 2>"$tmp/err"; }
pass() { run || { echo "check-alertmanager: rejected $1:" >&2; cat "$tmp/err" >&2; exit 1; }; }
fail() {
  local want="$1" what="$2"
  if run; then echo "check-alertmanager: accepted $what" >&2; exit 1; fi
  grep -qF -- "$want" "$tmp/err" || { echo "check-alertmanager: $what: expected '$want' in:" >&2; cat "$tmp/err" >&2; exit 1; }
}
edit() { sed -i.bak "$1" "$tmp/am.yaml" && rm -f "$tmp/am.yaml.bak"; write; }

setup; pass "routing by priority with mounted receivers"

setup; edit 's/receiver: page-p1, matchers: \[.priority="P1".\]/receiver: ticket, matchers: ['"'"'priority="P1"'"'"']/'
fail "reaches 'ticket', not 'page-p1'" "P1 opening a ticket"

setup; edit '/alertname="Watchdog"/d'
fail "{alertname=Watchdog severity=none} reaches 'ticket', not 'heartbeat'" "a lost Watchdog route"

setup; edit 's/receiver: ticket, matchers: \[.priority="P3".\]/receiver: nowhere, matchers: ['"'"'priority="P3"'"'"']/'
fail "amtool check-config failed" "a route to an undefined receiver"

setup; edit 's|receivers/ticket_url|receivers/tracker_url|'
fail "no ExternalSecret writes key tracker_url of Secret receivers" "a receiver file nobody writes"

setup; mounts=other; write
fail "which spec.secrets does not mount" "a receiver Secret not mounted"
unset mounts

setup; rm "$tmp/w/monitoring@victoria-metrics.yaml"; echo "kind: ConfigMap" >"$tmp/w/monitoring@victoria-metrics.yaml"
fail "no VMAlertmanager is rendered" "no Alertmanager at all"

echo "check-alertmanager: ok"
