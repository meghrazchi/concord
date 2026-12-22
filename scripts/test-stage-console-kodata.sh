#!/usr/bin/env bash
# Test for scripts/stage-console-kodata.sh (run by preflight).
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "stage-console-kodata test: $*" >&2; exit 1; }

# A repository with both builds.
fake_build() { # <web dir>
  mkdir -p "$tmp/$1/out/_next/static" "$tmp/$1/csp"
  echo "<h1>$1</h1>" >"$tmp/$1/out/index.html"
  echo "<h1>404</h1>" >"$tmp/$1/out/404.html"
  echo "js" >"$tmp/$1/out/_next/static/app.js"
  echo '{"console":{"Content-Security-Policy":"x"}}' >"$tmp/$1/csp/headers.json"
}
fake_build web
fake_build web-staff

# Not staged yet: the check fails and names both directories.
if out="$("$here/stage-console-kodata.sh" --check "$tmp" 2>&1)"; then fail "--check passed without kodata"; fi
grep -q "cmd/console/kodata" <<<"$out" || fail "--check did not name cmd/console/kodata: $out"
grep -q "cmd/staff-console/kodata" <<<"$out" || fail "--check did not name cmd/staff-console/kodata: $out"

"$here/stage-console-kodata.sh" "$tmp" >/dev/null
diff -r "$tmp/web/out" "$tmp/cmd/console/kodata/site" || fail "console site differs from the build"
diff -r "$tmp/web-staff/out" "$tmp/cmd/staff-console/kodata/site" || fail "staff site differs from the build"
cmp "$tmp/web/csp/headers.json" "$tmp/cmd/console/kodata/headers.json" || fail "console headers.json differs"
"$here/stage-console-kodata.sh" --check "$tmp" >/dev/null || fail "--check failed on a staged tree"

# A rebuild replaces the staged files; nothing stale stays behind.
echo "old" >"$tmp/cmd/console/kodata/site/stale.html"
"$here/stage-console-kodata.sh" "$tmp" >/dev/null
[[ ! -e "$tmp/cmd/console/kodata/site/stale.html" ]] || fail "a stale file survived restaging"

# An incomplete build is refused.
rm "$tmp/web-staff/out/404.html"
if "$here/stage-console-kodata.sh" "$tmp" >/dev/null 2>&1; then fail "staged a build without 404.html"; fi
fake_build web-staff
rm "$tmp/web/csp/headers.json"
if "$here/stage-console-kodata.sh" "$tmp" >/dev/null 2>&1; then fail "staged a build without headers.json"; fi

# An emptied staging directory fails the check.
fake_build web
"$here/stage-console-kodata.sh" "$tmp" >/dev/null
: >"$tmp/cmd/console/kodata/headers.json"
if "$here/stage-console-kodata.sh" --check "$tmp" >/dev/null 2>&1; then fail "--check passed with an empty headers.json"; fi
echo "stage-console-kodata: ok"
