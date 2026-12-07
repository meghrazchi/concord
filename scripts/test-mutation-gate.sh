#!/usr/bin/env bash
# Proves the mutation gate can fail: with the repository's .gremlins.yaml, a
# package whose test checks nothing must make gremlins exit non-zero, and a
# package whose test checks its result must pass. Run in a throwaway module.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
gremlins="$(sed -n 's/^GREMLINS *?= *//p' "$root/Makefile")"
[[ -n "$gremlins" ]] || { echo "mutation-gate: GREMLINS not found in Makefile" >&2; exit 1; }
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/weak" "$tmp/strong"
for d in weak strong; do
  printf 'module example.test/%s\n\ngo 1.22\n' "$d" > "$tmp/$d/go.mod"
  printf 'package %s\n\nfunc Positive(n int) bool {\n\tif n > 0 {\n\t\treturn true\n\t}\n\treturn false\n}\n' "$d" > "$tmp/$d/pos.go"
done
printf 'package weak\n\nimport "testing"\n\nfunc TestPositive(t *testing.T) { _ = Positive(1) }\n' > "$tmp/weak/pos_test.go"
cat > "$tmp/strong/pos_test.go" <<'GO'
package strong

import "testing"

func TestPositive(t *testing.T) {
	for n, want := range map[int]bool{-1: false, 0: false, 1: true} {
		if got := Positive(n); got != want {
			t.Fatalf("Positive(%d) = %v", n, got)
		}
	}
}
GO
run() { (cd "$tmp/$1" && GOFLAGS=-mod=mod $gremlins unleash --config "$root/.gremlins.yaml" . >"$tmp/$1.log" 2>&1); }
if run weak; then
  echo "mutation-gate: a suite that checks nothing passed the gate; is the threshold applied?" >&2
  cat "$tmp/weak.log" >&2; exit 1
fi
if ! run strong; then
  echo "mutation-gate: a suite that kills every mutant failed the gate" >&2
  cat "$tmp/strong.log" >&2; exit 1
fi
echo "mutation-gate: ok"
