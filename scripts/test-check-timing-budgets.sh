#!/usr/bin/env bash
# Tests scripts/check-timing-budgets.sh in a throwaway repository: a bare
# sub-second wall-clock assertion is rejected; one using testtiming.Scale,
# one with a "// timing:" reason, and second-scale or non-test ones pass;
# a measured percentile or latency needs Scale whatever its bound's unit.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-timing-budgets.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
repo="$tmp/r"
git init -q "$repo"
mkdir -p "$repo/x"
put() { cat > "$repo/x/$1"; git -C "$repo" add -A; }
pass() { "$script" "$repo" 2>/dev/null || { echo "check-timing-budgets: rejected $1" >&2; exit 1; }; }
fail() { if "$script" "$repo" 2>/dev/null; then echo "check-timing-budgets: accepted $1" >&2; exit 1; fi; }

put a_test.go <<'G'
	require.Less(t, best, testtiming.Scale(50*time.Millisecond))
	assert.Less(t, latency, 300*time.Millisecond) // timing: waits on a one-second timer
	assert.Less(t, time.Since(start), 2*time.Second)
G
put a.go <<'G'
	assert.Less(t, best, 50*time.Millisecond)
G
pass "scaled, explained, second-scale and non-test assertions"

put b_test.go <<'G'
	require.Less(t, best, 50*time.Millisecond, "fastest run")
G
fail "a bare millisecond budget"

put b_test.go <<'G'
	assert.InDelta(t, 100, float64(d/time.Microsecond), 5) // timing:
G
fail "an empty timing reason"

put b_test.go <<'G'
	assert.Less(t, p99, transactionalP99Budget, "p99 under load")
G
fail "a percentile against a named budget"

put b_test.go <<'G'
	assert.Less(t, latency, time.Second)
G
fail "a measured latency against whole seconds"

put b_test.go <<'G'
	assert.Less(t, p99, testtiming.Scale(transactionalP99Budget))
G
pass "a scaled percentile budget"
echo "check-timing-budgets: ok"
