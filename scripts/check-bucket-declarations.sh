#!/usr/bin/env bash
# Fails when an object-storage bucket a service uses is not declared as code
# with an expiry, so its objects would never expire (the inbound attachments
# piled up for live organizations because concord-inbound was never declared).
#
# 1. Every bucket named by a *_S3_BUCKET setting (set or commented example)
#    in a chart's values.yaml or a gitops values file, or by an envDefault of
#    a Go S3 bucket setting, must be in `createBuckets` of
#    deploy/gitops/platform/seaweedfs.values.yaml.
# 2. Every declared bucket has a `ttl:` or, in the comment block right above
#    it, a "No TTL:" line that says why (Stalwart owns its mail's deletion).
#
# Usage: scripts/check-bucket-declarations.sh [repository root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
cd "$root"
declaration=deploy/gitops/platform/seaweedfs.values.yaml
[[ -f "$declaration" ]] || { echo "check-bucket-declarations: $declaration is missing" >&2; exit 1; }

status=0

# declared_buckets prints "name<TAB>ok|no-ttl" per bucket of createBuckets.
declared_buckets() {
  awk '
    function flush() {
      if (name != "") printf "%s\t%s\n", name, (has_ttl || no_ttl_reason) ? "ok" : "no-ttl"
      name = ""
    }
    /^[[:space:]]*createBuckets:/ { in_buckets = 1; next }
    in_buckets && /^[[:space:]]*-[[:space:]]+name:/ {
      flush()
      name = $0
      sub(/.*name:[[:space:]]*/, "", name)
      gsub(/["'"'"'[:space:]]/, "", name)
      has_ttl = 0
      no_ttl_reason = comment_no_ttl
      comment_no_ttl = 0
      next
    }
    in_buckets && /^[[:space:]]*#/ { if ($0 ~ /No TTL:/) comment_no_ttl = 1; next }
    in_buckets && /^[[:space:]]*ttl:[[:space:]]*[0-9]/ { has_ttl = 1; next }
    in_buckets && /^[^[:space:]#]/ { flush(); in_buckets = 0 }
    in_buckets && /^[[:space:]]*[a-zA-Z]/ { comment_no_ttl = 0 }
    END { flush() }' "$declaration"
}

# used_buckets prints "file<TAB>bucket" for every bucket a service is told to use.
used_buckets() {
  find deploy/charts deploy/gitops -name '*.yaml' -print0 |
    xargs -0 grep -HoE '[A-Z_]*S3_BUCKET:[[:space:]]*[A-Za-z0-9._-]+' |
    sed -E 's/^([^:]+):[A-Z_]*S3_BUCKET:[[:space:]]*(.*)$/\1\t\2/' || true
  find internal cmd pkg -name '*.go' ! -name '*_test.go' -print0 |
    xargs -0 grep -HE 'S3_?Bucket.*envDefault:"[^"]+"' |
    sed -E 's/^([^:]+):.*envDefault:"([^"]+)".*$/\1\t\2/' || true
}

declared="$(declared_buckets)"
[[ -n "$declared" ]] || { echo "check-bucket-declarations: no bucket found in createBuckets of $declaration" >&2; exit 1; }

while IFS=$'\t' read -r bucket ttl_state; do
  [[ "$ttl_state" == "ok" ]] && continue
  echo "$declaration: bucket $bucket has no ttl and no \"No TTL:\" comment explaining why its objects never expire" >&2
  status=1
done <<<"$declared"

declared_names="$(cut -f1 <<<"$declared")"
while IFS=$'\t' read -r file bucket; do
  [[ -n "$bucket" ]] || continue
  if ! grep -qxF "$bucket" <<<"$declared_names"; then
    echo "$file: bucket $bucket is not declared in createBuckets of $declaration (declare it with a ttl so its objects expire)" >&2
    status=1
  fi
done < <(used_buckets)
exit "$status"
