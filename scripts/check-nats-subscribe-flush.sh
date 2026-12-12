#!/usr/bin/env bash
# Fails when Go code subscribes to NATS (Subscribe, QueueSubscribe,
# ChanSubscribe, ...) without flushing the connection within the next 20
# lines. Subscribe returns before the server has the subscription, so a
# message published right after it is not delivered: the worker's
# transactional doorbell missed entries published during Start, and they
# waited for the next scan (TestCappedOrganizationDoesNotStallTheLane).
# Flush (or FlushWithContext / FlushTimeout) is a round trip that ends once
# the server has it. Test files are exempt.
# Usage: scripts/check-nats-subscribe-flush.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
# Search from inside the root: the exclusions below then match only paths
# under it, never the root itself (a worktree lives in .claude/worktrees/).
cd "$root"
status=0
while IFS= read -r -d '' f; do
  awk -v file="$f" '
    /\.(Subscribe|QueueSubscribe|ChanSubscribe|ChanQueueSubscribe|SubscribeSync|QueueSubscribeSync)\(/ { if (open) report(); open = NR; next }
    open && /\.Flush(WithContext|Timeout)?\(/ { open = 0 }
    open && NR - open > 20 { report() }
    END { if (open) report(); exit bad }
    function report() { printf "%s:%d: NATS subscription without a Flush in the next 20 lines (the server may not have it yet)\n", file, open; bad = 1; open = 0 }
  ' "$f" || status=1
done < <(find . -name '*.go' -not -name '*_test.go' -not -path '*/vendor/*' -not -path '*/node_modules/*' -not -path '*/.build/*' -not -path '*/.claude/worktrees/*' -not -path '*/gen/*' -print0 | xargs -0 grep -l --null 'nats\.' 2>/dev/null || true)
exit "$status"
