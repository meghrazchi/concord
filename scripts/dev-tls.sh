#!/usr/bin/env bash
# Generate a self-signed TLS certificate for the local concord-smtp listeners.
# DEV ONLY. Output: deploy/compose/certs/tls.{crt,key} (git-ignored).
# Usage: scripts/dev-tls.sh [output-dir]
set -euo pipefail

if [[ $# -gt 1 ]]; then
  echo "usage: $0 [output-dir]" >&2
  exit 2
fi
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="${1:-$root/deploy/compose/certs}"

command -v openssl >/dev/null 2>&1 || { echo "dev-tls: openssl is required" >&2; exit 1; }

if [[ -s "$out/tls.crt" && -s "$out/tls.key" ]] && openssl x509 -checkend 86400 -noout -in "$out/tls.crt" >/dev/null 2>&1; then
  echo "dev-tls: certificate in $out is still valid"
  exit 0
fi

mkdir -p "$out"
umask 077
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -keyout "$out/tls.key" -out "$out/tls.crt" -days 365 \
  -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" >/dev/null 2>&1
# The container runs as a non-root user (uid 65532) that is neither the owner
# nor in the owner's group, so the dev key must be world-readable. DEV ONLY:
# the directory is git-ignored and the certificate is self-signed.
chmod 644 "$out/tls.crt" "$out/tls.key"
echo "dev-tls: wrote $out/tls.crt and $out/tls.key (self-signed, dev only)"
