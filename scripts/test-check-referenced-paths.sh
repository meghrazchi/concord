#!/usr/bin/env bash
# Tests scripts/check-referenced-paths.sh: existing paths, matching globs, Go
# package patterns, regular expressions and comments pass; a missing file, a
# glob matching nothing, an allowlist entry without reason and an allowlist
# entry nothing needs fail.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-referenced-paths.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cd "$t"
git init -q .
mkdir -p scripts test/load/deep .github/workflows deploy/compose internal/x
touch scripts/run.sh test/load/deep/a.js internal/x/x.go deploy/compose/compose.yaml
cat >Makefile <<'MK'
run:
	./scripts/run.sh
	go test ./internal/...
# scripts/gone.sh is only mentioned in a comment
MK
cat >.testcoverage.yml <<'YML'
exclude:
  paths: [internal/.*_gen\.go$]
YML
cat >.github/workflows/ci.yml <<'YML'
on: { pull_request: { paths: [test/load/**, 'internal/x/*.go'] } }
YML
git add -A
"$check" "$t" || { echo "FAIL: existing paths, globs, patterns or comments were refused" >&2; exit 1; }

expect_fail() { # <what> <expected text>
  if out="$("$check" "$t" 2>&1)"; then echo "FAIL: $1 passed" >&2; exit 1; fi
  grep -qF "$2" <<<"$out" || { echo "FAIL: $1: wrong message: $out" >&2; exit 1; }
}
printf '\tk6 run test/load/full.js\n' >>Makefile
expect_fail "a missing file" "Makefile:5: names test/load/full.js, which does not exist"
echo "test/load/full.js" >scripts/referenced-paths-allowlist.txt
expect_fail "an allowlist entry without a reason" "test/load/full.js has no reason"
echo "test/load/full.js written by the run" >scripts/referenced-paths-allowlist.txt
"$check" "$t" || { echo "FAIL: an allowlisted path was refused" >&2; exit 1; }
touch test/load/full.js
expect_fail "a stale allowlist entry" "test/load/full.js is no longer needed"
rm scripts/referenced-paths-allowlist.txt
echo "  - deploy/compose/*.e2e.yaml" >>.github/workflows/ci.yml
expect_fail "a glob matching nothing" "names deploy/compose/*.e2e.yaml"
echo "ok: check-referenced-paths"
