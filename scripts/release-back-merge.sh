#!/usr/bin/env bash
# Merges main into develop with a merge commit after a release (git flow
# back-merge) and pushes develop. The release workflow runs it because
# GitHub Actions may not open pull requests in this repository; main's
# content already passed CI on the release pull request.
#
# - Nothing to do when main is already reachable from develop.
# - A conflict fails with the conflicting paths and leaves develop untouched.
# - A push rejected because develop moved meanwhile is retried from the
#   new develop, a bounded number of times.
#
# Usage: scripts/release-back-merge.sh <tag> [remote]
#   The remote (default origin) must be fetchable and pushable; the caller
#   sets up its credentials.
set -euo pipefail

tag="${1:?usage: release-back-merge.sh <tag> [remote]}"
remote="${2:-origin}"
max_attempts=3

for attempt in $(seq 1 "$max_attempts"); do
  git fetch -q "$remote" main develop
  if git merge-base --is-ancestor "$remote/main" "$remote/develop"; then
    echo "develop already contains main; nothing to back-merge."
    exit 0
  fi
  git checkout -q -B develop "$remote/develop"
  if ! git merge -q --no-ff --no-edit -m "chore(release): back-merge ${tag} into develop" "$remote/main"; then
    echo "::error::Back-merge of ${tag} conflicts in:"
    git diff --name-only --diff-filter=U | sed 's/^/  /'
    git merge --abort
    echo "Resolve it by hand: git switch develop && git merge --no-ff main, then push."
    exit 1
  fi
  if git push -q "$remote" develop; then
    echo "Back-merged ${tag} into develop."
    exit 0
  fi
  echo "Push of develop was rejected (attempt ${attempt} of ${max_attempts}); retrying from the new develop."
done
echo "::error::Could not push the back-merge of ${tag} after ${max_attempts} attempts."
exit 1
