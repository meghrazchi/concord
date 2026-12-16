# Concord — Architecture Decision Records (ADRs)

This directory records every significant architecture and tooling decision behind **Concord**, in a lightweight [MADR](https://adr.github.io/madr/)-style format. ADRs are kept in sync with [README.md](../../README.md), [ARCHITECTURE.md](../../ARCHITECTURE.md), [SECURITY_AND_OBSERVABILITY.md](../../SECURITY_AND_OBSERVABILITY.md), [PLAN.md](../../PLAN.md), and the guides in [`docs/`](../).

## How to add an ADR

1. Copy [`TEMPLATE.md`](./TEMPLATE.md) to `ADR-NNN-short-kebab-title.md` (next free number).
2. Open a PR. ADRs are reviewed like code; `markdownlint` runs in CI.
3. Never rewrite an accepted ADR's decision. Supersede it with a new ADR and update the `Status` lines of both.

## Index

### Platform & language

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-001](./ADR-001-golang-core-and-stateless-services.md) | Go as Primary Language & Stateless Services | Accepted | Go for every Concord-authored service; static binaries, strong DNS/crypto stdlib. |
| [ADR-013](./ADR-013-separated-mail-core-and-api-first-contracts.md) | **Separated Mail Core & API-First Contracts** | Accepted | `concord-core` is the only owner of tenant state and send policy; all other services are adapters calling it via ConnectRPC/Buf contracts. |
| [ADR-021](./ADR-021-data-access-sqlc-pgx-goose.md) | Data Access: sqlc + pgx, goose, squawk | Accepted | Type-safe SQL, embedded expand/contract migrations run as Argo CD PreSync jobs. |

### Mail engines & protocols

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-002](./ADR-002-dual-mail-engines-stalwart-and-kumomta.md) | Split Mail Engines: Stalwart + KumoMTA | Accepted (amended by 015) | Stalwart for MX/IMAP/POP3/JMAP; KumoMTA for outbound delivery. |
| [ADR-015](./ADR-015-transactional-smtp-submission-service.md) | **Transactional SMTP Submission Service** | Accepted | Go `concord-smtp` (465/587 + internal relay) streams every outbound message through Mail Core policy. |
| [ADR-011](./ADR-011-email-security-protocols-and-content-defense.md) | Email Protocol Security & Content Defense | Accepted | Dual DKIM, ARC, MTA-STS/DANE/BIMI, SMTP-smuggling defense, zero-XSS webmail. |

### Data, queues, search, storage

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-003](./ADR-003-multi-tenant-b2b-isolation-postgres-rls.md) | Multi-Tenant Isolation with PostgreSQL RLS | Accepted | `FORCE ROW LEVEL SECURITY` + transaction-scoped `SET LOCAL`. |
| [ADR-004](./ADR-004-fair-share-queuing-nats-jetstream-and-valkey.md) | Fair-Share Queuing: NATS JetStream + Valkey | Accepted (amended by 031) | Separate tx/mkt lanes, per-tenant fairness, rate limits. |
| [ADR-005](./ADR-005-attachment-storage-seaweedfs-and-clamav.md) | SeaweedFS Storage & Dual-Path ClamAV | Accepted | Content-addressed blobs; inbound+outbound malware scanning. |
| [ADR-006](./ADR-006-fulltext-search-meilisearch-and-ast-filters.md) | Meilisearch + Validated Filter AST | Accepted | Sub-50 ms tenant-scoped search. |
| [ADR-010](./ADR-010-high-availability-performance-and-resilience.md) | Hot Path, Outbox & HA Resilience | Accepted (amended by 031) | L1/L2 caching, NATS R=3 + Postgres outbox, PgBouncer, COPY batching. |
| [ADR-031](./ADR-031-fixed-window-rate-limits-one-script-per-gate.md) | Fixed-Window Rate Limits, One Script per Gate | Accepted | Valkey rate limits are atomic fixed windows checked gate by gate; the combined sliding-window gate is a follow-up. |

### Deliverability, DNS & anti-spam

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-008](./ADR-008-zero-spam-4-tier-reputation-and-cloudflare.md) | 4-Tier Reputation Pools & Cloudflare Perimeter | Accepted (extended by 016, 023) | Probation/Tx/Mkt/Dedicated IP pools, circuit breakers, edge split. |
| [ADR-016](./ADR-016-dns-automation-libdns-dnscontrol-dnssec.md) | **DNS Automation: libdns, DNSControl, DNSSEC** | Accepted | GitOps platform zones, multi-provider customer DNS, auto DKIM rotation, validating resolver. |
| [ADR-023](./ADR-023-deliverability-policy-as-code.md) | **Deliverability Policy-as-Code** | Accepted | Blocking pre-send gates, automated warmup, abuse detection, seed-inbox tests. |

### AI access

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-009](./ADR-009-native-mcp-server-and-deferred-self-hosted-ai.md) | Native MCP Server & Deferred Self-Hosted AI | Accepted (extended by 014) | Scoped MCP now; on-prem AI later. |
| [ADR-014](./ADR-014-mcp-and-llm-tool-calling-gateway.md) | **Unified MCP & LLM Tool-Calling Gateway** | Accepted | One tool registry → MCP (Streamable HTTP/stdio) + Anthropic/OpenAI tool schemas; OAuth 2.1; send budgets. |

### Frontend

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-007](./ADR-007-web-ui-react19-vite-pwa-and-mjml.md) | React 19 PWA + Tailwind + MJML | Accepted | Static code-split PWA, < 85 KB entry. Consoles built with Next.js as a static export (addendum 2026-12-16, design). |

### Delivery, operations & security

| ADR | Title | Status | Summary |
| :--- | :--- | :--- | :--- |
| [ADR-017](./ADR-017-kubernetes-talos-gitops-deployment.md) | **Kubernetes on Talos, Helm, Argo CD, OpenTofu** | Accepted | Declarative infra, GitOps delivery, canary rollouts, dedicated mail node pool. |
| [ADR-018](./ADR-018-container-images-and-supply-chain-security.md) | **Images & Supply Chain: ko, Distroless, Cosign, SLSA** | Accepted | 10–25 MB signed images, SBOM + provenance, Kyverno admission. |
| [ADR-019](./ADR-019-github-actions-ci-cd-and-quality-gates.md) | **GitHub Actions CI/CD & Quality Gates** | Accepted | Merge queue, required checks, OIDC, GitOps promotion with approval. |
| [ADR-020](./ADR-020-testing-and-linting-toolchain.md) | **Testing & Linting Toolchain** | Accepted | golangci-lint v2, testcontainers, fuzzing, mutation, coverage ≥ 85% (≥ 95% policy). |
| [ADR-022](./ADR-022-zero-trust-runtime-security.md) | **Zero-Trust Runtime** | Accepted | Cilium, Istio ambient mTLS, OpenBao/KMS, ESO, cert-manager, Tetragon. |
| [ADR-012](./ADR-012-observability-otel-and-production-b2b-features.md) | OTel Observability & B2B Subsystems | Accepted (extended by 024) | End-to-end tracing, PII-safe logs, webhooks, sandbox. |
| [ADR-024](./ADR-024-observability-stack-lgtm-and-slos-as-code.md) | **Observability Stack & SLOs-as-Code** | Accepted | OTel Collector, VictoriaMetrics, Loki, Tempo, Pyroscope, Sloth SLOs. |
| [ADR-025](./ADR-025-backup-disaster-recovery-and-region-strategy.md) | **Backup, Disaster Recovery & Region Strategy** | Accepted | One region across three zones, warm data copy and secondary MX in a second region, scheduled restore tests. |
| [ADR-026](./ADR-026-platform-admin-plane-and-abuse-desk.md) | **Platform Admin Plane & Abuse Desk** | Accepted | Staff act only through audited core RPCs with time-boxed tenant grants; abuse cases have a queue. |
| [ADR-030](./ADR-030-git-flow-semver-and-tagged-releases.md) | **Git Flow, SemVer & CI-Created Tags** | Accepted | `develop` + `release/*`/`hotfix/*` into `main`; `VERSION` file; CI creates annotated tags and releases. |
| [ADR-029](./ADR-029-hetzner-cloud-hosting.md) | **Hetzner Cloud as the Hosting Provider** | Accepted | `eu-central` across three locations, Floating IPs for egress, port 25 unblock, second provider for backups and egress fallback. |
| [ADR-028](./ADR-028-self-managed-infrastructure.md) | **Fully Self-Managed Infrastructure** | Accepted | No managed cloud services; self-run Kubernetes, data stores, secrets, and observability on rented servers. |
| [ADR-027](./ADR-027-usage-metering-and-billing-boundary.md) | **Usage Metering & Billing Boundary** | Accepted (provider: Stripe) | Core-owned `usage_daily`; billing is a swappable adapter; no card data stored; Stripe chosen 2026-12-16 (design). |
| [ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md) | **Settings Catalog, Automatic Defaults & Layered Overrides** | Accepted (design) | One typed registry of tenant settings; default → plan → organization → staff override, with the source shown; hard rules are never settings. |
