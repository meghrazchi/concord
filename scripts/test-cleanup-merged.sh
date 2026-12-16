#!/usr/bin/env bash
# Tests scripts/cleanup-merged.sh against a throwaway repository and remote
# (run by preflight and CI): an unmerged branch survives, a merged one goes,
# and a merged branch left only on the remote (a cleanup that stopped part
# way) goes too.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/cleanup-merged.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
g() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=develop "$@"; }
g init -q --bare "$tmp/remote.git"
g clone -q "$tmp/remote.git" "$tmp/work" 2>/dev/null
cd "$tmp/work"
g commit -q --allow-empty -m base && g push -q origin HEAD:develop
for b in merged unmerged remote-only; do
  g switch -q -c "$b" develop && g commit -q --allow-empty -m "$b" && g push -q origin "$b"
done
g switch -q develop && g merge -q --ff-only merged && g merge -q --no-edit remote-only && g push -q origin develop
g branch -q -D remote-only
if bash "$script" unmerged 2>/dev/null; then
  echo "cleanup-merged: removed an unmerged branch" >&2; exit 1
fi
git rev-parse -q --verify refs/heads/unmerged >/dev/null || { echo "cleanup-merged: lost the unmerged branch" >&2; exit 1; }
git ls-remote --exit-code --heads origin unmerged >/dev/null || { echo "cleanup-merged: deleted the unmerged remote branch" >&2; exit 1; }
bash "$script" merged >/dev/null
if git rev-parse -q --verify refs/heads/merged >/dev/null || git ls-remote --exit-code --heads origin merged >/dev/null; then
  echo "cleanup-merged: left a merged branch behind" >&2; exit 1
fi
bash "$script" remote-only >/dev/null
if git ls-remote --exit-code --heads origin remote-only >/dev/null; then
  echo "cleanup-merged: left a merged remote-only branch behind" >&2; exit 1
fi
echo "cleanup-merged: ok"
