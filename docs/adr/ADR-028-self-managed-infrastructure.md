# ADR-028: Fully Self-Managed Infrastructure

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-017, ADR-022, ADR-025

## Context

[ADR-017](./ADR-017-kubernetes-talos-gitops-deployment.md) chose Kubernetes on Talos, and earlier documents left open whether PostgreSQL, Kubernetes, key management, or object storage could be swapped for managed cloud services. The owner has decided that Concord is **self-managed**. Email also pushes this way: outbound port 25, PTR control, and dedicated IP blocks are available from server and bare-metal providers, and mostly not from the large clouds.

## Decision

1. **Concord runs only on rented servers or VMs that we operate.** No managed Kubernetes, database, queue, cache, object store, secret manager, or observability service.
2. **Allowed external services** are limited to things that cannot be self-run or must sit outside the platform: the hosting provider(s), the authoritative DNS and WAF provider, the domain registrar, GitHub (source, CI, registry), and the paging, heartbeat, and status-page vendors. Each is a listed sub-processor where it touches customer data.
3. **Root of trust without a cloud KMS:**
   - The production OpenBao cluster (3 nodes, raft) holds the KEKs in Transit and issues dynamic credentials.
   - It auto-unseals against a small, separate **seal OpenBao** (one per region, outside the Kubernetes cluster, Transit only).
   - The seal OpenBao is unsealed by Shamir shares: 5 holders, 3 required. A full cold start of a region therefore needs three people; every other restart is automatic.
4. **Off-site storage** for backups is an S3-compatible bucket at a **second provider** (or a second SeaweedFS cluster we run in the DR region), with versioning and object lock.
5. **Provider independence:** infrastructure modules in `deploy/infra` take the provider as a parameter and depend only on servers, private networking, floating or routed IPs, and block or local NVMe storage. The primary provider is Hetzner Cloud ([ADR-029](./ADR-029-hetzner-cloud-hosting.md)). A second provider is used only for backups, the secondary MX, and egress fallback, so that losing Hetzner (see [PLAN.md §11](../../PLAN.md#11-top-risks--open-decisions), risk 4) is survivable.
6. **Staffing follows the decision:** one full-time platform engineer from Phase 0 and a second by GA, a four-person on-call rota, and the rule that no component goes to production without a runbook, a rehearsed upgrade, and an automated restore test ([docs/OPERATIONS.md](../OPERATIONS.md)).

## Alternatives Considered

- **Managed Kubernetes and PostgreSQL on a large cloud:** less to operate, but port 25 and PTR are restricted, egress is expensive at mail volume, and data-location control is weaker.
- **Hybrid (managed data stores, self-run mail nodes):** splits the platform across providers and adds cross-provider latency on the send path.
- **Cloud KMS only for the root key:** simple auto-unseal, but adds a cloud dependency for every restart and for disaster recovery.

## Consequences

- **Positive:** full control over IPs, reverse DNS, data location, and cost; one operating model for every component; the same stack runs on-premises for customers who need it.
- **Negative / Mitigations:** the team carries all upgrades, capacity, and failures (mitigated by GitOps, Renovate, scheduled restore tests, and nightly chaos tests); a regional cold start needs three key holders (mitigated by holder distribution across time zones and a quarterly unseal drill); hardware failures are ours to absorb (three zones, `maxSkew 1` spreading, N+1 capacity on every node pool).

## Verification

A Kyverno policy and an OpenTofu `tflint` rule reject resources of managed-service types. The sub-processor list is generated from `deploy/infra` provider usage and compared in CI with [docs/legal/SUBPROCESSORS.md](../legal/SUBPROCESSORS.md). The quarterly drill restarts a seal OpenBao and unseals it with three holders.
