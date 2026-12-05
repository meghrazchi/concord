#!/usr/bin/env bash
# Send a transactional email and read it back with curl.
# Usage: CONCORD_API_KEY=concord_test_... FROM=hi@acme.com TO=delivered@sandbox.concord.dev ./curl.sh
set -euo pipefail

: "${CONCORD_API_KEY:?set CONCORD_API_KEY to a concord_test_ or concord_live_ key}"
: "${FROM:?set FROM to an address on an active domain}"
: "${TO:?set TO to the recipient}"
base="${CONCORD_API_URL:-https://api.concord.example}"

# A fresh key per logical send; reuse it when retrying the same send.
idem="$(uuidgen 2>/dev/null || cat /proc/sys/kernel/random/uuid)"

command -v jq >/dev/null || { echo "jq is required to build the JSON payload safely" >&2; exit 1; }
payload="$(jq -n --arg from "$FROM" --arg to "$TO" \
  '{from: $from, to: [$to], subject: "Hello from Concord", text: "It works."}')"

response="$(curl --fail-with-body --silent --show-error --max-time 30 \
  -X POST "$base/v1/send/transactional" \
  -H "Authorization: Bearer $CONCORD_API_KEY" \
  -H "Idempotency-Key: $idem" \
  -H "Content-Type: application/json" \
  -d "$payload")"
echo "$response"

message_id="$(printf '%s' "$response" | sed -n 's/.*"message_id" *: *"\([^"]*\)".*/\1/p')"
if [ -n "$message_id" ]; then
  curl --fail-with-body --silent --show-error --max-time 30 \
    -H "Authorization: Bearer $CONCORD_API_KEY" \
    "$base/v1/messages/$message_id/events?limit=10"
  echo
fi
