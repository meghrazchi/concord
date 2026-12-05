#!/usr/bin/env bash
# Turns ko --image-refs output (one "name[:tag]@sha256:<hex>" per line) into
# the subject-checksums format of actions/attest-build-provenance
# ("<hex>  <name>"), so one step attests every image of a release.
# Usage: scripts/attest-subjects.sh refs.txt > subjects.txt
set -euo pipefail
status=0
while IFS= read -r ref || [[ -n "$ref" ]]; do
  [[ -z "$ref" ]] && continue
  if [[ ! "$ref" =~ ^([^@]+)@sha256:([0-9a-f]{64})$ ]]; then
    echo "attest-subjects: not a digest reference: $ref" >&2
    status=1; continue
  fi
  name="${BASH_REMATCH[1]}" hex="${BASH_REMATCH[2]}"
  last="${name##*/}"
  [[ "$last" == *:* ]] && name="${name%:*}"   # drop the tag, keep a registry port
  printf '%s  %s\n' "$hex" "$name"
done < "${1:-/dev/stdin}"
exit "$status"
