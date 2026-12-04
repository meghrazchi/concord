# ADR-030: Git Flow, Semantic Versioning & CI-Created Release Tags

- **Status:** Accepted
- **Date:** 2026-12-04
- **Supersedes:** the Release Please part of ADR-019

## Context

[ADR-019](./ADR-019-github-actions-ci-cd-and-quality-gates.md) planned trunk-based development with Release Please maintaining a release PR on `main`. The owner has chosen **git flow**: a permanent `develop` integration branch, `release/*` and `hotfix/*` branches into `main`, and tags for every release. Release Please assumes that `main` receives every change and computes versions from it, which conflicts with git flow, where `main` receives only release merges.

## Decision

1. **Branch model:** `main` (released), `develop` (integration), `feature/*`, `bugfix/*` and other typed short-lived branches from `develop`; `release/X.Y.Z` from `develop`; `hotfix/X.Y.Z` from `main`. Details and commands: [docs/GIT_FLOW.md](../GIT_FLOW.md).
2. **Version source of truth:** a `VERSION` file, bumped on the release or hotfix branch together with `CHANGELOG.md` (Keep a Changelog). Semantic Versioning 2.0.0.
3. **Tags are created by CI, never by hand:** on push to `main`, `release.yml` reads `VERSION` and, if `vX.Y.Z` does not exist, creates an annotated tag on the merge commit and a GitHub release whose notes are the changelog section. The same run builds and signs artifacts and opens the back-merge PR into `develop`.
4. **Guard rails in CI:** the `gitflow` job rejects pull requests into `main` from any other branch, a `VERSION` that does not match the branch or is not greater than the latest tag, and a missing changelog section. CI runs on pushes to both `main` and `develop`.
5. **Merge commits into `main`** (no squash or rebase) so that tags stay reachable from `develop` after the back-merge.

## Alternatives Considered

- **Keep Release Please on trunk:** less ceremony, but does not give a separate integration branch and stabilization window, which the owner wants.
- **Release Please on `develop` plus a manual promotion PR:** two tools deciding versions; confusing.
- **Tag manually after merging:** easy to forget or mistype; tags would not be tied to verified CI runs.
- **Compute the version from commit messages at release time** (for example `git-cliff` or `semantic-release`): workable, but the explicit `VERSION` bump on the release branch is easier to review and to override.

## Consequences

- **Positive:** a clear, reviewable release unit; `main` always equals the latest release; versions and tags are consistent and automated; hotfixes have a defined path.
- **Negative / Mitigations:** more branches and a back-merge step (automated PR); long-lived `develop` can drift from `main` (back-merge after every release, CI on both); the changelog must be maintained by contributors (PR template asks for it).

## Verification

`scripts/check-release-branch.sh` in the `gitflow` job; `release.yml` is idempotent (re-running does not re-tag); `git describe --tags` on `main` always returns an exact tag.
