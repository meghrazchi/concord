# ADR-017: Deployment — Kubernetes on Talos Linux, Helm, Argo CD GitOps & OpenTofu

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Concord runs stateless Go services, stateful data systems, and mail nodes that need **static public IPs, matching PTR records, and unblocked port 25**. Most hyperscaler VMs block outbound port 25 by default. The user requirement is "everything automated, nothing by hand". The previous drafts mixed Docker Compose, Ansible, systemd, and Nomad without choosing one.

## Decision

1. **Infrastructure as code:** **OpenTofu** (`deploy/infra/`) provisions servers, networks, IP blocks, PTR records (via provider APIs), load balancers, object storage, and the KMS. State is kept in an encrypted remote backend. Plans are posted on PRs, and applies run from CI with environment approval.
2. **Operating system:** **Talos Linux**, an immutable, API-managed, minimal OS with no SSH and no shell, configured declaratively via `talosctl` machine configs stored in Git (secrets SOPS-encrypted). Recommended hosts: providers that allow port 25 and PTR control (e.g. Hetzner, OVHcloud, Equinix Metal), or AWS/GCP once port-25 unblocking is approved.
3. **Orchestration:** **Kubernetes** with three node pools:
   - `app`: stateless Go services, autoscaled (HPA on CPU plus KEDA on NATS consumer lag).
   - `data`: operators for PostgreSQL (**CloudNativePG**), NATS (Helm, 3-node JetStream), Valkey, SeaweedFS, Meilisearch, with local NVMe PVs.
   - `mail`: KumoMTA and Stalwart with `hostNetwork`, pinned to nodes that own the warmed egress IPs, plus local NVMe spools. These nodes are tainted so nothing else schedules there.
4. **Packaging:** one **Helm** chart per service under `deploy/charts/`, with environment overlays in `deploy/gitops/envs/{dev,staging,prod}`.
5. **Delivery:** **Argo CD** (app-of-apps) syncs `deploy/gitops`. CI never runs `kubectl apply` against production; it opens or updates a PR that bumps image digests, and Argo CD reconciles. **Argo Rollouts** handles canary releases for `concord-core`, `concord-api`, and `concord-smtp` (5% → 25% → 100%, gated by Prometheus SLO analysis).
6. **Local development:** `docker compose` (`deploy/compose/`) for fast inner loops, plus `kind` + Tilt for chart testing.

## Alternatives Considered

- **Nomad:** Lighter, but has a smaller operator ecosystem (no CloudNativePG equivalent) and BSL licensing.
- **Plain VMs + Ansible + systemd:** Simple for one node, but drifts over time, makes rollbacks manual, and pushes imperative changes.
- **Managed Kubernetes only (EKS/GKE):** Viable for the `app` and `data` pools, but egress IP/PTR/port-25 control is restricted. A hybrid (managed control plane plus bare-metal `mail` pool) is allowed.

## Consequences

- **Positive:** Fully declarative and reproducible environments. Rollbacks are a Git revert. There is no SSH attack surface, canary releases are SLO-gated, and mail nodes stay isolated from app churn.
- **Negative / Mitigations:** Kubernetes has operational weight. This is mitigated by Talos (≈ 200 MB footprint, API-only upgrades), managed operators for stateful services, and a single-cluster Tier S topology (3 nodes) before scaling out.
