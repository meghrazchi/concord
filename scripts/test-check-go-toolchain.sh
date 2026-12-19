#!/usr/bin/env bash
# Tests scripts/check-go-toolchain.sh against throwaway repositories.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

make_repo() { # name, root go.mod body, nested go.mod body
  local dir="$work/$1"
  mkdir -p "$dir/tools"
  git -C "$dir" init -q
  printf '%b' "$2" > "$dir/go.mod"
  printf '%b' "$3" > "$dir/tools/go.mod"
  git -C "$dir" add -A
  echo "$dir"
}
expect() { # description, want (0 or 1), repo
  local got=0
  "$here/check-go-toolchain.sh" "$3" >/dev/null 2>&1 || got=1
  [[ "$got" == "$2" ]] || { echo "FAIL: $1 (exit $got, want $2)" >&2; exit 1; }
}

expect "matching pins pass" 0 "$(make_repo ok 'module a\n\ngo 1.27.4\n\ntoolchain go1.27.5\n' 'module a/tools\n\ngo 1.26.10\n\ntoolchain go1.27.5\n')"
expect "missing toolchain fails" 1 "$(make_repo missing 'module a\n\ngo 1.27.4\n' 'module a/tools\n\ngo 1.26.10\n\ntoolchain go1.27.5\n')"
expect "toolchain older than go line fails" 1 "$(make_repo older 'module a\n\ngo 1.27.4\n\ntoolchain go1.26.12\n' 'module a/tools\n\ngo 1.26.10\n\ntoolchain go1.26.12\n')"
expect "modules naming different toolchains fail" 1 "$(make_repo differ 'module a\n\ngo 1.27.4\n\ntoolchain go1.27.5\n' 'module a/tools\n\ngo 1.26.10\n\ntoolchain go1.27.4\n')"
echo "ok"
