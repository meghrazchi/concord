#!/usr/bin/env bash
# Fails when a _test.go file that starts an httptest server also uses
# http.DefaultClient or http.DefaultTransport. The default transport's idle
# pool is keyed by host:port and shared by every parallel test; servers
# close and the OS reuses their ports, so a request can land on a pooled
# connection to a dead server. A client built against an httptest server
# uses that server's own srv.Client() (or srv.Client().Transport).
# A line that never reaches a test server (a constructor argument that is
# never dialled, a real listener) is allowed with a reason on the same or
# the previous line:  // shared-transport-ok: <reason>
# Usage: scripts/check-httptest-client.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
cd "$root"
status=0
while IFS= read -r -d '' f; do
  grep -qE 'httptest\.New(Unstarted)?Server' "$f" || continue
  awk -v file="$f" '
    /^[[:space:]]*\/\// && !/shared-transport-ok:/ { previous_allows = 0; next }
    /http\.Default(Client|Transport)/ {
      if (!previous_allows && !/shared-transport-ok:/) {
        printf "%s:%d: http.DefaultClient/DefaultTransport in a file with an httptest server: use that server'"'"'s srv.Client(), or justify with // shared-transport-ok: <reason>\n", file, FNR
        bad = 1
      }
    }
    { previous_allows = /shared-transport-ok:/ ? 1 : 0 }
    END { exit bad }' "$f" || status=1
done < <(find . -name '*_test.go' -not -path './.claude/*' -not -path './node_modules/*' -not -path './web/node_modules/*' -not -path './web-staff/node_modules/*' -print0)
exit "$status"
