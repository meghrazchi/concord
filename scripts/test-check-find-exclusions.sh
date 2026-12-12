#!/usr/bin/env bash
# Tests scripts/check-find-exclusions.sh: `find "$root"` with a '*/x/*' path
# exclusion is refused; `find .` with the same exclusion and a variable root
# without one pass.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-find-exclusions.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cat >"$t/ok.sh" <<'SH'
cd "$root"
find . -name '*.go' -not -path '*/vendor/*' -print0
find "$root" -name '*.go' -print0
SH
"$check" "$t" || { echo "FAIL: find . or a root without exclusions was refused" >&2; exit 1; }
cat >"$t/bad.sh" <<'SH'
#!/usr/bin/env bash
find "$root" -name '*_test.go' -not -path '*/.claude/worktrees/*' -print0
SH
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: find from a variable root with a */ exclusion passed" >&2; exit 1; fi
grep -q "bad.sh:2:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
echo "ok: check-find-exclusions"
