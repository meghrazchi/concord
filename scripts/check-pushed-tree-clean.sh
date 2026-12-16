#!/usr/bin/env bash
# Refuses a push while the working tree differs from HEAD. Preflight checks
# the working tree, not the commits being pushed, so an uncommitted fix (or a
# commit that a hook rejected) lets preflight pass while the pushed commits
# still fail CI. Commit or set aside the changes, then push again.
set -euo pipefail
dirty="$(git status --porcelain --untracked-files=normal)"
if [[ -n "$dirty" ]]; then
  echo "!! pre-push: the working tree has changes that are not committed:" >&2
  echo "$dirty" | head -20 >&2
  echo "!! Preflight would check these instead of the pushed commits. Commit them (or move them aside) and push again." >&2
  exit 1
fi
