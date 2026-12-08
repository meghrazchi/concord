#!/usr/bin/env bash
# Tests scripts/dns-live-setup.sh: it refuses to prepare a live DNS run
# without the token or with missing or malformed platform values, and the
# credentials file it writes never contains the token itself.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/dns-live-setup.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
good='{"zone": "zone.test", "mta_sts_id": "abc", "environments": {"prod": {}}}'
token="fake-token-for-test-only"
run() { env -i PATH="$PATH" "$@" "$script" "$tmp" >/dev/null 2>&1; }
fail() { local what="$1"; shift; if run "$@"; then echo "dns-live-setup: accepted $what" >&2; exit 1; fi; }

fail "a missing token" DNS_PLATFORM_JSON="$good"
fail "missing platform values" CLOUDFLARE_API_TOKEN="$token"
fail "malformed platform values" CLOUDFLARE_API_TOKEN="$token" DNS_PLATFORM_JSON='{"zone": "x"}'
fail "platform values that are not JSON" CLOUDFLARE_API_TOKEN="$token" DNS_PLATFORM_JSON='zone: x'

run CLOUDFLARE_API_TOKEN="$token" DNS_PLATFORM_JSON="$good" || { echo "dns-live-setup: rejected good input" >&2; exit 1; }
jq -e '.zone == "zone.test"' "$tmp/platform.live.json" >/dev/null || { echo "dns-live-setup: platform file not written" >&2; exit 1; }
jq -e '.cloudflare.apitoken == "$CLOUDFLARE_API_TOKEN"' "$tmp/creds.json" >/dev/null || { echo "dns-live-setup: creds.json does not reference the token" >&2; exit 1; }
if grep -qF "$token" "$tmp/creds.json" "$tmp/platform.live.json"; then echo "dns-live-setup: the token was written to disk" >&2; exit 1; fi
