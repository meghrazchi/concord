#!/usr/bin/env bash
# Tests scripts/hooks/git-hook.sh: the hook shim must fail closed. A hook
# that cannot run lefthook, or is told to skip (LEFTHOOK=0), refuses the
# commit or push; it never exits 0 without running the checks.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
shim="$root/scripts/hooks/git-hook.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

git init -q "$tmp/repo"
common="$tmp/repo/.git"
install -m 0755 "$shim" "$common/hooks/pre-push"
# A PATH with the basic tools but no go and no lefthook.
mkdir -p "$tmp/bin"
for t in sh git basename dirname cat; do ln -s "$(command -v "$t")" "$tmp/bin/$t"; done
bare_path="$tmp/bin"

fail=0
expect() { # expect <want-exit: 0|nonzero> <name> <command...>
  local want="$1" name="$2"; shift 2
  local got=0
  (cd "$tmp/repo" && "$@") >"$tmp/out" 2>&1 || got=$?
  if { [[ "$want" == 0 ]] && ((got != 0)); } || { [[ "$want" != 0 ]] && ((got == 0)); }; then
    echo "FAIL: $name (exit $got)"; cat "$tmp/out"; fail=1
  else
    echo "ok: $name"
  fi
}

# Fake lefthook binaries.
printf '#!/bin/sh\necho "$@" > %s/args\n' "$tmp" >"$tmp/lefthook-ok"
printf '#!/bin/sh\nexit 3\n' >"$tmp/lefthook-fail"
chmod +x "$tmp/lefthook-ok" "$tmp/lefthook-fail"

expect nonzero "no lefthook anywhere refuses" \
  env -u CONCORD_LEFTHOOK_BIN -u LEFTHOOK PATH="$bare_path" "$common/hooks/pre-push" origin url
grep -q 'lefthook cannot run' "$tmp/out" || { echo "FAIL: missing refusal message"; fail=1; }

# A pinned binary that is deleted or broken is the same as none.
mkdir -p "$common/concord-tools"
printf '#!/bin/sh\nexit 1\n' >"$common/concord-tools/lefthook"
chmod +x "$common/concord-tools/lefthook"
expect nonzero "broken pinned lefthook refuses" \
  env -u CONCORD_LEFTHOOK_BIN PATH="$bare_path" "$common/hooks/pre-push" origin url
rm -rf "$common/concord-tools"

expect nonzero "LEFTHOOK=0 refuses" \
  env LEFTHOOK=0 CONCORD_LEFTHOOK_BIN="$tmp/lefthook-ok" PATH="$bare_path" "$common/hooks/pre-push" origin url
expect nonzero "LEFTHOOK=false refuses" \
  env LEFTHOOK=false CONCORD_LEFTHOOK_BIN="$tmp/lefthook-ok" PATH="$bare_path" "$common/hooks/pre-push" origin url
expect nonzero "missing CONCORD_LEFTHOOK_BIN refuses" \
  env CONCORD_LEFTHOOK_BIN="$tmp/nope" PATH="$bare_path" "$common/hooks/pre-push" origin url
expect nonzero "a failing check fails the hook" \
  env CONCORD_LEFTHOOK_BIN="$tmp/lefthook-fail" PATH="$bare_path" "$common/hooks/pre-push" origin url

expect 0 "a passing lefthook passes" \
  env -u LEFTHOOK CONCORD_LEFTHOOK_BIN="$tmp/lefthook-ok" PATH="$bare_path" "$common/hooks/pre-push" origin url
[[ "$(cat "$tmp/args")" == "run pre-push origin url" ]] || { echo "FAIL: args were '$(cat "$tmp/args")'"; fail=1; }

# The pinned binary is used when it works.
mkdir -p "$common/concord-tools"
printf '#!/bin/sh\n[ "$1" = version ] && exit 0\necho pinned "$@" > %s/args\n' "$tmp" >"$common/concord-tools/lefthook"
chmod +x "$common/concord-tools/lefthook"
expect 0 "pinned lefthook runs the hook" \
  env -u CONCORD_LEFTHOOK_BIN -u LEFTHOOK PATH="$bare_path" "$common/hooks/pre-push" origin url
[[ "$(cat "$tmp/args")" == "pinned run pre-push origin url" ]] || { echo "FAIL: args were '$(cat "$tmp/args")'"; fail=1; }

# lefthook.yml must keep lefthook from writing its fail-open hooks back.
grep -Eq '^no_auto_install: *true' "$root/lefthook.yml" \
  || { echo "FAIL: lefthook.yml lacks no_auto_install: true"; fail=1; }

exit "$fail"
