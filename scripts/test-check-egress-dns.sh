#!/usr/bin/env bash
# Tests scripts/check-egress-dns.sh against hand-written DNSControl IR, so it
# needs neither dnscontrol nor tofu: a consistent setup passes, and each way
# an egress IP can lose its A record, PTR source or SPF entry fails.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-egress-dns.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# The policy id the edge computes for mx1/mx2.zone.test in mode testing.
sts_id="$(printf 'version: STSv1\r\nmode: testing\r\nmx: mx1.zone.test\r\nmx: mx2.zone.test\r\nmax_age: 86400\r\n' | shasum -a 256 | cut -c1-20)"

# setup writes a consistent world: one prod environment with three IPs.
setup() {
  rm -rf "$tmp/w"; mkdir -p "$tmp/w/dns" "$tmp/w/kumo" "$tmp/w/infra/envs/prod"
  cat > "$tmp/w/dns/platform.json" <<J
{"zone": "zone.test", "mta_sts_mode": "testing",
 "environments": {"prod": {"label": "", "inventory": "../kumo/inv.json",
   "mail_nodes": {"mx2": {"mx_priority": 20}, "mx1": {"mx_priority": 10}}}}}
J
  cat > "$tmp/w/kumo/inv.json" <<'J'
{"ips": [
  {"ip": "192.0.2.10", "pool": "tx", "hostname": "tx1.mail.zone.test", "status": "active"},
  {"ip": "192.0.2.11", "pool": "mkt", "hostname": "mkt1.mail.zone.test."},
  {"ip": "192.0.2.99", "pool": "tx", "hostname": "old.mail.zone.test", "status": "retired"}]}
J
  echo '{"egress_inventory_file": "../../../kumo/inv.json", "egress_reserved": ["tx9.mail.zone.test"]}' \
    > "$tmp/w/infra/envs/prod/egress.auto.tfvars.json"
  cat > "$tmp/w/records" <<R
TXT	@	v=spf1 include:spf.zone.test -all
TXT	spf	v=spf1 ip4:192.0.2.10 include:spf-mkt.zone.test -all
TXT	spf-mkt	v=spf1 ip4:192.0.2.8/30 -all
A	tx1.mail	192.0.2.10
A	mkt1.mail	192.0.2.11
A	old.mail	192.0.2.99
TXT	_mta-sts	v=STSv1; id=$sts_id
A	mx1	203.0.113.10
R
}
# ir converts the records file ("type<TAB>name<TAB>value") into print-ir JSON;
# TXT values are quoted, and split in two strings to exercise the joining.
ir() {
  jq -R -s '{domains: [{name: "zone.test", records: [split("\n")[] | select(. != "") | split("\t")
    | {type: .[0], name: .[1], rdata: (if .[0] == "TXT" then "\"" + .[2][0:10] + "\" \"" + .[2][10:] + "\"" else .[2] end)}]}]}' \
    "$tmp/w/records" > "$tmp/w/ir.json"
}
run() { ir; "$script" --ir "$tmp/w/ir.json" --dns-dir "$tmp/w/dns" --infra-dir "$tmp/w/infra" "$@" >/dev/null 2>"$tmp/err"; }
pass() { run "${@:2}" || { echo "check-egress-dns: rejected $1:" >&2; cat "$tmp/err" >&2; exit 1; }; }
fail() {
  local want="$1" what="$2"; shift 2
  if run "$@"; then echo "check-egress-dns: accepted $what" >&2; exit 1; fi
  grep -qF -- "$want" "$tmp/err" || { echo "check-egress-dns: $what: expected '$want' in:" >&2; cat "$tmp/err" >&2; exit 1; }
}
edit_records() { sed -i.bak "$1" "$tmp/w/records"; }
edit_json() { jq "$2" "$1" > "$1.new" && mv "$1.new" "$1"; }

setup; pass "a consistent zone (CIDR and include in SPF, retired IP outside it)"

setup; edit_records '/^A	mkt1.mail/d'
fail "192.0.2.11 has no forward record" "an IP without its A record"

setup; edit_records 's/^A	tx1.mail	192.0.2.10/A	tx1.mail	192.0.2.12/'
fail "192.0.2.10 has no forward record" "an A record with another address"

setup; printf 'A\ttx1.mail\t198.51.100.7\n' >> "$tmp/w/records"
fail "tx1.mail.zone.test has other records" "a hostname with a second address"

setup; edit_records 's#ip4:192.0.2.8/30#ip4:192.0.2.12/30#'
fail "192.0.2.11 (mkt1.mail.zone.test., warming) is not in the SPF record spf.zone.test" "an IP outside SPF"

setup; edit_records 's#^TXT	spf	v=spf1 ip4:192.0.2.10 include:spf-mkt.zone.test -all#TXT	spf	v=spf1 ip4:192.0.2.10 include:spf-mkt.zone.test ~all#'
fail "does not end in -all" "a soft-fail SPF record"

setup; printf 'TXT\tspf\tv=spf1 ip4:192.0.2.0/24 -all\n' >> "$tmp/w/records"
fail "several SPF records at spf.zone.test" "two SPF records"

setup; edit_records 's#include:spf.zone.test#include:other.test#'
fail "does not include spf.zone.test" "an apex SPF without the platform include"

setup; rm "$tmp/w/infra/envs/prod/egress.auto.tfvars.json"
fail "its egress IPs have no PTR" "an environment without infrastructure"

setup; cp "$tmp/w/kumo/inv.json" "$tmp/w/kumo/other.json"
edit_json "$tmp/w/infra/envs/prod/egress.auto.tfvars.json" '.egress_inventory_file = "../../../kumo/other.json"'
fail "both must name one inventory" "infrastructure allocating from another inventory"

setup; mkdir -p "$tmp/w/infra/envs/staging"
fail "deploy/dns has no environment staging" "infrastructure without DNS"

setup; edit_json "$tmp/w/infra/envs/prod/egress.auto.tfvars.json" '.egress_reserved = ["TX1.mail.zone.test"]'
fail "is both reserved" "a reserved hostname that is already in the inventory"

setup; edit_json "$tmp/w/kumo/inv.json" '.ips += [{"ip": "192.0.2.10", "pool": "tx", "hostname": "tx3.mail.zone.test"}]'
printf 'A\ttx3.mail\t192.0.2.10\n' >> "$tmp/w/records"
fail "IP listed twice" "a duplicate IP"

setup; edit_json "$tmp/w/kumo/inv.json" '.ips += [{"ip": "192.0.2.9", "pool": "tx", "hostname": "tx1.mail.elsewhere.test"}]'
fail "is outside the zone zone.test" "a hostname outside the zone"

setup; edit_records 's/^TXT	_mta-sts	.*/TXT	_mta-sts	v=STSv1; id=0000/'
fail "the edge's policy id is $sts_id" "a stale MTA-STS id"

setup; fail "(placeholder) addresses" "documentation addresses with --no-placeholders" --no-placeholders
setup; edit_records 's/203\.0\.113\./100.64.1./; s/192\.0\.2\./100.64.0./g'
sed -i.bak 's/192\.0\.2\./100.64.0./g' "$tmp/w/kumo/inv.json"
pass "real addresses with --no-placeholders" --no-placeholders
