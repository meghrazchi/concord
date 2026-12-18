# Git Flow, Versioning & Releases

> Decision: [ADR-030](./adr/ADR-030-git-flow-semver-and-tagged-releases.md) · Automation: [`release.yml`](../.github/workflows/release.yml), [`ci.yml`](../.github/workflows/ci.yml) (`gitflow` job) · Related: [CI_CD.md](./CI_CD.md) · [CONTRIBUTING.md](../CONTRIBUTING.md)

## 1. Branches

| Branch | Created from | Merges into | Lifetime | Purpose |
| :--- | :--- | :--- | :--- | :--- |
| `main` | — | — | Permanent | Released code only. Every commit on `main` is a tagged release |
| `develop` | `main` | — | Permanent | Integration branch for the next release. Always green |
| `feature/<scope>-<topic>` | `develop` | `develop` | Until merged | New functionality (`feature/core-policy-engine`) |
| `bugfix/<topic>` | `develop` | `develop` | Until merged | Fixes for unreleased code |
| `chore/<topic>`, `docs/<topic>`, `ci/<topic>`, `refactor/<topic>` | `develop` | `develop` | Until merged | Non-feature work, same rules as feature branches |
| `release/X.Y.Z` | `develop` | `main`, then `develop` | Days | Stabilize a release: version bump, changelog, fixes only |
| `hotfix/X.Y.Z` | `main` | `main`, then `develop` | Hours | Urgent fix to a released version |

```mermaid
gitGraph
    commit id: "v0.0.0 baseline"
    branch develop
    commit id: "develop"
    branch feature/core-policy
    commit id: "feat(core): gates"
    checkout develop
    merge feature/core-policy
    branch release/0.1.0
    commit id: "chore(release): 0.1.0"
    checkout main
    merge release/0.1.0 tag: "v0.1.0"
    checkout develop
    merge main id: "back-merge"
```

## 2. Rules

1. **Nobody commits directly to `main` or `develop`.** Work happens on a short-lived branch, merged by pull request (on GitHub) or with `git merge --no-ff` when integrating locally. `--no-ff` keeps a merge commit, so each feature stays visible as a unit in the history.
2. **Only `release/X.Y.Z` and `hotfix/X.Y.Z` branches may open pull requests into `main`.** The `gitflow` CI job enforces this, checks that `VERSION` matches the branch, that it is greater than the latest tag, that `CHANGELOG.md` has a section for it, and that `README.md` names it as the latest release.
3. **Merge into `main` with a merge commit**, never squash or rebase, so the release branch's history and the tag stay reachable from `develop` after the back-merge.
4. **Feature branches may be squash-merged into `develop`** when their history is noisy; the pull request title (Conventional Commits) becomes the commit message.
5. **Rebase a feature branch on `develop` before merging** if it has fallen behind; never rebase `develop`, `main`, `release/*`, or `hotfix/*`.
6. **Commit messages and PR titles follow Conventional Commits** (`feat(smtp): …`, `fix(core): …`). The `commit-msg` hook checks them locally.

## 3. Versioning

- **Semantic Versioning 2.0.0.** The version lives in the [`VERSION`](../VERSION) file (`MAJOR.MINOR.PATCH`, no `v`). Tags are `vMAJOR.MINOR.PATCH`, annotated, and created only by CI on `main`.
- **Before 1.0.0**, minor versions may contain breaking changes; they are called out under **Changed** with a `BREAKING:` prefix. From 1.0.0, a breaking change to a public contract (REST, SMTP behaviour, MCP tool schemas, `proto/concord/core/v1`) requires a major version.
- **Choosing the next number:** any `feat` since the last tag → minor; only `fix`/`perf`/`chore` → patch; any `!` or `BREAKING CHANGE:` footer → major (minor before 1.0.0).
- **Binaries and images carry the version.** ko and GoReleaser inject the tag into `internal/platform/version`; images are tagged `vX.Y.Z` and always deployed by digest.
- **Pre-releases** (`vX.Y.Z-rc.N`) are not used for now; staging deploys of a release branch fill that role.

## 4. Changelog

[`CHANGELOG.md`](../CHANGELOG.md) follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Branches do not edit it: each change adds a fragment `changelog.d/<topic>.<section>.md` with bullet points, where `<section>` is `added`, `changed`, `deprecated`, `removed`, `fixed` or `security` ([changelog.d/README.md](../changelog.d/README.md)). Branches merged in parallel therefore never conflict on the changelog; `scripts/check-changelog.sh` (preflight and CI) rejects badly formed fragments and new lines under `[Unreleased]`. The release branch runs `scripts/changelog-release.sh X.Y.Z`, which writes the `[X.Y.Z] - YYYY-MM-DD` section from the fragments (and anything left under `[Unreleased]`) and deletes them. The release notes on GitHub are taken from that section.

## 5. Making a release

**Documents first.** Before the version bump, the release branch brings the documents up to date in a `docs:` commit: `PLAN.md` (ticked items, each item's built and not-built text, the phase status lines), the `README.md` roadmap and its `Latest release: [vX.Y.Z](…)` line, the status lines of ADRs and addenda changed since the last release, and the guides and runbooks in `docs/` that describe what was merged. Only existing text is corrected; new design content goes through its own pull request. `scripts/check-release-branch.sh` (the `gitflow` CI job) refuses a release whose README does not name the new version as the latest release.

```bash
git switch develop && git pull --ff-only
git switch -c release/0.2.0
# update PLAN.md, README.md (Latest release: [v0.2.0](…)) and docs/, then:
git commit -am "docs: bring the plan and documents up to date for 0.2.0"
echo "0.2.0" > VERSION
scripts/changelog-release.sh 0.2.0   # CHANGELOG.md [0.2.0] from changelog.d/, fragments removed
git add -A CHANGELOG.md changelog.d VERSION && git commit -m "chore(release): 0.2.0"
git push -u origin release/0.2.0
gh pr create --base main --head release/0.2.0 --title "chore(release): 0.2.0" --body-file <(scripts/changelog-section.sh 0.2.0)
```

1. CI runs the full suite plus the `gitflow` check on the pull request. Only release fixes go onto the branch from here (`fix(…)` commits).
2. A maintainer merges the pull request into `main` **with a merge commit**.
3. `release.yml` then, automatically:
   - creates the annotated tag `v0.2.0` on the merge commit and the GitHub release with the changelog section;
   - builds, signs, and attests the multi-arch images and the `concordctl` binaries;
   - merges `main` back into `develop` with a merge commit and pushes it (`scripts/release-back-merge.sh`); a conflict fails the `back-merge` job, names the files and leaves `develop` untouched, and is then resolved by hand with `git switch develop && git merge --no-ff main`;
   - calls `deploy.yml` for staging and, after approval, production (once `DEPLOY_ENABLED` is set).
4. Delete the release branch after the back-merge.

## 6. Hotfixes

```bash
git switch main && git pull --ff-only
git switch -c hotfix/0.2.1
# fix, with a test that reproduces the bug
# README.md: Latest release: [v0.2.1](…), and any document the fix changes
echo "0.2.1" > VERSION   # add changelog.d/<topic>.fixed.md, then scripts/changelog-release.sh 0.2.1
git commit -am "fix(smtp): …" && git commit -am "chore(release): 0.2.1"
gh pr create --base main --head hotfix/0.2.1 --title "fix: 0.2.1"
```

The rest is identical to a release: merge with a merge commit, CI tags and releases, back-merge into `develop`. If a release branch is open at the same time, merge the hotfix into it as well.

## 7. Repository settings (to apply once)

These are enforced by GitHub rather than by convention. Apply them in the repository settings (the OpenTofu module `deploy/infra/github/` that will hold them is not written yet):

- **`main`:** pull request required, 1 approval and code owners, required status checks `ci-ok` and `gitflow`, merge commits only, no force pushes or deletions, signed commits.
- **`develop`:** pull request required for contributors, required status `ci-ok`, squash or merge commits allowed, no force pushes.
- **Actions:** GitHub Actions does not need to create pull requests. The release workflow pushes the back-merge to `develop` itself (`contents: write`); if `develop` is ever protected against direct pushes, let GitHub Actions bypass that rule, or the `back-merge` job fails, so develop never silently falls behind main.
- **Variables** that switch on environment-dependent jobs once the environment exists: `DELIVERABILITY_ENABLED`, `DEPLOY_ENABLED` (set to `true`).
