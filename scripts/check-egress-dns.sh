#!/usr/bin/env bash
# Cross-checks the egress inventories against the platform DNS and the
# infrastructure, so that a sending IP can never miss its PTR, its forward A
# record or its place in SPF (docs/DNS.md, docs/DELIVERABILITY.md section 1:
# PTR <-> A <-> EHLO for every egress IP).
#
# For every environment of deploy/dns/platform.json:
#   - deploy/infra/envs/<env> exists and allocates its Floating IPs (one PTR
#     each, named by the inventory hostname, which is also the EHLO name) from
#     the same inventory file that DNS publishes;
#   - every inventory IP has exactly that A record (and nothing else) at its
#     hostname, inside the zone;
#   - every IP that is not retired is inside the environment's SPF record
#     spf[.<env label>].<zone> (includes inside the zone are followed), which
#     ends in -all, and the apex SPF includes spf.<zone>;
#   - no hostname or IP is listed twice, and no reserved (allocated but not
#     yet sending) hostname is also in the inventory.
# Also: the _mta-sts id equals the id the edge computes for the platform's
# MX hosts and mode (internal/core/domain/mtasts.go). With --no-placeholders
# (the dns.yml push job) documentation addresses and an .example zone fail.
#
# The DNS side is DNSControl's own output (print-ir), not a re-reading of
# dnsconfig.js; the PTR side is the mail module, whose tofu tests prove one
# hcloud_rdns per inventory host (scripts/check-infra.sh).
#
# Usage: scripts/check-egress-dns.sh [--ir FILE] [--platform FILE]
#          [--dns-dir DIR] [--infra-dir DIR] [--no-placeholders]
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ir="" platform="" dns_dir="$root/deploy/dns" infra_dir="$root/deploy/infra" placeholders=true
while (($#)); do
  case "$1" in
    --ir) ir="$2"; shift 2 ;;
    --platform) platform="$2"; shift 2 ;;
    --dns-dir) dns_dir="$2"; shift 2 ;;
    --infra-dir) infra_dir="$2"; shift 2 ;;
    --no-placeholders) placeholders=false; shift ;;
    *) echo "usage: $0 [--ir FILE] [--platform FILE] [--dns-dir DIR] [--infra-dir DIR] [--no-placeholders]" >&2; exit 2 ;;
  esac
done
platform="${platform:-$dns_dir/platform.json}"

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
if [[ -z "$ir" ]]; then
  ir="$tmp/ir.json"
  # dnscontrol reads only below the working directory: run it from the root.
  (cd "$root" && scripts/hooks/tool.sh dnscontrol print-ir --config "$dns_dir/dnsconfig.js" \
    -v "platform=$platform" --out "$ir" >/dev/null)
fi

bad=0
fail() { echo "check-egress-dns: $*" >&2; bad=1; }
# abspath resolves a path relative to a directory (the file must exist).
abspath() { (cd "$1" && cd "$(dirname "$2")" && echo "$(pwd -P)/$(basename "$2")"); }

zone="$(jq -r '.zone' "$platform")"
# Records of the zone as "type name value" lines, TXT strings joined.
jq -r --arg z "$zone" '.domains[] | select(.name == $z) | .records[]
  | [.type, .name, (if .type == "TXT" then (.rdata | ltrimstr("\"") | rtrimstr("\"") | gsub("\" \""; "")) else .rdata end)]
  | @tsv' "$ir" > "$tmp/records"
[[ -s "$tmp/records" ]] || { echo "check-egress-dns: no records for zone $zone in $ir" >&2; exit 1; }

# label <fqdn>: the name inside the zone, or nothing when it is outside.
label() {
  local h="${1%.}"; h="$(tr '[:upper:]' '[:lower:]' <<<"$h")"
  if [[ "$h" == "$zone" ]]; then echo "@"; elif [[ "$h" == *".$zone" ]]; then echo "${h%".$zone"}"; fi
}
values() { awk -F'\t' -v t="$1" -v n="$2" '$1 == t && $2 == n {print $3}' "$tmp/records"; }

# ip4 <a.b.c.d> -> integer; in_cidr <ip> <net[/len]>.
ip4() { local IFS=.; read -r a b c d <<<"$1"; echo $(((a << 24) + (b << 16) + (c << 8) + d)); }
in_cidr() {
  local ip="$1" net="${2%/*}" len=32
  [[ "$2" == */* ]] && len="${2#*/}"
  if [[ "$ip" == *:* || "$net" == *:* ]]; then
    # IPv6 egress is out of scope in v1 (ADR-029): exact match only.
    [[ "$ip" == "$net" ]]; return
  fi
  local mask=$(((0xffffffff << (32 - len)) & 0xffffffff))
  (( ($(ip4 "$ip") & mask) == ($(ip4 "$net") & mask) ))
}
# spf_terms <label>: ip4/ip6 terms of the SPF record at label, following
# include: inside the zone (at most 10 levels).
spf_terms() {
  local at="$1" depth="${2:-0}" rec term
  ((depth <= 10)) || { fail "SPF include loop at $at"; return; }
  rec="$(values TXT "$at" | grep -i '^v=spf1 ' || true)"
  if [[ -z "$rec" ]]; then fail "no SPF record at $at.$zone"; return; fi
  if (($(wc -l <<<"$rec") > 1)); then fail "several SPF records at $at.$zone"; return; fi
  [[ "$rec" == *" -all" ]] || fail "SPF at $at.$zone does not end in -all: $rec"
  for term in $rec; do
    case "$term" in
      ip4:* | ip6:*) echo "${term#*:}" ;;
      include:*)
        local l; l="$(label "${term#include:}")"
        if [[ -n "$l" ]]; then spf_terms "$l" $((depth + 1)); fi ;;
    esac
  done
}

# The apex SPF of platform mail includes the record customers include.
grep -qi "include:spf.$zone\( \|$\)" <<<"$(values TXT @)" || fail "the SPF record at $zone does not include spf.$zone"

infra_envs=()
for d in "$infra_dir"/envs/*/; do [[ -d "$d" ]] && infra_envs+=("$(basename "$d")"); done

# Fields are separated by US (0x1f), not a tab: read collapses empty
# whitespace-separated fields, and prod's label is empty.
while IFS=$'\x1f' read -r env env_label inv_rel; do
  inv="$(abspath "$dns_dir" "$inv_rel" 2>/dev/null)" || { fail "$env: inventory $inv_rel (deploy/dns) does not exist"; continue; }
  [[ -f "$inv" ]] || { fail "$env: inventory $inv_rel (deploy/dns) does not exist"; continue; }

  # Infrastructure of the environment: same inventory, reserved hosts apart.
  vars="$infra_dir/envs/$env/egress.auto.tfvars.json"
  if [[ ! -f "$vars" ]]; then
    fail "$env: DNS publishes it but $vars does not exist, so its egress IPs have no PTR"
  else
    infra_inv_rel="$(jq -r '.egress_inventory_file // empty' "$vars")"
    infra_inv="$(abspath "$(dirname "$vars")" "$infra_inv_rel" 2>/dev/null || true)"
    [[ -n "$infra_inv" && "$infra_inv" == "$inv" ]] \
      || fail "$env: deploy/infra allocates from '${infra_inv_rel:-nothing}' but DNS publishes $inv_rel; both must name one inventory"
    while IFS= read -r h; do
      [[ -n "$h" ]] || continue
      jq -e --arg h "$h" 'any(.ips[]; (.hostname | ascii_downcase | rtrimstr(".")) == ($h | ascii_downcase | rtrimstr(".")))' "$inv" >/dev/null \
        && fail "$env: $h is both reserved (egress_reserved) and in the inventory; remove it from egress_reserved"
    done < <(jq -r '.egress_reserved // [] | .[]' "$vars")
  fi

  # Duplicates.
  dups="$(jq -r '.ips[].hostname | ascii_downcase | rtrimstr(".")' "$inv" | sort | uniq -d)"
  [[ -z "$dups" ]] || fail "$env: hostname listed twice in $inv_rel: $(tr '\n' ' ' <<<"$dups")"
  dups="$(jq -r '.ips[].ip' "$inv" | sort | uniq -d)"
  [[ -z "$dups" ]] || fail "$env: IP listed twice in $inv_rel: $(tr '\n' ' ' <<<"$dups")"

  spf_at="spf"; [[ -n "$env_label" ]] && spf_at="spf.$env_label"
  # Not in a command substitution: a failure inside must reach $bad.
  spf_terms "$spf_at" > "$tmp/terms"
  terms="$(cat "$tmp/terms")"
  while IFS=$'\t' read -r ip host status; do
    l="$(label "$host")"
    if [[ -z "$l" ]]; then fail "$env: $host ($ip) is outside the zone $zone; its A record and PTR must be ours"; continue; fi
    a="$(values A "$l"; values AAAA "$l"; values CNAME "$l")"
    if ! grep -qxF "$ip" <<<"$a"; then
      fail "$env: $ip has no forward record $host -> $ip (PTR <-> A must match)"
    elif [[ "$(grep -cv '^$' <<<"$a")" -gt 1 ]]; then
      fail "$env: $host has other records besides $ip: $(tr '\n' ' ' <<<"$a")"
    fi
    [[ "$status" == retired ]] && continue
    covered=false
    while IFS= read -r t; do
      [[ -n "$t" ]] && in_cidr "$ip" "$t" && { covered=true; break; }
    done <<<"$terms"
    $covered || fail "$env: $ip ($host, $status) is not in the SPF record $spf_at.$zone"
  done < <(jq -r '.ips[] | [.ip, .hostname, (.status // "warming")] | @tsv' "$inv")
done < <(jq -r '.environments | to_entries[] | [.key, (.value.label // ""), .value.inventory] | join("\u001f")' "$platform")

for env in ${infra_envs[@]+"${infra_envs[@]}"}; do
  jq -e --arg e "$env" '.environments | has($e)' "$platform" >/dev/null \
    || fail "$env: deploy/infra/envs/$env exists but deploy/dns has no environment $env, so its egress IPs have no A or SPF"
done

# MTA-STS: the id the edge serves for the platform zone (prod MX hosts in
# priority order, the mode in platform.json; max_age as in mtasts.go).
mode="$(jq -r '.mta_sts_mode' "$platform")"
case "$mode" in
  testing) max_age=86400 ;;
  enforce) max_age=1209600 ;;
  *) fail "mta_sts_mode must be testing or enforce, not $mode"; max_age=0 ;;
esac
policy="version: STSv1"$'\r\n'"mode: $mode"$'\r\n'
while IFS= read -r mx; do policy+="mx: $mx.$zone"$'\r\n'; done < <(
  jq -r '.environments.prod.mail_nodes | to_entries | sort_by(.value.mx_priority) | .[].key' "$platform")
policy+="max_age: $max_age"$'\r\n'
want="$(printf '%s' "$policy" | shasum -a 256 | cut -c1-20)"
got="$(values TXT _mta-sts)"
[[ "$got" == "v=STSv1; id=$want" ]] || fail "_mta-sts.$zone is '$got', the edge's policy id is $want (mode $mode)"

if ! $placeholders; then
  [[ "$zone" == *.example ]] && fail "the zone is the placeholder $zone; pass the real platform file (-v platform=...)"
  ph="$(awk -F'\t' '($1 == "A" || $1 == "AAAA") && ($3 ~ /^(192\.0\.2|198\.51\.100|203\.0\.113)\./ || tolower($3) ~ /^2001:db8:/) {print $2 "=" $3}' "$tmp/records")"
  [[ -z "$ph" ]] || fail "documentation (placeholder) addresses in the zone: $(tr '\n' ' ' <<<"$ph")"
fi

if ((bad)); then exit 1; fi
echo "check-egress-dns: $(jq '[.environments[]] | length' "$platform") environment(s): every egress IP has its PTR source, A record and SPF entry"
