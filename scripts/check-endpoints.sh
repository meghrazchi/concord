#!/usr/bin/env bash
# Checks that every in-cluster address one environment deploys names a
# Service that environment renders, on a port that Service serves. A
# consumer that points at a Service nobody deploys (a renamed release, a
# chart's new naming, a typo) fails here instead of failing silently in the
# cluster: a collector exporting into nothing, a canary analysis or KEDA
# trigger that never gets data, a Grafana datasource or vmalert notifier
# that cannot connect.
#
# Input: a directory with every manifest rendered for the environment
# (scripts/helm-lint.sh writes the app of apps, each Concord chart, each
# upstream platform chart and each kustomize Application), one file per
# Application named <namespace>@<name>.yaml; an object without
# metadata.namespace is in <namespace>.
#
# An address is any token <service>.<namespace>, <service>.<namespace>.svc or
# <service>.<namespace>.svc.cluster.local (with an optional trailing dot, a
# pod's hostname before it, a scheme and a port), where <namespace> is one
# the environment deploys to. Its port is the explicit one, else 80 for
# http:// and 443 for https://, else not checked.
#
# Services are those rendered, plus the ones operators create from the
# rendered custom resources (VictoriaMetrics: vmselect-<name>, vminsert-,
# vmstorage-, vmagent-, vmalert-, vmalertmanager-, vmsingle-, vmauth-;
# CloudNativePG: <name>-rw, -ro, -r) and the cluster's own
# (kubernetes.default, kube-dns.kube-system).
#
# A Service another change will deploy may be listed in an allowlist (one
# line per entry: <environment> <service>.<namespace> <reason>); an entry
# without a reason, or one the environment no longer needs (nothing names
# it, or the Service is now rendered), fails.
#
# Usage: scripts/check-endpoints.sh [--allow <file> --env <environment>] <dir>
# CHECK_ENDPOINTS_VERBOSE=1 lists every address checked.
set -euo pipefail
allow="" env=""
while (($#)); do
  case "$1" in
    --allow) allow="$2"; shift 2 ;;
    --env) env="$2"; shift 2 ;;
    *) break ;;
  esac
done
[[ -z "$allow" || -n "$env" ]] || { echo "check-endpoints: --allow needs --env" >&2; exit 2; }
dir="$(cd "${1:?usage: $0 [--allow <file> --env <environment>] <dir of rendered manifests>}" && pwd)"
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tool="$repo/scripts/hooks/tool.sh"
yq() { if [[ -n "${YQ:-}" ]]; then "$YQ" "$@"; else (cd "$repo" && "$tool" yq "$@"); fi; }

shopt -s nullglob
files=("$dir"/*@*.yaml)
((${#files[@]})) || { echo "check-endpoints: no <namespace>@<name>.yaml files in $dir" >&2; exit 2; }
work="$(mktemp -d)"; trap 'rm -rf "$work"' EXIT

# The namespace of an object: its own, else its file's.
ns='(.metadata.namespace // (filename | split("/") | .[-1] | split("@") | .[0]))'

# Namespaces of the environment: every file's, every rendered Namespace, and
# the cluster's own.
{
  for f in "${files[@]}"; do b="${f##*/}"; echo "${b%%@*}"; done
  yq -N 'select(.kind == "Namespace") | .metadata.name' "${files[@]}"
  printf '%s\n' default kube-system
} | grep -v '^$' | sort -u >"$work/namespaces"

# Services: "<namespace> <name> <port,port,...>".
{
  yq -N "select(.kind == \"Service\") | $ns + \" \" + .metadata.name + \" \" + ([.spec.ports[]?.port | tostring] | join(\",\"))" "${files[@]}"
  vm='select(.apiVersion == "operator.victoriametrics.com/v1beta1")'
  yq -N "$vm | select(.kind == \"VMCluster\") |
    ($ns + \" vmselect-\" + .metadata.name + \" \" + ((.spec.vmselect.port // \"8481\") | tostring)),
    ($ns + \" vminsert-\" + .metadata.name + \" \" + ((.spec.vminsert.port // \"8480\") | tostring)),
    ($ns + \" vmstorage-\" + .metadata.name + \" \" + ((.spec.vmstorage.port // \"8482\") | tostring) + \",8400,8401\")" "${files[@]}"
  for k in VMAgent:vmagent:8429 VMAlert:vmalert:8080 VMAlertmanager:vmalertmanager:9093 VMSingle:vmsingle:8429 VMAuth:vmauth:8427; do
    IFS=: read -r kind prefix port <<<"$k"
    yq -N "$vm | select(.kind == \"$kind\") | $ns + \" $prefix-\" + .metadata.name + \" \" + ((.spec.port // \"$port\") | tostring)" "${files[@]}"
  done
  yq -N "select(.apiVersion == \"postgresql.cnpg.io/v1\" and .kind == \"Cluster\") |
    ($ns + \" \" + .metadata.name + \"-rw 5432\"), ($ns + \" \" + .metadata.name + \"-ro 5432\"), ($ns + \" \" + .metadata.name + \"-r 5432\")" "${files[@]}"
  echo "default kubernetes 443"
  echo "kube-system kube-dns 53"
} | grep -v '^$' >"$work/services"

# This environment's allowlist entries: "<namespace> <service> <reason>".
: >"$work/allow"
if [[ -n "$allow" ]]; then
  awk -v env="$env" -v src="$allow" '
    /^[[:space:]]*(#|$)/ { next }
    NF < 3 { printf "check-endpoints: %s:%d: an entry needs <environment> <service>.<namespace> <reason>\n", src, FNR > "/dev/stderr"; bad = 1; next }
    $1 == env {
      n = split($2, a, "."); if (n != 2) { printf "check-endpoints: %s:%d: %s is not <service>.<namespace>\n", src, FNR, $2 > "/dev/stderr"; bad = 1; next }
      reason = $0; sub(/^[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+/, "", reason)
      print a[2], a[1], reason
    }
    END { exit bad }' "$allow" >"$work/allow"
fi

# Every dotted token of every line; awk keeps the addresses. A Certificate's
# dnsNames are names it claims, not addresses it connects to, so Certificates
# are skipped.
awk -v nsfile="$work/namespaces" -v svcfile="$work/services" -v allowfile="$work/allow" -v allowsrc="$allow" -v q="'" -v verbose="${CHECK_ENDPOINTS_VERBOSE:-}" '
  BEGIN {
    while ((getline l < nsfile) > 0) known[l] = 1
    while ((getline l < allowfile) > 0) { split(l, f, " "); allowed[f[1] " " f[2]] = 1 }
    while ((getline l < svcfile) > 0) {
      split(l, f, " "); key = f[1] " " f[2]
      ports[key] = (key in ports) ? ports[key] "," f[3] : f[3]
    }
    tokre = "(https?://)?[A-Za-z0-9_-]+(\\.[A-Za-z0-9_-]+)+\\.?(:[0-9]+)?"
    keyre = "(endpoint|url|address|addr|service|server|host)s?$"
  }
  FNR == 1 { kind = "" }
  /^---/ { kind = ""; next }
  /^kind: / { kind = $2 }
  kind == "Certificate" { next }
  {
    # The value of a "key: value" line, when the whole value is one token.
    value = ""; vkey = ""
    if (match($0, /^[[:space:]-]*"?[A-Za-z_.]+"?:[[:space:]]+/)) {
      vkey = substr($0, 1, RLENGTH); value = substr($0, RLENGTH + 1)
      gsub("[[:space:]\"" q ":-]", "", vkey); gsub("^[\"" q "]|[\"" q "][[:space:]]*$|[[:space:]]+$", "", value)
      vkey = tolower(vkey)
      # An OpenTelemetry Collector default: ${env:VAR:-<value>}.
      if (match(value, /^[$][{][^}]*:-/)) { value = substr(value, RLENGTH + 1); sub(/[}]$/, "", value) }
    }
    line = $0
    while (match(line, tokre)) {
      tok = substr(line, RSTART, RLENGTH); line = substr(line, RSTART + RLENGTH)
      bare = tok; sub(/^[._-]+/, "", bare)
      check(tok, (bare == value && vkey ~ keyre))
    }
  }
  function check(tok, asvalue,    addr, scheme, port, n, L, at, name, space, key, msg, file, svc) {
    file = FILENAME; sub(/.*\//, "", file); sub(/\.yaml$/, "", file)
    addr = tok; scheme = ""; port = ""
    if (match(tok, /^https?:\/\//)) { scheme = substr(tok, 1, RLENGTH - 3); tok = substr(tok, RLENGTH + 1) }
    if (match(tok, /:[0-9]+$/)) { port = substr(tok, RSTART + 1); tok = substr(tok, 1, RSTART - 1) }
    sub(/\.$/, "", tok); sub(/^[._-]+/, "", tok)
    n = split(tok, L, ".")
    at = 0; svc = 1
    if (n >= 2 && (L[n] in known)) { at = n; svc = 0 }
    else if (n >= 3 && L[n] == "svc" && (L[n-1] in known)) at = n - 1
    else if (n >= 5 && L[n] == "local" && L[n-1] == "cluster" && L[n-2] == "svc" && (L[n-3] in known)) at = n - 3
    if (at < 2) return
    # <service>.<namespace> alone is also a label, a cluster name, a key: it
    # counts as an address with a scheme or port, or as the whole value of
    # an endpoint, url, address, service, server or host key.
    if (!svc && scheme == "" && port == "" && !asvalue) return
    name = L[at - 1]; space = L[at]
    if (name !~ /^[a-z]([-a-z0-9]*[a-z0-9])?$/) return
    if (port == "" && scheme == "http") port = 80
    if (port == "" && scheme == "https") port = 443
    key = space " " name
    if (verbose != "") print "check-endpoints: " file ": " addr " -> " name "." space (port == "" ? "" : ":" port)
    if (!(key in ports) && (key in allowed)) { used[key] = 1; return }
    if (!(key in ports)) {
      msg = file ": " addr " names Service " name " in namespace " space ", which this environment does not render"
    } else if (port != "" && index("," ports[key] ",", "," port ",") == 0) {
      msg = file ": " addr " names port " port " of Service " name "." space ", which serves " ports[key]
    } else return
    if (!(msg in seen)) { seen[msg] = 1; print "check-endpoints: " msg; bad = 1 }
  }
  END {
    for (key in allowed) {
      split(key, f, " ")
      if (key in ports) { print "check-endpoints: " allowsrc ": " f[2] "." f[1] " is rendered now; remove its entry"; bad = 1 }
      else if (!(key in used)) { print "check-endpoints: " allowsrc ": nothing names " f[2] "." f[1] " any more; remove its entry"; bad = 1 }
    }
    exit bad
  }
' "${files[@]}" >&2
