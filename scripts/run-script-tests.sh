#!/usr/bin/env bash
# Runs every scripts/test-*.sh (or the files given) for preflight and CI.
#
# Script tests build throwaway git repositories in temporary directories.
# Git hooks export GIT_DIR (absolute in a worktree) and other repository
# variables, and those override the current directory: a test run from a
# hook would then commit, branch or reconfigure the real repository. So the
# runner clears every repository-local git variable first, and it compares a
# snapshot of the real repository (config, this checkout's HEAD and branch,
# branch and tag names)
# before and after: any test that changes it fails the run.
# Usage: scripts/run-script-tests.sh [test files...]
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck disable=SC2046 # one variable name per word
unset $(git rev-parse --local-env-vars)
common="$(git -C "$root" rev-parse --path-format=absolute --git-common-dir)"

# What a test that escaped into the repository changes: the core settings
# of the shared config (core.bare, core.hooksPath, core.worktree), this
# checkout's HEAD and branch, and new branch or tag names. Other worktrees
# change the rest legitimately while the tests run (branch upstreams,
# branches deleted after a merge, new branches checked out in a new
# worktree), so those are not compared: comparing them failed pushes for
# changes no test made.
snapshot() {
  git -C "$root" config --file "$common/config" --get-regexp '^core\.' || true
  git -C "$root" symbolic-ref -q HEAD || true
  git -C "$root" rev-parse HEAD
}
refs() { git -C "$root" for-each-ref --format='%(refname)' refs/heads refs/tags | sort; }
# Branches checked out in some worktree: new ones are another worktree's work.
worktree_branches() { git -C "$root" worktree list --porcelain | sed -n 's/^branch //p' | sort; }

if (($# == 0)); then set -- "$root"/scripts/test-*.sh; fi
before="$(snapshot)"
refs_before="$(refs)"
failed=()
for t in "$@"; do
  "$t" || failed+=("$t")
done
after="$(snapshot)"
new_refs="$(comm -13 <(echo "$refs_before") <(refs) | comm -23 - <(worktree_branches))"
if [[ "$before" != "$after" || -n "$new_refs" ]]; then
  echo "!! script tests changed the real repository; a test must only touch its own temporary repository:" >&2
  diff <(echo "$before") <(echo "$after") >&2 || true
  [[ -z "$new_refs" ]] || echo "new refs: $new_refs" >&2
  exit 1
fi
if ((${#failed[@]})); then
  printf '!! script test failed: %s\n' "${failed[@]}" >&2
  exit 1
fi
