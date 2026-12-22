# CI/CD Guide — GitHub Actions

> Decision: [ADR-019](./adr/ADR-019-github-actions-ci-cd-and-quality-gates.md) · Workflows: [`.github/workflows/`](../.github/workflows/)

## Workflows

| File | Triggers | Jobs | Required for merge |
| :--- | :--- | :--- | :--- |
| [`ci.yml`](../.github/workflows/ci.yml) | PR, merge queue, push `main` and `develop` | `gitflow` (PRs into `main`), `changes`, `lint`, `proto`, `migrations`, `test`, `integration`, `fuzz-smoke`, `build`, `helm`, `web`, `docs-site`, `docs-publish` (push `main` only) | ✔ (all but `web`, `docs-site` when unchanged; not `docs-publish`) |
| [`security.yml`](../.github/workflows/security.yml) | PR, push, nightly | `codeql`, `govulncheck` (every Go module, `scripts/check-vulns.sh`), `gitleaks`, `trivy`, `dependency-review`, `scorecard` (weekly) | ✔ codeql, govulncheck, gitleaks |
| [`e2e.yml`](../.github/workflows/e2e.yml) | PRs touching `deploy/compose`, `test/e2e`, `test/load`, merge queue, nightly, manual | `e2e` (compose stack + Go e2e suite; fails instead of skipping in CI), `load-smoke` (k6 with the send SLO as thresholds) | ✔ in merge queue |
| [`nightly.yml`](../.github/workflows/nightly.yml) | cron, PRs touching it (short run) | long fuzzing, mutation testing, full k6 (`make load`, `make load-authenticate`) | — (opens issue on failure) |
| [`release.yml`](../.github/workflows/release.yml) | push `main` (a merged `release/*` or `hotfix/*`) | `tag` (annotated `vX.Y.Z` + GitHub release from `VERSION` and `CHANGELOG.md`), `back-merge` (PR into `develop`), `images` (ko + cosign + SBOM + provenance), `cli` (GoReleaser), then calls `deploy.yml` | — |
| [`deploy.yml`](../.github/workflows/deploy.yml) | called by `release.yml`, manual (`workflow_dispatch`) | `staging` (digest bump PR + gates), `production` (approval) | — |
| [`dns.yml`](../.github/workflows/dns.yml) | PR / push touching `deploy/dns/**`, `deploy/infra/envs/**` or the egress inventory | `check` (offline); `preview`, `push` when `vars.DNS_ENABLED` | ✔ check |
| [`infra.yml`](../.github/workflows/infra.yml) | PR / push touching `deploy/infra/**` or the egress inventory | `check` (offline); `plan`, `apply-staging`, `apply-prod` when `vars.INFRA_ENABLED` | ✔ check |
| [`deliverability.yml`](../.github/workflows/deliverability.yml) | every 30 min, manual | `dnsbl`, `auth-records`, `seed-inbox` | — (pages on failure) |

## Console images

The two web exports are packed into images by ko ([ADR-007 addendum](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-22-serving-the-static-exports-in-the-cluster)): `cmd/console` carries `web/`, `cmd/staff-console` carries `web-staff/`, both served by `internal/consoleserver`. The web build has to run first, so two steps surround ko:

- `ci.yml` `build` and `release.yml` `images` install pnpm and Node, run `scripts/stage-console-kodata.sh --build` (one `pnpm build` of each app, copied to `cmd/*/kodata/`, which is not committed) and run `scripts/stage-console-kodata.sh --check` right before ko. Every platform's image, and both architectures, pack that one staged copy; the signing, SBOM and provenance steps treat the console images like any other, and the Kyverno policy admits them under the same `cmd/*` identity.
- The `web` and `web-staff` jobs still build the exports for their own tests; the image jobs build them again from the commit they publish, so an image never contains an export that CI did not build from its source.
- A missing or incomplete export fails the build at the check, and the binary refuses to start on one, so an empty console image cannot be released or run.

Dependabot (`.github/dependabot.yml`) opens update pull requests against `develop` weekly for Go modules, GitHub Actions and OpenTofu providers, grouped by minor and patch, and security updates when an advisory is published. `scripts/check-dependency-updates.sh` fails when a manifest is not listed.

## Developer documentation site

The public developer docs are generated, never hand-edited: `make docs-site` builds static HTML from the OpenAPI contract, the proto contracts, the tool registry and the error reason table ([DEVELOPMENT.md](./DEVELOPMENT.md#building-the-developer-documentation-site)).

- `docs-site` (every push, and pull requests that touch its inputs: `proto/`, `internal/httpapi/openapi.json`, `internal/tools/`, `internal/platform/reason/`, the generator, the four rendered guides) builds the site. A generator error, or a contract it cannot render, fails the pull request. On a push to `main` the same job uploads `dist/docs-site` as the Pages artifact.
- `docs-publish` (push to `main` only, so the site describes the released API) runs `actions/configure-pages` with `enablement: true` and `actions/deploy-pages`. It has `pages: write` and `id-token: write` and nothing else; the build job has `contents: read`. It is not part of `ci-ok`: a Pages outage must not block merges.
- No secrets are involved. The site is public by design: it holds only what is already in the repository's public contracts.
- **One-time setting.** `enablement: true` creates the Pages site when the token may, but the default `GITHUB_TOKEN` often may not. If the first `docs-publish` run fails with "Pages not enabled" (HTTP 404), set Settings, Pages, Source to **GitHub Actions** once; later runs need nothing. A custom domain is set in the same page and is the only other manual setting; the `github-pages` environment is created by the first deployment and allows the default branch.

## Repository settings (managed as code)

Repository settings, branch rulesets, and environments are to be managed by OpenTofu (`deploy/infra/github/`, `integrations/github` provider), so they are reviewable and reproducible. That module is not written yet; until it is, apply the settings below by hand ([GIT_FLOW.md §7](./GIT_FLOW.md#7-repository-settings-to-apply-once)):

- Ruleset on `main`: PRs required, 1 approving review + CODEOWNERS, linear history, merge queue, signed commits, required checks listed above.
- Environments: `staging` (no reviewers), `production` (required reviewers, wait timer 5 min, only the `main` branch), `dns-prod`, `infra-prod`.
- Actions: only allow-listed actions; default `GITHUB_TOKEN` read-only.

## Security conventions for workflows

- `permissions: {}` at the top of each workflow; each job declares the minimum it needs.
- Every third-party action is pinned to a full commit SHA with the version in a trailing comment (`@<sha> # v7.0.1`). Renovate keeps both current.
- `step-security/harden-runner` on every job (egress audit, block mode for release jobs).
- No `pull_request_target` with checkout of PR code. `zizmor` and `actionlint` lint all workflows.
- Secrets are only used in environment-protected jobs. OIDC is used for GHCR, cosign, cloud, and OpenTofu state.

## Speed budget

| Stage | Target |
| :--- | :--- |
| `lint` | < 2 min |
| `test` (unit, race, coverage) | < 4 min |
| `integration` | < 6 min |
| `build` (9 images, no push) | < 3 min |
| `e2e` | < 12 min |

Achieved with `actions/setup-go` module and build caching, `golangci-lint` cache, path filters (`dorny/paths-filter`), concurrency groups (`cancel-in-progress` on PRs), and parallel jobs.

## Versioning & releases

Concord uses **git flow** with Semantic Versioning ([docs/GIT_FLOW.md](./GIT_FLOW.md), [ADR-030](./adr/ADR-030-git-flow-semver-and-tagged-releases.md)):

- CI runs on pull requests and on pushes to `main` and `develop`.
- Only `release/X.Y.Z` and `hotfix/X.Y.Z` branches may target `main`; the `gitflow` job checks the branch name, `VERSION`, tag order, and `CHANGELOG.md`.
- Merging a release or hotfix into `main` makes `release.yml` create the annotated tag `vX.Y.Z` and the GitHub release, build and sign images and `concordctl` binaries (GoReleaser, SBOM, provenance) **in the same run**, open the back-merge PR into `develop`, and call `deploy.yml` when `DEPLOY_ENABLED` is set.
- Environment-dependent jobs (`deliverability`, `deploy`) stay switched off until the repository variables `DELIVERABILITY_ENABLED` and `DEPLOY_ENABLED` are set to `true`, so scheduled runs do not fail before the environment exists. The e2e and load jobs need no environment (they boot `deploy/compose`) and always run.
