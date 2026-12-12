---
name: git-flow
description: Git flow and release rules for Concord — branch names, Conventional Commits, merging with --no-ff, VERSION and changelog fragments (changelog.d/), release and hotfix branches, CI-created vX.Y.Z tags, and back-merges. Use whenever creating a branch, committing, merging, opening a pull request, or preparing a release or hotfix.
---

# Concord git flow

Guide: [docs/GIT_FLOW.md](../../../docs/GIT_FLOW.md). Decision: [ADR-030](../../../docs/adr/ADR-030-git-flow-semver-and-tagged-releases.md).

## Branches

- Start every change from `develop`: `feature/<scope>-<topic>`, `bugfix/<topic>`, `chore/<topic>`, `docs/<topic>`, `ci/<topic>`, `refactor/<topic>`.
- `release/X.Y.Z` from `develop`; `hotfix/X.Y.Z` from `main`. Only these two may target `main`.
- Never commit directly to `main` or `develop`; never force-push them; never rebase shared branches.

## Commits

- Conventional Commits: `type(scope): summary` in the imperative, ≤ 72 characters, types `feat fix perf refactor docs test build ci chore revert`; `!` or a `BREAKING CHANGE:` footer for breaking changes.
- One logical change per commit; the tree builds and tests pass at every commit.
- Generated code (`gen/`, sqlc output) is committed in the same commit as its source change.
- Never commit secrets, `.env` files, coverage output, or binaries.

## Merging

- Integrate a branch into `develop` with `git merge --no-ff <branch>` (or a PR), after `develop` has been merged into the branch or the branch rebased onto `develop` and all checks pass.
- Resolve `go.mod`/`go.sum` conflicts by taking both sides and running `go mod tidy`; regenerate code rather than hand-merging `gen/`.
- Merge release and hotfix branches into `main` with a merge commit only.
- Delete merged branches and their worktrees only with `scripts/cleanup-merged.sh <branch>...` (`-t origin/main` for release and hotfix branches), never with a chained `git branch -D` or `git push --delete`: the script refuses any branch the remote target does not contain.

## Changelog

Never edit `CHANGELOG.md` on a feature, bugfix or ci branch. Add `changelog.d/<topic>.<added|changed|deprecated|removed|fixed|security>.md` with Markdown bullets for user-visible changes (`changelog.d/README.md`); `scripts/check-changelog.sh` enforces it. Parallel branches then never conflict on the changelog.

## Releases

1. `git switch -c release/X.Y.Z develop`.
2. Write `X.Y.Z` to `VERSION`; run `scripts/changelog-release.sh X.Y.Z`, which writes `[X.Y.Z] - YYYY-MM-DD` in `CHANGELOG.md` from the `changelog.d/` fragments and deletes them.
3. `chore(release): X.Y.Z` commit, push, open the PR into `main`. `scripts/check-release-branch.sh release/X.Y.Z` must pass locally.
4. After the merge, CI tags `vX.Y.Z` and merges `main` back into `develop` with a merge commit (`scripts/release-back-merge.sh`). Do not create tags by hand. If the `back-merge` job fails on a conflict, resolve it with `git switch develop && git merge --no-ff main` on a branch and a PR into `develop`.

Version choice: `feat` since last tag → minor; only fixes → patch; breaking → major (minor before 1.0.0).
