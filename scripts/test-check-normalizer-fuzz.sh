#!/usr/bin/env bash
# Tests scripts/check-normalizer-fuzz.sh: a normaliser without a Fuzz test
# that calls it is rejected; one called from a Fuzz test passes, a call from
# an ordinary test does not count, and other functions are ignored.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-normalizer-fuzz.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
reset() { rm -rf "$tmp/r"; mkdir -p "$tmp/r/internal/x"; }
src() { cat > "$tmp/r/internal/x/x.go"; }
tst() { cat > "$tmp/r/internal/x/x_test.go"; }
pass() { "$script" "$tmp/r" 2>/dev/null || { echo "check-normalizer-fuzz: rejected $1" >&2; exit 1; }; }
fail() { if "$script" "$tmp/r" 2>/dev/null; then echo "check-normalizer-fuzz: accepted $1" >&2; exit 1; fi; }

reset
src <<'G'
package x
func NormalizeHost(s string) string { return s }
G
fail "a normaliser without any test"

tst <<'G'
package x
func TestNormalizeHost(t *testing.T) { NormalizeHost("a") }
G
fail "a normaliser called only from an ordinary test"

tst <<'G'
package x
func FuzzNormalizeHost(f *testing.F) {
	f.Fuzz(func(t *testing.T, s string) { _ = NormalizeHost(NormalizeHost(s)) })
}
G
pass "a normaliser called from a Fuzz test"

reset
src <<'G'
package x
func (c *C) CanonicalPath(s string) (string, bool) { return s, true }
func Normalise(s string) string { return s }
func Parse(s string) string { return s }
G
tst <<'G'
package x
func FuzzX(f *testing.F) {
	f.Fuzz(func(t *testing.T, s string) { c.CanonicalPath(s) })
}
G
fail "a second normaliser (British spelling) without a Fuzz test"

tst <<'G'
package x
func FuzzX(f *testing.F) {
	f.Fuzz(func(t *testing.T, s string) { c.CanonicalPath(s); Normalise(s) })
}
G
pass "methods and both spellings covered; other functions ignored"
echo "check-normalizer-fuzz: ok"
