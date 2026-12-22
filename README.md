<div align="center">

<img src="./assets/brand/concord-wordmark-dark.png" alt="Concord" width="520">

# Concord

## Email infrastructure that lands in the inbox and that AI agents can use safely

**Transactional API · SMTP Relay · Business Inboxes · MCP & Tool Calling · Automated DNS. One lightweight Go platform.**

[![CI](https://github.com/meghrazchi/concord/actions/workflows/ci.yml/badge.svg)](https://github.com/meghrazchi/concord/actions/workflows/ci.yml)
[![Security](https://github.com/meghrazchi/concord/actions/workflows/security.yml/badge.svg)](https://github.com/meghrazchi/concord/actions/workflows/security.yml)
[![Deliverability](https://github.com/meghrazchi/concord/actions/workflows/deliverability.yml/badge.svg)](https://github.com/meghrazchi/concord/actions/workflows/deliverability.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/meghrazchi/concord/badge)](https://scorecard.dev/viewer/?uri=github.com/meghrazchi/concord)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](./LICENSE)
[![SLSA 3](https://img.shields.io/badge/SLSA-level%203-green)](https://slsa.dev)
[![Coverage ≥85%](https://img.shields.io/badge/coverage-%E2%89%A585%25-brightgreen)](./docs/TESTING.md)

[Features](#-features) · [Architecture](#-architecture) · [Quickstart](#-quickstart) · [Tech stack](#-tech-stack) · [Docs](#-documentation) · [Roadmap](#-roadmap)

</div>

---

Most email platforms make you choose: a transactional API **or** an SMTP relay **or** business mailboxes. Then you spend weeks on DNS, and you find out about spam problems from your customers.

**Concord does all of it in one platform**, built around a single, auditable **Mail Core**. Every email, whether it comes from your backend, a legacy app over SMTP, a webmail user, or an AI agent, goes through the same policy engine. That is how Concord can promise **zero spam, from every direction**.

```bash
curl https://api.concord.example/v1/send/transactional \
  -H "Authorization: Bearer $CONCORD_API_KEY" \
  -H "Idempotency-Key: order-1042-receipt" \
  -d '{"from":"billing@acme.com","to":["ana@example.org"],
       "template_slug":"receipt","variables":{"order":"1042","total":"€49.00"}}'
# → 202 {"message_id":"msg_01JE…","status":"queued"}   p99 < 35 ms
```

---

## ✨ Features

### 🧠 A separated Mail Core

- **One owner of truth.** `concord-core` is the only service that owns tenant data and decides whether a message may be sent. The API, SMTP, inbox, MCP, DNS, and scheduler services are thin, stateless adapters ([ADR-013](./docs/adr/ADR-013-separated-mail-core-and-api-first-contracts.md)).
- **API-first contracts.** Protobuf + ConnectRPC (gRPC, gRPC-Web, and HTTP/JSON from one handler), with breaking changes blocked in CI by Buf.
- **Zero trust inside the cluster.** mTLS with SPIFFE identities and per-RPC allow lists. A compromised pod still cannot reach the core.

### ⚡ Transactional email: API and SMTP

- **Sub-second delivery** for OTPs, receipts, and password resets on dedicated lanes that a million-recipient newsletter can never block.
- **REST API** with idempotency keys, templates, attachments, webhooks, and a **sandbox mode** with magic test recipients (`bounce@`, `complaint@`, `defer@`).
- **SMTP relay** (`465` implicit TLS, `587` STARTTLS) for apps, CMSs, printers, and monitoring tools, built on a streaming Go server with SMTP-smuggling protection ([ADR-015](./docs/adr/ADR-015-transactional-smtp-submission-service.md)).
- **Signed webhooks** for every event (`delivered`, `bounced`, `complained`, `opened`, `clicked`, `inbound_parsed`), with retries, a DLQ, and one-click replay.

### 📥 Business inboxes

- Full **IMAP, POP3, JMAP, and MX** on custom domains (`you@yourcompany.com`), plus shared team mailboxes, Sieve rules, and aliases.
- **Fast mobile webmail PWA** (< 150 KB entry) with sub-50 ms full-text search: `from:stripe.com has:attachment type:pdf after:2026-01-01`.
- **Inbound parse routes**: turn `reply+*@tickets.acme.com` into clean JSON webhooks.
- Even webmail-sent mail goes through the Mail Core policy, so a stolen password can't turn an inbox into a spam cannon.

### 🤖 MCP and LLM tool calling

- **Native MCP server** (Streamable HTTP + stdio) for Claude, IDE agents, and any MCP client, with OAuth 2.1 and scoped tokens.
- **Tool-calling export**: `GET /v1/tools?format=anthropic|openai` gives you ready-to-use tool definitions for your own agent loop.
- **Safe by design.** Per-token send budgets, no bulk-send tool, untrusted-content wrapping against prompt injection, and every call audited ([ADR-014](./docs/adr/ADR-014-mcp-and-llm-tool-calling-gateway.md)).

```bash
claude mcp add --transport http concord https://mcp.concord.example/mcp
```

### 🌐 Automated DNS

- **One-click domain setup** through DNS providers (Cloudflare, Route 53, Azure, DigitalOcean, Hetzner today; Google next, more later), Domain Connect, or guided manual records with live verification.
- **Zero-touch DKIM rotation** every 90 days via CNAME delegation, so customers never touch DNS again.
- **Drift detection** every 6 h against authoritative servers, before Gmail notices.
- **Platform DNS as code** with DNSControl: reviewed in PRs and applied by CI. DNSSEC, DANE, MTA-STS, TLS-RPT, and BIMI (per-domain logo, offered once DMARC is enforced) are built in ([docs/DNS.md](./docs/DNS.md)).

### 🛡️ Never spam: inbox, platform, and inbound

- **Inbox placement by construction:** aligned SPF + dual DKIM (RSA + Ed25519) + DMARC, FCrDNS, TLS 1.3, and RFC 8058 one-click unsubscribe. Gmail, Yahoo, and Outlook bulk-sender rules are enforced for **every** sender.
- **Reputation isolation:** probation, transactional, marketing, and dedicated IP pools; automated warmup; per-ISP shaping.
- **Self-healing guards:** instant hard-bounce suppression, plus circuit breakers that pause a domain above 4% bounces or 0.08% complaints.
- **Abuse prevention:** new-tenant probation, content scoring, list-hygiene checks, volume-anomaly holds.
- **Clean inboxes:** spam filtering, DMARC enforcement, ClamAV on every attachment, and lookalike-domain warnings.
- **Verified every 30 minutes:** DNSBL monitoring plus a **seed-inbox placement test** that blocks deploys if mail stops landing in the inbox ([docs/DELIVERABILITY.md](./docs/DELIVERABILITY.md)).

### 🔐 Security

PostgreSQL row-level security for tenant isolation, envelope-encrypted keys (KMS/OpenBao), Argon2id credentials, passkeys + TOTP, signed and SBOM-attested images, Kyverno admission control, Cilium + Istio ambient mTLS, and a Talos Linux OS with no SSH ([SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md)).

### 📈 Observability

One trace from API call to the remote server's `250 OK`. OpenTelemetry, VictoriaMetrics, Loki, Tempo, Pyroscope, and Grafana. SLOs, alerts, and dashboards are all defined as code, and logs are PII-redacted.

### 🪶 Lightweight and fast

| | Concord Go services |
| :--- | :--- |
| Container image | **10–25 MB** (static, distroless, non-root) |
| Idle memory | **< 40 MB RSS** per service |
| Cold start | **< 300 ms** |
| Send intake | **p50 < 8 ms · p99 < 35 ms** |
| Search | **p99 < 45 ms** |

---

## 🏗 Architecture

```mermaid
flowchart LR
    subgraph In["Ways in"]
        APP["Your backend"]
        AG["AI agents"]
        LEG["Apps via SMTP"]
        USR["Webmail / IMAP users"]
        NET["Internet MTAs"]
    end

    subgraph Adapters["Stateless Go adapters"]
        API["concord-api"]
        MCP["concord-mcp"]
        SMTP["concord-smtp"]
        INBOX["concord-inbox"]
        DNS["concord-dns"]
        WRK["concord-worker"]
    end

    CORE[["🧠 concord-core<br/>Mail Core: policy · tenancy · domains<br/>templates · suppression · lifecycle"]]

    subgraph Engines["Mail engines"]
        KUMO["KumoMTA<br/>outbound"]
        STAL["Stalwart<br/>MX · IMAP · JMAP"]
    end

    APP --> API --> CORE
    AG --> MCP --> CORE
    LEG --> SMTP --> CORE
    USR --> STAL
    NET --> STAL --> INBOX --> CORE
    STAL -. "outbound relay" .-> SMTP
    DNS --> CORE
    CORE -->|"NATS JetStream"| WRK --> KUMO -->|"🌍 recipients"| OUT(("Inbox"))
```

**Every path converges on the Mail Core**, so there is exactly one place where tenancy, deliverability, and abuse rules live. Read [ARCHITECTURE.md](./ARCHITECTURE.md) for the full topology, data paths, failure matrix, and sizing tiers.

---

## 🧰 Tech stack

| Layer | Tools | Why |
| :--- | :--- | :--- |
| **Services** | Go 1.26+, ConnectRPC, Buf, `net/http`, `slog` | Static binaries, tiny footprint, one contract for gRPC and REST |
| **Mail** | KumoMTA (outbound), Stalwart (MX/IMAP/POP3/JMAP), `emersion/go-smtp`, `go-msgauth` | Purpose-built engines; Go owns policy |
| **Data** | PostgreSQL 18 (CloudNativePG, RLS), sqlc + pgx, goose | Type-safe SQL, kernel-level tenant isolation |
| **Messaging and state** | NATS JetStream, Valkey | Fair-share queues, sub-ms rate limits |
| **Search and storage** | Meilisearch, SeaweedFS (S3), ClamAV | Fast search, billions of blobs, malware defense |
| **DNS** | DNSControl, libdns, `miekg/dns`, Unbound | DNS as code, 50+ providers, DNSSEC/DANE |
| **AI access** | Official MCP Go SDK, OAuth 2.1 | Standard agent protocol, scoped access |
| **Platform** | Self-managed on Hetzner Cloud: Kubernetes on Talos, Helm, Argo CD + Rollouts, KEDA, OpenTofu | GitOps, canaries, autoscaling on queue lag |
| **Security** | Cilium, Istio ambient, OpenBao/KMS, ESO, cert-manager, Kyverno, Tetragon | Zero trust, short-lived secrets |
| **Supply chain** | ko, Chainguard static, cosign, Syft, SLSA provenance, Renovate | Signed, minimal, verifiable images |
| **Observability** | OpenTelemetry, VictoriaMetrics, Loki, Tempo, Pyroscope, Grafana, Sloth | Full visibility, SLOs as code |
| **Quality** | golangci-lint v2, testcontainers-go, native fuzzing, k6, gremlins, CodeQL, govulncheck | ≥ 85% coverage (≥ 95% on policy code) |
| **Frontend** | React 19, Next.js (static export), Tailwind, MJML | Installable PWA, responsive templates |

Every choice is justified in an [Architecture Decision Record](./docs/adr/README.md).

---

## 🚀 Quickstart

> Concord is in active development and not in production yet. The local stack sends real mail end to end: the REST API, SMTP submission and MCP all pass the Mail Core's policy, are signed with DKIM and arrive in Mailpit. Business inboxes run in an optional overlay. See the [roadmap](#-roadmap) for what is built and what is missing.

```bash
git clone https://github.com/meghrazchi/concord && cd concord
make setup      # git hooks
make test       # unit tests (race detector on)
make dev        # build the images with ko and start the stack (Docker Compose)
make e2e        # API, SMTP and MCP mail flows against the running stack
```

Local endpoints: API `localhost:8080` · MCP `localhost:8081/mcp` · SMTP submission `localhost:5870` (STARTTLS) and `localhost:4650` (implicit TLS) · Mailpit UI `localhost:8025`. `make dev KUMO=1` routes delivery through KumoMTA; `compose.inbox.yaml` adds Stalwart, ClamAV and `concord-inbox` ([docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md)).

### Send over SMTP

```bash
swaks --server localhost:5870 --tls --auth PLAIN \
  --auth-user apikey --auth-password "$CONCORD_SMTP_KEY" \
  --from billing@acme.test --to ana@example.test --header "Subject: Hello from Concord"
```

---

## ⚙️ Fully automated delivery

| Pipeline | What it automates |
| :--- | :--- |
| `ci.yml` | Lint (Go, proto, SQL, workflows, docs), race-enabled tests, integration tests, fuzz smoke, coverage gates, image builds |
| `security.yml` | CodeQL, govulncheck, gitleaks, Trivy, dependency review, OSSF Scorecard |
| `e2e.yml` | Full-stack mail flows and k6 SLO smoke in the merge queue |
| `release.yml` | SemVer releases, multi-arch signed images, SBOMs, SLSA provenance |
| `deploy.yml` | GitOps promotion to staging, then smoke and deliverability gates, then an approved, canaried production rollout |
| `dns.yml` / `infra.yml` | DNS and infrastructure changes planned on PRs and applied on merge |
| `deliverability.yml` | Every 30 minutes: blocklists, DNS auth records, FCrDNS, certificates, seed-inbox placement |

Nobody runs `kubectl`, edits DNS, or SSHes into a server. The only manual step is the production approval ([docs/CI_CD.md](./docs/CI_CD.md), [docs/DEPLOYMENT.md](./docs/DEPLOYMENT.md)).

---

## 📚 Documentation

| Document | What's inside |
| :--- | :--- |
| [ARCHITECTURE.md](./ARCHITECTURE.md) | Service boundaries, Mail Core API, flows, HA topology, data paths, failure matrix, sizing |
| [PLAN.md](./PLAN.md) | Stack, repo layout, full SQL schema, contracts, **phased implementation roadmap** with exit criteria |
| [SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md) | Email protocol security, platform and supply-chain security, telemetry, SLOs |
| [docs/DELIVERABILITY.md](./docs/DELIVERABILITY.md) | How Concord stays out of spam: policy gates, reputation, abuse prevention, inbound filtering |
| [docs/DNS.md](./docs/DNS.md) | Platform zones, customer domain lifecycle, DKIM rotation, resolver |
| [docs/MCP_AND_TOOLS.md](./docs/MCP_AND_TOOLS.md) | MCP setup, tool catalog, tool-calling export, safety model |
| [docs/DEPLOYMENT.md](./docs/DEPLOYMENT.md) | Environments, Kubernetes layout, canaries, migrations, mail nodes, secrets |
| [docs/CI_CD.md](./docs/CI_CD.md) | Workflows, required checks, workflow security, release flow |
| [docs/TESTING.md](./docs/TESTING.md) | Test pyramid, coverage policy, linting, e2e scenarios |
| [docs/API.md](./docs/API.md) · [docs/SMTP.md](./docs/SMTP.md) · [docs/INBOX.md](./docs/INBOX.md) | REST conventions and webhooks, SMTP submission settings and reply codes, mailboxes and inbound pipeline |
| [docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md) | Local setup, daily commands, how to make common changes, building the developer documentation site (`make docs-site`) |
| [docs/THREAT_MODEL.md](./docs/THREAT_MODEL.md) | Assets, attackers, threats, and the control and test for each |
| [docs/runbooks/](./docs/runbooks/README.md) | Step-by-step response for each alert, bootstrap record, postmortem template |
| [docs/SLA.md](./docs/SLA.md) · [docs/legal/](./docs/legal/README.md) | Service-level and policy drafts (AUP, Privacy, Terms, DPA, sub-processors) |
| [docs/GLOSSARY.md](./docs/GLOSSARY.md) | Email and platform terms |
| [docs/OPERATIONS.md](./docs/OPERATIONS.md) | On-call, incident process, runbook index, backup and disaster recovery, upgrades, capacity |
| [docs/COMPLIANCE.md](./docs/COMPLIANCE.md) | Privacy, data retention, anti-spam law, abuse desk, certification path |
| [docs/adr/](./docs/adr/README.md) | 30 Architecture Decision Records |
| [.claude/skills/](./.claude/skills/) | Engineering skills: scalability, security, observability, deliverability, Go conventions |

---

## 🗺 Roadmap

| Phase | Scope | Status |
| :--- | :--- | :--- |
| 0 | Foundations, tooling, CI/CD, GitOps | 🟡 Mostly built: no `dev` OpenTofu environment, no branch protection as code yet |
| 1 | Mail Core, data layer, tenancy | 🟡 Mostly built: no partitioning yet |
| 2 | Transactional API + SMTP submission | 🟡 Mostly built: KumoMTA charted but switched off (no local-disk StorageClass, no pool-routed injection) and not yet rolled onto a live mail node, no streaming MIME assembly |
| 3 | DNS automation + deliverability engine | 🟡 Partly built: DNS runs inside the core, provider writes for Cloudflare, Hetzner, Route 53, DigitalOcean and Azure (not Google Cloud DNS yet), CNAME-delegated DKIM, seed-inbox test built (needs the real seed mailboxes), opt-in click and open tracking built, BIMI in the DNS plan once DMARC is enforced, per-domain customer certificates obtained and renewed by the edge (built, not yet run against a live CA) |
| 4 | Business inboxes + search | 🟡 Mostly built: Stalwart in the cluster (dev), search, app passwords, import, webmail JMAP proxy, shared mailboxes, Sieve, retention, erase and export; Stalwart backups not running, nothing run against a live Stalwart yet |
| 5 | MCP + tool calling | 🟢 Built: MCP conformance and the e2e agent loop pass in CI; the private beta remains |
| 6 | Templates, marketing, scheduler, web UI | 🟡 Mostly built: templates, contacts, scheduler, campaigns, settings catalog, domain claim rules, Stripe billing, credits ledger, docs site, the organization console with webmail and the staff console; not yet run against a real Stripe account, credit `usage` entries, console gaps (the console session does not sign in to the mailbox yet; the Zero Trust connector's routes to the staff console are not in `deploy/infra`) |
| 7 | Production hardening and launch | ⚪ Early: no backups, DR, chaos or load tests |
| 8 | Self-hosted AI (on-prem only) | ⚪ |

Latest release: [v0.8.0](https://github.com/meghrazchi/concord/releases/tag/v0.8.0). What each phase still lacks, item by item, is in the status notes of [PLAN.md §6](./PLAN.md#6-implementation-roadmap).

---

## 🤝 Contributing

1. Read [CONTRIBUTING.md](./CONTRIBUTING.md), [CLAUDE.md](./CLAUDE.md), and the [`go-service` skill](./.claude/skills/go-service/SKILL.md) for conventions.
2. Use Conventional Commit PR titles (`feat(core): …`). `make lint test` must pass locally (lefthook runs it for you).
3. Architecture or tooling changes need an ADR ([template](./docs/adr/TEMPLATE.md)).
4. Report security issues privately as described in [SECURITY.md](./SECURITY.md).

## 📄 License

Concord is released under the [MIT License](./LICENSE). The mail engines it deploys alongside keep their own licences: KumoMTA is Apache-2.0, and Stalwart is AGPLv3 and runs unmodified as a separate process.

<div align="center">

**Concord: one core, every channel, zero spam.**

</div>
