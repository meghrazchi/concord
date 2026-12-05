#!/usr/bin/env bash
# Golden test for scripts/attest-subjects.sh (run by preflight).
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
a=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
in=$'ghcr.io/o/r/github.com/o/r/cmd/api:v0.1.1@sha256:'"$a"$'\nlocalhost:5000/x/core@sha256:'"$a"$'\n'
want="$a  ghcr.io/o/r/github.com/o/r/cmd/api
$a  localhost:5000/x/core"
got="$("$here/attest-subjects.sh" <<<"$in")"
[[ "$got" == "$want" ]] || { printf 'attest-subjects: got\n%s\nwant\n%s\n' "$got" "$want" >&2; exit 1; }
if "$here/attest-subjects.sh" <<<"ghcr.io/o/r/api:v1" >/dev/null 2>&1; then
  echo "attest-subjects: accepted a reference without a digest" >&2; exit 1
fi
echo "attest-subjects: ok"
