# ADR-018: Container Images & Software Supply-Chain Security (ko, Distroless, Cosign, SLSA)

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

An email platform is a high-value target: a compromised image could exfiltrate DKIM keys or send spam from warmed IPs. Images must also be small and fast to pull so autoscaling and rollouts are quick.

## Decision

1. **Build Go images with `ko`** (no Dockerfile): reproducible, multi-arch (`linux/amd64`, `linux/arm64`), `CGO_ENABLED=0`, `-trimpath`, `-ldflags="-s -w"`, on a base of **`cgr.dev/chainguard/static`** (or `gcr.io/distroless/static-debian12:nonroot`). Images run as non-root with no shell or package manager, and are typically **10–25 MB**.
2. **Sign every image** with **Sigstore cosign keyless** (GitHub OIDC). Attach an **SPDX SBOM** (Syft) and **SLSA build provenance** (`actions/attest-build-provenance`) as attestations.
3. **Admission control:** **Kyverno** `verifyImages` policies allow only images signed by this repository's release workflow and referenced **by digest**. Additional baseline policies: `runAsNonRoot`, `readOnlyRootFilesystem`, drop all capabilities, no `hostPath` (except the explicitly allowed `mail` pool).
4. **Dependency hygiene:** **Renovate** (grouped, auto-merge for patch updates with green CI, GitHub Actions pinned to commit SHAs), `govulncheck` on every PR and nightly, **Trivy** image and IaC scans, **OSSF Scorecard** weekly, and the GitHub dependency-review action on PRs.
5. **Third-party images** (KumoMTA, Stalwart, Unbound, ClamAV) are mirrored to GHCR by digest via a scheduled workflow, scanned, and re-signed, so production never pulls directly from Docker Hub.

## Alternatives Considered

- **Multi-stage Dockerfiles:** Flexible, but slower, non-reproducible by default, and every service would duplicate boilerplate. Dockerfiles are kept only for non-Go components.
- **Docker Content Trust / Notary v1:** Effectively deprecated; cosign is the ecosystem standard.
- **Alpine base:** Small, but ships a shell and package manager and musl differences; static distroless is smaller in attack surface.

## Consequences

- **Positive:** Tiny, fast-starting, shell-less images with a verifiable chain from commit to running pod. CVE exposure is minimal.
- **Negative / Mitigations:** No shell for debugging, so use `kubectl debug` ephemeral containers (allowed only in non-prod via Kyverno) plus rich OTel/pprof endpoints.
