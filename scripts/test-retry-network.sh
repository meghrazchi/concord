#!/usr/bin/env bash
# Tests scripts/retry-network.sh with a fake command: transient network
# errors are retried and only the good output is kept; other failures and
# the last attempt are returned as they are.
set -euo pipefail
retry="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/retry-network.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
# fake <fail-count> <error text>: fails that many times with the text, then
# prints "good".
cat >"$t/fake" <<'SH'
#!/usr/bin/env bash
n="$(cat "$STATE" 2>/dev/null || echo 0)"; echo $((n + 1)) >"$STATE"
if ((n < $1)); then echo "partial"; echo "$2" >&2; exit 1; fi
echo good
SH
chmod +x "$t/fake"
export RETRY_DELAY=0
run() { rm -f "$t/state"; STATE="$t/state" "$retry" "$t/fake" "$@" 2>/dev/null; }
calls() { cat "$t/state"; }

out="$(run 2 'Get "https://x/index.yaml": read tcp: connection reset by peer')" || { echo "FAIL: a transient error was not retried" >&2; exit 1; }
[[ "$out" == good ]] || { echo "FAIL: output was '$out', want only the good attempt's" >&2; exit 1; }
[[ "$(calls)" == 3 ]] || { echo "FAIL: $(calls) calls, want 3" >&2; exit 1; }

if run 5 'dial tcp: i/o timeout' >/dev/null; then echo "FAIL: succeeded after the attempts ran out" >&2; exit 1; fi
[[ "$(calls)" == 3 ]] || { echo "FAIL: $(calls) calls with 3 attempts" >&2; exit 1; }

if run 1 'Error: chart "cni" version "9.9.9" not found' >/dev/null; then echo "FAIL: a missing chart passed" >&2; exit 1; fi
[[ "$(calls)" == 1 ]] || { echo "FAIL: a non-network failure was retried ($(calls) calls)" >&2; exit 1; }
echo "ok: retry-network"
