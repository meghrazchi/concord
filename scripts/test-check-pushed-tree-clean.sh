#!/usr/bin/env bash
# Tests scripts/check-pushed-tree-clean.sh: a push is refused while tracked
# files are modified or new files are untracked, and allowed when the tree
# matches HEAD (ignored files do not count).
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
check="$root/scripts/check-pushed-tree-clean.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

repo="$tmp/repo"
git init -q "$repo"
git -C "$repo" config user.email test@example.invalid
git -C "$repo" config user.name test
echo 'ignored.log' >"$repo/.gitignore"
echo one >"$repo/tracked.txt"
git -C "$repo" add .gitignore tracked.txt
git -C "$repo" commit -q -m "chore: init"

fail=0
expect() { # expect <want-exit: 0|nonzero> <name>
  local want="$1" name="$2" got=0
  (cd "$repo" && "$check") >"$tmp/out" 2>&1 || got=$?
  if { [[ "$want" == 0 ]] && ((got != 0)); } || { [[ "$want" != 0 ]] && ((got == 0)); }; then
    echo "FAIL: $name (exit $got)"; cat "$tmp/out"; fail=1
  else
    echo "ok: $name"
  fi
}

expect 0 "a clean tree pushes"
echo ignored >"$repo/ignored.log"
expect 0 "an ignored file does not count"
echo two >"$repo/tracked.txt"
expect nonzero "a modified tracked file refuses the push"
git -C "$repo" checkout -q -- tracked.txt
echo new >"$repo/new.go"
expect nonzero "an untracked file refuses the push"
rm "$repo/new.go"
echo staged >"$repo/tracked.txt"
git -C "$repo" add tracked.txt
expect nonzero "a staged but uncommitted change refuses the push"
exit "$fail"
