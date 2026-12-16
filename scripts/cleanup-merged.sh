#!/usr/bin/env bash
# Removes the worktree, local branch and remote branch of each named branch,
# but only once the branch is contained in the remote target (default
# origin/develop). A branch that is not merged there is left untouched, so a
# failed push or an unmerged pull request can never lose work or close a PR.
# Usage: scripts/cleanup-merged.sh [-t origin/main] branch...
set -euo pipefail
target=origin/develop
if [[ "${1:-}" == "-t" ]]; then target="$2"; shift 2; fi
[[ $# -gt 0 ]] || { echo "usage: $0 [-t remote/branch] branch..." >&2; exit 2; }
git fetch -q --prune origin
status=0
for b in "$@"; do
  # A cleanup that stopped part way leaves only the remote branch behind:
  # check that one instead of giving up, so it can still be removed.
  has_local=false
  if git rev-parse -q --verify "refs/heads/$b" >/dev/null; then
    has_local=true; tip="refs/heads/$b"
  elif git rev-parse -q --verify "refs/remotes/origin/$b" >/dev/null; then
    tip="refs/remotes/origin/$b"
  else
    echo "cleanup: $b: no such local or remote branch" >&2; status=1; continue
  fi
  if ! git merge-base --is-ancestor "$tip" "$target"; then
    echo "cleanup: $b is not merged into $target; left untouched" >&2; status=1; continue
  fi
  if [[ "$has_local" == true ]]; then
    wt="$(git worktree list --porcelain | awk -v ref="refs/heads/$b" '$1=="worktree"{w=$2} $1=="branch" && $2==ref {print w}')"
    if [[ -n "$wt" ]]; then git worktree remove "$wt"; fi
    git branch -d "$b" >/dev/null
  fi
  if git ls-remote --exit-code --heads origin "$b" >/dev/null; then git push -q origin --delete "$b"; fi
  echo "cleanup: removed $b"
done
exit "$status"
