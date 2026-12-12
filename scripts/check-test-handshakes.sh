#!/usr/bin/env bash
# Fails when a Go test sends without blocking (a handshake or a sink):
#
#   select {
#   case ch <- v:   // signal "I got here"
#       ...
#   default:        // nobody listening yet: carry on unsignalled
#   }
#
# The value is dropped whenever nobody is ready for it, so the test hangs
# or checks less than it claims, depending on timing
# (TestIdempotencyInProgress hung CI for 10 minutes; a stderr sink that
# dropped writes past 64 let a "key never printed" assertion skip them).
# Park on the first call with sync.Once and close a channel; collect output
# in a mutex-guarded buffer.
# Usage: scripts/check-test-handshakes.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
# Search from inside the root: the exclusions below then match only paths
# under it, never the root itself (a worktree lives in .claude/worktrees/).
cd "$root"
status=0
while IFS= read -r -d '' f; do
  awk -v file="$f" '
    /^[[:space:]]*select[[:space:]]*\{/ { insel = 1; send = 0; next }
    # A send: "case <channel> <- <value>:" (a receive starts with "<-" or
    # assigns with = or := before it).
    insel && /^[[:space:]]*case[[:space:]]+[^<=:[:space:]][^=:]*<-/ { send = NR; next }
    insel && /^[[:space:]]*default:/ { if (send) { printf "%s:%d: non-blocking send in a test (the value is dropped when nobody is ready for it)\n", file, send; bad = 1 } insel = 0; next }
    insel && /^[[:space:]]*\}[[:space:]]*$/ { insel = 0 }
    END { exit bad }' "$f" || status=1
done < <(find . -name '*_test.go' -not -path '*/vendor/*' -not -path '*/node_modules/*' -not -path '*/.build/*' -not -path '*/.claude/worktrees/*' -print0)
exit "$status"
