#!/usr/bin/env bash
# Checks every Alertmanager one environment deploys (a VMAlertmanager object
# of the VictoriaMetrics operator and the Secret holding its configuration):
#
#  1. amtool accepts the configuration (amtool check-config);
#  2. alerts reach the receivers docs/OPERATIONS.md §1 names: the Watchdog the
#     heartbeat, P1 a page, P2 a page in business hours and a ticket outside
#     them, P3 a ticket; without a priority, critical pages and anything else
#     opens a ticket;
#  3. every file a receiver reads (url_file, *_file under /etc/vm/secrets)
#     is a key of a Secret the Alertmanager mounts (spec.secrets) and that an
#     ExternalSecret of the environment writes, so a receiver can never point
#     at a file nobody provides.
#
# Input: the directory scripts/helm-lint.sh renders an environment into
# (<namespace>@<name>.yaml files; scripts/check-endpoints.sh).
# Usage: scripts/check-alertmanager.sh <dir>
set -euo pipefail
dir="$(cd "${1:?usage: $0 <dir of rendered manifests>}" && pwd)"
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tool="$repo/scripts/hooks/tool.sh"
yq() { if [[ -n "${YQ:-}" ]]; then "$YQ" "$@"; else (cd "$repo" && "$tool" yq "$@"); fi; }
amtool() { if [[ -n "${AMTOOL:-}" ]]; then "$AMTOOL" "$@"; else (cd "$repo" && "$tool" amtool "$@"); fi; }

shopt -s nullglob
files=("$dir"/*@*.yaml)
((${#files[@]})) || { echo "check-alertmanager: no <namespace>@<name>.yaml files in $dir" >&2; exit 2; }
work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT
status=0
fail() { echo "check-alertmanager: $*" >&2; status=1; }

# Receiver each label set must reach (amtool config routes test, in order).
routes=(
  "heartbeat|alertname=Watchdog severity=none"
  "page-p1|alertname=X priority=P1 severity=critical"
  "ticket,page-p2|alertname=X priority=P2 severity=critical"
  "ticket,page-p2|alertname=X priority=P2 severity=warning"
  "ticket|alertname=X priority=P3 severity=warning"
  "page-p1|alertname=X severity=critical"
  "ticket|alertname=X severity=warning"
)

# The keys every ExternalSecret of the environment writes: "<secret> <key>".
yq -N 'select(.kind == "ExternalSecret") | (.spec.target.name // .metadata.name) as $s
  | ((.spec.data[]?.secretKey), (.spec.target.template.data // {} | keys | .[])) | $s + " " + .' \
  "${files[@]}" | sort -u >"$work/keys"

found=0
while IFS=$'\t' read -r name secret mounts; do
  [[ -n "$name" ]] || continue
  found=1
  cfg="$work/$name.yaml"
  yq "select(.kind == \"Secret\" and .metadata.name == \"$secret\")
    | (.stringData[\"alertmanager.yaml\"] // (.data[\"alertmanager.yaml\"] | @base64d) // \"\")" "${files[@]}" >"$cfg"
  if [[ ! -s "$cfg" || "$(cat "$cfg")" == "" ]]; then
    fail "VMAlertmanager $name: configuration Secret $secret (key alertmanager.yaml) is not rendered"; continue
  fi
  amtool check-config "$cfg" >"$work/out" 2>&1 || { fail "VMAlertmanager $name: amtool check-config failed"; cat "$work/out" >&2; }
  for r in "${routes[@]}"; do
    want="${r%%|*}"
    read -r -a labels <<<"${r#*|}"
    got="$(amtool config routes test --config.file="$cfg" "${labels[@]}" 2>/dev/null | tail -n1)"
    [[ "$got" == "$want" ]] || fail "VMAlertmanager $name: {${r#*|}} reaches '$got', not '$want'"
  done
  # Receiver files: /etc/vm/secrets/<secret>/<key>.
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    if [[ "$path" != /etc/vm/secrets/*/* ]]; then
      fail "VMAlertmanager $name: receiver file $path is not under /etc/vm/secrets/<secret>/"; continue
    fi
    rest="${path#/etc/vm/secrets/}"; s="${rest%%/*}"; k="${rest#*/}"
    [[ " $mounts " == *" $s "* ]] || fail "VMAlertmanager $name: receiver file $path is in Secret $s, which spec.secrets does not mount"
    grep -qxF "$s $k" "$work/keys" || fail "VMAlertmanager $name: receiver file $path: no ExternalSecret writes key $k of Secret $s"
  done < <(yq -N '.. | select(tag == "!!map") | to_entries | .[] | select(.key | test("_file$")) | .value' "$cfg")
done < <(yq -N 'select(.apiVersion == "operator.victoriametrics.com/v1beta1" and .kind == "VMAlertmanager")
    | [.metadata.name, (.spec.configSecret // ("vmalertmanager-" + .metadata.name)), ((.spec.secrets // []) | join(" "))] | @tsv' "${files[@]}")

((found)) || fail "no VMAlertmanager is rendered: alerts would go nowhere"
exit "$status"
