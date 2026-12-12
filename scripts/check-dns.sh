#!/usr/bin/env bash
# Offline checks of deploy/dns, the same in preflight and dns.yml:
# `dnscontrol check` (syntax and record validation, no credentials) and the
# egress cross-check against the inventories and deploy/infra
# (scripts/check-egress-dns.sh). Extra arguments go to the cross-check, for
# example --no-placeholders before a push.
# DNS_PLATFORM_FILE replaces deploy/dns/platform.json (a path inside the
# repository: dnscontrol reads nothing outside it; *.live.json is ignored by Git).
# Usage: scripts/check-dns.sh [check-egress-dns options]
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root" # dnscontrol reads files only below its working directory
vars=()
if [[ -n "${DNS_PLATFORM_FILE:-}" ]]; then
  DNS_PLATFORM_FILE="$(cd "$(dirname "$DNS_PLATFORM_FILE")" && pwd)/$(basename "$DNS_PLATFORM_FILE")"
  vars=(-v "platform=$DNS_PLATFORM_FILE")
fi
# The Mail Core writes the DKIM keys of CNAME-delegated domains below _dk
# (docs/DNS.md); DNSControl deletes every record it does not know unless it
# is told to ignore them.
grep -q 'IGNORE("\*\._dk", "TXT")' deploy/dns/dnsconfig.js \
  || { echo "deploy/dns/dnsconfig.js must IGNORE(\"*._dk\", \"TXT\"): DNSControl would delete the DKIM keys the Mail Core publishes there" >&2; exit 1; }
scripts/hooks/tool.sh dnscontrol check --config deploy/dns/dnsconfig.js ${vars[@]+"${vars[@]}"}
scripts/check-egress-dns.sh ${DNS_PLATFORM_FILE:+--platform "$DNS_PLATFORM_FILE"} "$@"
