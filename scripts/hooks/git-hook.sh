#!/bin/sh
# Concord git hook shim. scripts/install-hooks.sh copies this file to
# <git-common-dir>/hooks/<hook> for every hook in lefthook.yml.
#
# It replaces the hooks `lefthook install` writes, which exit 0 ("Can't find
# lefthook in PATH") when no lefthook binary can be found: a gate that
# silently turns itself off. This shim fails closed instead. When lefthook
# cannot run, or something tries to switch the hooks off (LEFTHOOK=0), the
# commit or push is refused with the command that repairs it.
#
# Lefthook is looked up, in order:
#   1. $CONCORD_LEFTHOOK_BIN (tests only point it at a fake binary)
#   2. <git-common-dir>/concord-tools/lefthook, the pinned build that
#      `make hooks` writes. It lives outside the Go build cache, so
#      `go clean -cache` cannot delete it.
#   3. `go tool lefthook`, the version pinned in go.mod
set -u
hook="$(basename "$0")"
if [ "$hook" = git-hook.sh ]; then
  hook="${1:?usage: git-hook.sh <hook> [args...]}"
  shift
fi

refuse() {
  echo "!! $hook hook: $1" >&2
  echo "!! Repair the hooks with 'make hooks'. Never skip them (--no-verify, LEFTHOOK=0, core.hooksPath)." >&2
  exit 1
}

case "${LEFTHOOK:-}" in
  0 | false) refuse "LEFTHOOK=${LEFTHOOK} would skip every check" ;;
esac

common="$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null)" \
  || refuse "not inside a git repository"

if [ -n "${CONCORD_LEFTHOOK_BIN:-}" ]; then
  [ -x "$CONCORD_LEFTHOOK_BIN" ] || refuse "CONCORD_LEFTHOOK_BIN=$CONCORD_LEFTHOOK_BIN is not executable"
  exec "$CONCORD_LEFTHOOK_BIN" run "$hook" "$@"
fi
if [ -x "$common/concord-tools/lefthook" ] && "$common/concord-tools/lefthook" version >/dev/null 2>&1; then
  exec "$common/concord-tools/lefthook" run "$hook" "$@"
fi
if command -v go >/dev/null 2>&1 && go tool lefthook version >/dev/null 2>&1; then
  exec go tool lefthook run "$hook" "$@"
fi
refuse "lefthook cannot run, so no check would run"
