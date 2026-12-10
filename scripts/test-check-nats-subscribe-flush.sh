#!/usr/bin/env bash
# Tests scripts/check-nats-subscribe-flush.sh: a NATS subscription without a
# Flush is refused; one followed by Flush, FlushWithContext or FlushTimeout
# passes, and test files are exempt.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-nats-subscribe-flush.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cat >"$t/ok.go" <<'GO'
package x
func a(nc *nats.Conn) {
	sub, _ := nc.Subscribe("s", func(*nats.Msg) {})
	_ = nc.Flush()
	q, _ := nc.QueueSubscribe("s", "q", func(*nats.Msg) {})
	_ = nc.FlushWithContext(ctx)
	_, _ = sub, q
}
GO
cat >"$t/only_test.go" <<'GO'
package x
func b(nc *nats.Conn) { nc.Subscribe("s", func(*nats.Msg) {}) }
GO
"$check" "$t" || { echo "FAIL: flushed subscriptions or a test file were refused" >&2; exit 1; }
cat >"$t/bad.go" <<'GO'
package x
func c(nc *nats.Conn) {
	sub, err := nc.Subscribe("s", func(*nats.Msg) {})
	_, _ = sub, err
}
GO
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: a subscription without a Flush passed" >&2; exit 1; fi
grep -q "bad.go:3:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
# A checkout inside .claude/worktrees (an agent worktree) is still checked:
# the exclusions match only paths under the root, never the root itself.
wt="$t/repo/.claude/worktrees/agent"; mkdir -p "$wt"; cp "$t/bad.go" "$wt/bad.go"
if out="$("$check" "$wt" 2>&1)"; then echo "FAIL: a worktree root skipped every file" >&2; exit 1; fi
grep -q "bad.go:3:" <<<"$out" || { echo "FAIL: wrong location in a worktree: $out" >&2; exit 1; }
echo "ok: check-nats-subscribe-flush"
