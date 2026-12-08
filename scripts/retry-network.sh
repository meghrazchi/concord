#!/usr/bin/env bash
# Runs a command that fetches over the network, and runs it again when it
# fails with a transient network error (a reset or refused connection, a
# timeout, a DNS lookup failure, an unreachable repository, HTTP 429 or
# 5xx). Any other failure is returned at once: a retired chart or a wrong
# version is not hidden by retrying. Only the successful attempt's stdout is
# written, so retries never concatenate partial output; the failed
# attempts' stderr is shown.
#
# Usage: scripts/retry-network.sh <command> [args...]
# Env:   RETRY_ATTEMPTS (default 3), RETRY_DELAY seconds before the first
#        retry, doubled each time (default 5).
set -uo pipefail
[[ $# -gt 0 ]] || { echo "usage: $0 <command> [args...]" >&2; exit 2; }
attempts="${RETRY_ATTEMPTS:-3}"; delay="${RETRY_DELAY:-5}"
transient='connection reset|connection refused|i/o timeout|timeout awaiting|TLS handshake timeout|context deadline exceeded|no such host|temporary failure in name resolution|network is unreachable|unexpected EOF|cannot be reached|429 Too Many Requests|50[0234] [A-Z]|status code: 50[0234]|EOF$'
out="$(mktemp)"; err="$(mktemp)"; trap 'rm -f "$out" "$err"' EXIT
for ((i = 1; ; i++)); do
  if "$@" >"$out" 2>"$err"; then
    cat "$err" >&2; cat "$out"; exit 0
  else
    rc=$?
  fi
  cat "$err" >&2
  if ((i >= attempts)) || ! grep -qiE "$transient" "$err"; then exit "$rc"; fi
  echo "retry-network: attempt $i of $attempts failed with a network error; retrying in ${delay}s" >&2
  sleep "$delay"; delay=$((delay * 2))
done
