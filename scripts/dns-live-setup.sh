#!/usr/bin/env bash
# Prepares a live DNSControl run in dns.yml (preview, push): writes the real
# platform values from DNS_PLATFORM_JSON to deploy/dns/platform.live.json and
# a creds.json that names the provider token only by reference
# ($CLOUDFLARE_API_TOKEN, expanded by dnscontrol), so no secret is written to
# disk. Fails, rather than letting a job run without its inputs, when the
# token or the platform values are missing or malformed. Both files are
# ignored by Git and refused by scripts/check-sops-encrypted.sh.
# Usage: DNS_PLATFORM_JSON=... CLOUDFLARE_API_TOKEN=... scripts/dns-live-setup.sh [dns dir]
set -euo pipefail
dir="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/deploy/dns}"
[[ -n "${CLOUDFLARE_API_TOKEN:-}" ]] || { echo "dns-live-setup: CLOUDFLARE_API_TOKEN is empty (OpenBao kv/ci/<environment> cloudflare_api_token)" >&2; exit 1; }
[[ -n "${DNS_PLATFORM_JSON:-}" ]] || { echo "dns-live-setup: the repository variable DNS_PLATFORM_JSON is empty" >&2; exit 1; }
jq -e '(.zone | type == "string" and test("\\.")) and (.environments | type == "object" and length > 0) and (.mta_sts_id | type == "string")' \
  <<<"$DNS_PLATFORM_JSON" >/dev/null 2>&1 \
  || { echo "dns-live-setup: DNS_PLATFORM_JSON is not a platform file (zone, environments, mta_sts_id; shape of deploy/dns/platform.json)" >&2; exit 1; }
printf '%s\n' "$DNS_PLATFORM_JSON" > "$dir/platform.live.json"
umask 077
cat > "$dir/creds.json" <<'J'
{
  "none": { "TYPE": "NONE" },
  "cloudflare": { "TYPE": "CLOUDFLAREAPI", "apitoken": "$CLOUDFLARE_API_TOKEN" }
}
J
echo "dns-live-setup: zone $(jq -r .zone "$dir/platform.live.json"), credentials by reference"
