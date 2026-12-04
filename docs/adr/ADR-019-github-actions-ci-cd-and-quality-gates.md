# ADR-019: GitHub Actions CI/CD with Merge Queue & Mandatory Quality Gates

- **Status:** Accepted (release mechanism superseded by ADR-030)
- **Date:** 2026-12-04

## Context

"Everything automated, nothing by hand" covers building, testing, linting, security scanning, releasing, deploying, DNS changes, and deliverability checks. Developers also need fast feedback: lint and unit tests should finish in under 5 minutes.

## Decision

GitHub Actions workflows in `.github/workflows/`:

| Workflow | Trigger | Purpose |
| :--- | :--- | :--- |
| `ci.yml` | PR, merge queue, push to `main` | Lint (golangci-lint v2, buf, squawk, actionlint, hadolint, markdownlint), unit tests with `-race` + coverage gate, integration tests (testcontainers), fuzz smoke, build all images (`ko build --push=false`), Helm lint + kubeconform, web lint/test/bundle budget |
| `security.yml` | PR, push, nightly | CodeQL (Go + JS/TS), govulncheck, gitleaks, Trivy fs/config, dependency-review, OSSF Scorecard |
| `e2e.yml` | merge queue, nightly | Full Docker Compose stack + end-to-end mail flow (API → core → KumoMTA → Mailpit sink; SMTP submission; MX → inbox; MCP tool calls), k6 smoke load |
| `release.yml` | push to `main` from a merged `release/*` or `hotfix/*` branch ([ADR-030](./ADR-030-git-flow-semver-and-tagged-releases.md)) | ko multi-arch build + push to GHCR, cosign sign, SBOM + SLSA provenance, GoReleaser for `concordctl` binaries, changelog |
| `deploy.yml` | called by `release.yml` / manual | Bump image digests in `deploy/gitops/envs/staging` → Argo CD sync → smoke + deliverability gate → manual approval (`production` environment) → prod PR auto-merged |
| `dns.yml` | PR / push touching `deploy/dns/**` | `dnscontrol check` + `preview` (comment on PR); `push` on `main` |
| `infra.yml` | PR / push touching `deploy/infra/**` | `tofu fmt/validate`, tflint, Trivy IaC, plan on PR, apply on `main` with approval |
| `deliverability.yml` | every 30 min + manual | DNSBL checks for all egress IPs, platform DNS auth record audit, MTA-STS/TLS cert expiry, seed-inbox placement test |

Rules:

- **Branch protection plus a merge queue** on `main`. Required checks: `ci / lint`, `ci / test`, `ci / integration`, `ci / build`, `security / codeql`, `security / govulncheck`, `e2e / e2e`.
- **Least privilege:** `permissions: {}` at workflow level, granted per job. OIDC is used for the cloud and cosign (no long-lived secrets). Actions are pinned by SHA (Renovate keeps them current). `harden-runner` audits egress.
- **Concurrency groups** cancel superseded PR runs, and Go module and build caches are restored via `actions/setup-go`.
- **Conventional Commits** are checked on PR titles. Versions, tags, and changelogs follow git flow ([ADR-030](./ADR-030-git-flow-semver-and-tagged-releases.md), which supersedes the original Release Please plan).

## Alternatives Considered

- **GitLab CI / Buildkite / Dagger:** All capable. GitHub Actions is chosen because the code, PRs, environments, OIDC, GHCR, and attestations all live in one place.
- **Push-based CD (`kubectl apply` / `helm upgrade` from CI):** Simpler, but needs cluster credentials in CI and has no drift correction; GitOps pull is safer.

## Consequences

- **Positive:** Reproducible, audited, approval-gated path from commit to production with no manual steps, and the deliverability posture is verified continuously.
- **Negative / Mitigations:** CI minutes grow with the e2e suite, mitigated by path filters, a merge-queue-only e2e run, and caching.
