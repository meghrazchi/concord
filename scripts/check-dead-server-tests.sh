#!/usr/bin/env bash
# Fails when a Go test fakes "the server is down" by starting a server,
# keeping its address, closing it and dialing the address again:
#
#   srv := httptest.NewServer(h)      // or miniredis.RunT, net Listen
#   url := srv.URL                    // or srv.Addr(), ln.Addr().String()
#   srv.Close()
#
# Tests run in parallel and the kernel hands the freed port to the next
# test that listens, so the "down" server answers and the test fails at
# random (TestServerDownIsUnavailable reached another test's Valkey).
# Use testnet.DeadAddr / testnet.DeadURL (the port stays reserved) or
# testnet.RefusingHTTPClient (a refused dial) from internal/platform/testnet.
# A server closed inside t.Cleanup or defer is fine.
# Usage: scripts/check-dead-server-tests.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
# Search from inside the root: the exclusions below then match only paths
# under it, never the root itself (a worktree lives in .claude/worktrees/).
cd "$root"
status=0
while IFS= read -r -d '' f; do
  awk -v file="$f" '
    /^func / { delete server; delete kept }
    # name := httptest.NewServer(...) / miniredis.Run(T)(...) / ...Listen(...)
    match($0, /^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*(, *[A-Za-z_][A-Za-z0-9_]*)?[[:space:]]*:?=[[:space:]]*(httptest\.New(TLS)?Server|httptest\.NewUnstartedServer|miniredis\.RunT?|\(&net\.ListenConfig\{\}\)\.Listen|net\.Listen)\(/) {
      split($0, lhs, /[,:= \t]+/); name = (lhs[1] == "" ? lhs[2] : lhs[1]); server[name] = 1
    }
    {
      for (name in server) {
        if (index($0, name ".URL") || index($0, name ".Addr()")) {
          if ($0 ~ /:?=/ && $0 !~ /Close\(\)/) kept[name] = NR
        }
        closecall = name ".Close()"
        if (index($0, closecall) && $0 !~ /defer|Cleanup/ && (name in kept)) {
          printf "%s:%d: %s is closed after its address was kept (line %d): the port can be reused by a parallel test; use testnet.DeadAddr/DeadURL or testnet.RefusingHTTPClient\n", file, NR, name, kept[name]
          bad = 1
        }
      }
    }
    END { exit bad }' "$f" || status=1
done < <(find . -name '*_test.go' -not -path '*/vendor/*' -not -path '*/node_modules/*' -not -path '*/.build/*' -not -path '*/.claude/worktrees/*' -print0)
exit "$status"
