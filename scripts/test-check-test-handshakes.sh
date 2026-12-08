#!/usr/bin/env bash
# Tests scripts/check-test-handshakes.sh: a non-blocking send in a test is
# refused; receives, blocking sends and non-test files pass.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-test-handshakes.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cat >"$t/ok_test.go" <<'GO'
package x
func f(ch chan struct{}, done chan error) {
	select {
	case <-ch:
	default:
	}
	select {
	case err := <-done:
		_ = err
	default:
	}
	select {
	case v = <-done:
	default:
	}
	select {
	case ch <- struct{}{}:
	case <-done:
	}
}
GO
cat >"$t/send.go" <<'GO'
package x
func g(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
GO
"$check" "$t" || { echo "FAIL: receives, a blocking send or a non-test file were refused" >&2; exit 1; }
cp "$t/send.go" "$t/bad_test.go"
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: a non-blocking send in a test passed" >&2; exit 1; fi
grep -q "bad_test.go:4:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
echo "ok: check-test-handshakes"
