#!/usr/bin/env bash
# Tests scripts/fuzz.sh's FUZZ_BUDGET in a throwaway module: the total budget
# is split across every target found, a share below FUZZ_MIN_SECONDS is raised
# to it, a share above FUZZ_MAX_SECONDS is lowered to it, and an unreadable
# budget is refused before any fuzzing starts, and engine timeouts are
# retried with fewer workers at most three times.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/fuzz.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
printf 'module example.test/m\n\ngo 1.22\n' > go.mod
mkdir -p a b
printf 'package a\n\nimport "testing"\n\nfunc FuzzOne(f *testing.F) { f.Fuzz(func(*testing.T, int) {}) }\n\nfunc FuzzTwo(f *testing.F) { f.Fuzz(func(*testing.T, int) {}) }\n' > a/a_test.go
printf 'package b\n\nimport "testing"\n\nfunc FuzzThree(f *testing.F) { f.Fuzz(func(*testing.T, int) {}) }\n' > b/b_test.go
expect() { grep -qF "$1" "$2" || { echo "fuzz-budget: want '$1' in output:" >&2; cat "$2" >&2; exit 1; }; }

FUZZ_BUDGET=6s FUZZ_MIN_SECONDS=1 "$script" > out.txt 2>&1
expect ">> fuzz: 3 targets, budget 6s, 2s each" out.txt
for f in FuzzOne FuzzTwo FuzzThree; do expect "$f (attempt 1)" out.txt; done

FUZZ_BUDGET=1 FUZZ_MIN_SECONDS=2 FUZZ_PKGS=./b "$script" > out.txt 2>&1
expect ">> fuzz: 1 targets, budget 1s, 2s each" out.txt

FUZZ_BUDGET=60s FUZZ_MIN_SECONDS=1 FUZZ_MAX_SECONDS=1 FUZZ_PKGS=./b "$script" > out.txt 2>&1
expect ">> fuzz: 1 targets, budget 60s, 1s each" out.txt

if FUZZ_BUDGET=soon "$script" > out.txt 2>&1; then
  echo "fuzz-budget: an unreadable budget was accepted" >&2; exit 1
fi
expect "cannot read duration 'soon'" out.txt
if grep -q 'attempt 1' out.txt; then echo "fuzz-budget: fuzzed despite a bad budget" >&2; exit 1; fi
# Engine timeouts without a finding are retried, with fewer workers, up to
# three attempts; a finding (a saved input) is never retried.
fake="$tmp/fakego"
cat > "$fake" <<'SH'
#!/usr/bin/env bash
n="$(cat "$FAKE_COUNT" 2>/dev/null || echo 0)"; n=$((n + 1)); echo "$n" > "$FAKE_COUNT"
echo "args: $*"
if ((n <= FAKE_TIMEOUTS)); then echo "--- FAIL: FuzzThree"; echo "    context deadline exceeded"; exit 1; fi
echo PASS
SH
chmod +x "$fake"
export FAKE_COUNT="$tmp/count"
rm -f "$FAKE_COUNT"; FAKE_TIMEOUTS=2 FUZZ_GO="$fake" FUZZ_PKGS=./b "$script" > out.txt 2>&1 \
  || { echo "fuzz-budget: two engine timeouts then a pass failed the run" >&2; cat out.txt >&2; exit 1; }
expect "FuzzThree (attempt 3)" out.txt
expect "retrying with fewer workers" out.txt
grep -q 'args: .*-parallel=2' out.txt || { echo "fuzz-budget: a retry did not lower the workers" >&2; exit 1; }
rm -f "$FAKE_COUNT"
if FAKE_TIMEOUTS=3 FUZZ_GO="$fake" FUZZ_PKGS=./b "$script" > out.txt 2>&1; then
  echo "fuzz-budget: three engine timeouts passed" >&2; exit 1
fi
expect "fuzz failed" out.txt
echo "fuzz-budget: ok"
