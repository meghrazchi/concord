#!/usr/bin/env bash
# Installs the git hooks (`make hooks`, `make setup`).
#
# Builds the lefthook version pinned in go.mod to
# <git-common-dir>/concord-tools/lefthook, outside the Go build cache, and
# copies scripts/hooks/git-hook.sh to <git-common-dir>/hooks/<hook> for every
# hook lefthook.yml defines. The shim fails closed when lefthook cannot run;
# lefthook's own generated hooks pass silently instead, so they are not used
# (lefthook.yml sets no_auto_install so lefthook never writes them back).
# Usage: scripts/install-hooks.sh
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
common="$(git rev-parse --path-format=absolute --git-common-dir)"

# A hooks path elsewhere would leave these hooks unused.
git config --unset-all core.hooksPath 2>/dev/null || true

mkdir -p "$common/concord-tools" "$common/hooks"
go build -o "$common/concord-tools/lefthook" github.com/evilmartians/lefthook/v2
"$common/concord-tools/lefthook" version >/dev/null

hooks="$(grep -E '^[a-z][a-z-]*:' lefthook.yml | cut -d: -f1 \
  | grep -Ex 'pre-commit|prepare-commit-msg|commit-msg|post-commit|pre-push|pre-rebase|post-checkout|post-merge|post-rewrite')"
[[ -n "$hooks" ]] || { echo "!! no git hooks found in lefthook.yml" >&2; exit 1; }
for h in $hooks; do
  install -m 0755 scripts/hooks/git-hook.sh "$common/hooks/$h"
  rm -f "$common/hooks/$h.old"
done
echo "installed hooks: $(echo "$hooks" | tr '\n' ' ')"
