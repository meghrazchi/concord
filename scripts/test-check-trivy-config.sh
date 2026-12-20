#!/usr/bin/env bash
# Tests scripts/check-trivy-config.sh with a fake Trivy: a clean scan passes;
# a finding (exit 1), a skipped chart and an unparsable file fail, even when
# Trivy itself exits 0.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-trivy-config.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
mkdir -p "$t/repo/deploy/charts"
fake="$t/trivy"
run() { # <exit code> <stderr line>
  printf '#!/usr/bin/env bash\necho "%s" >&2\nexit %s\n' "$2" "$1" >"$fake"; chmod +x "$fake"
  TRIVY="$fake" "$check" "$t/repo" >/dev/null 2>&1
}
run 0 "INFO scanned" || { echo "FAIL: a clean scan failed" >&2; exit 1; }
if run 1 "INFO scanned"; then echo "FAIL: a finding passed" >&2; exit 1; fi
if run 0 'WARN [helm scanner] Skipping chart file_path="x"'; then echo "FAIL: a skipped chart passed" >&2; exit 1; fi
if run 0 'ERROR [kubernetes scanner] Failed to parse file'; then echo "FAIL: an unparsable file passed" >&2; exit 1; fi
# Nested checkouts hold a copy of every chart under a path .trivyignore.yaml
# does not match; .gitignore keeps the other scanners (markdownlint) out too.
repo="$(dirname "$check")/.."
for nested in .claude/worktrees .worktrees; do
  grep -qxF -- "    - $nested" "$repo/trivy.yaml" || { echo "FAIL: trivy.yaml does not skip $nested" >&2; exit 1; }
  grep -qxF -- "/$nested/" "$repo/.gitignore" || { echo "FAIL: .gitignore does not list $nested" >&2; exit 1; }
done
echo "ok: check-trivy-config"
