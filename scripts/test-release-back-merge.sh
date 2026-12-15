#!/usr/bin/env bash
# Tests scripts/release-back-merge.sh against a throwaway bare remote: a
# release on main is merged into develop with a merge commit and pushed; a
# second run changes nothing; a conflict fails and leaves the remote's
# develop untouched.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
die() { echo "release-back-merge: $1" >&2; exit 1; }
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.test GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.test

remote="$tmp/remote.git"
git init -q --bare "$remote"
seed="$tmp/seed"
git init -q -b main "$seed"
echo base >"$seed/file"
git -C "$seed" add -A && git -C "$seed" commit -qm base
git -C "$seed" branch -q develop
echo 0.2.0 >"$seed/VERSION"
git -C "$seed" add -A && git -C "$seed" commit -qm "chore(release): 0.2.0"
git -C "$seed" remote add origin "$remote"
git -C "$seed" push -q origin main develop

runner="$tmp/runner"
git clone -q "$remote" "$runner"
back_merge() { (cd "$runner" && "$here/release-back-merge.sh" "$1" >/dev/null 2>&1); }

back_merge v0.2.0 || die "failed a clean back-merge"
git -C "$remote" merge-base --is-ancestor main develop || die "develop does not contain main after the back-merge"
parents="$(git -C "$remote" rev-list --parents -n1 develop | wc -w | tr -d ' ')"
[ "$parents" = 3 ] || die "the back-merge is not a merge commit"
merged="$(git -C "$remote" rev-parse develop)"
back_merge v0.2.0 || die "failed when there was nothing to do"
[ "$(git -C "$remote" rev-parse develop)" = "$merged" ] || die "a second run changed develop"

# A conflict: develop and main change the same line.
git -C "$seed" fetch -q origin
git -C "$seed" checkout -q -B develop origin/develop
echo develop-side >"$seed/file"
git -C "$seed" commit -qam "feat: develop side"
git -C "$seed" checkout -q main
echo main-side >"$seed/file"
git -C "$seed" commit -qam "fix: main side"
git -C "$seed" push -q origin main develop
before="$(git -C "$remote" rev-parse develop)"
back_merge v0.2.1 && die "a conflicting back-merge succeeded"
[ "$(git -C "$remote" rev-parse develop)" = "$before" ] || die "a failed back-merge changed the remote's develop"
echo "release-back-merge: ok"
