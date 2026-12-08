# Concord — Email Security Best Practices & Observability Playbook

> Companion documents: [README.md](./README.md) · [ARCHITECTURE.md](./ARCHITECTURE.md) · [PLAN.md](./PLAN.md) · [Deliverability](./docs/DELIVERABILITY.md) · [DNS](./docs/DNS.md) · [Deployment](./docs/DEPLOYMENT.md) · [ADRs](./docs/adr/README.md) · Skills: [`security`](./.claude/skills/security/SKILL.md), [`observability`](./.claude/skills/observability/SKILL.md)

This document defines the mandatory **email protocol security**, **content & application security**, and **end-to-end observability** standards across all Concord services.

---

## Part I: Email Security Best Practices

### 1. Cryptographic Sender Authentication & Transport Standards

| Standard | RFC | Concord Implementation Best Practice |
| :--- | :--- | :--- |
| **SPF (Hosted Macro / Flattened)** | RFC 7208 | Enforce `v=spf1 include:spf.concord.example -all` (graduating from `~all` after verification). Concord's DNS verifier recursively counts lookups (`include`, `a`, `mx`, `ptr`, `exists`, `redirect`) and blocks activation if total lookups exceed `10`. |
| **Dual DKIM Signing + Oversigning** | RFC 6376 / RFC 8463 | Sign outbound messages with **both** a `2048-bit RSA` signature (universal compatibility) and an `Ed25519` signature (compact elliptic-curve security) using `relaxed/relaxed` canonicalization. **Oversign critical headers** (`From:From:To:To:Subject:Subject:Date:Date:Message-ID`) by listing them twice in `h=` so attackers cannot append a second `From:` header in replay attacks. Rotate keys every `90–180 days` via Cloudflare CNAME delegation. |
| **DMARC + Automated `RUA`/`RUF` Ingestion** | RFC 7489 | Enforce strict identifier alignment (`adkim=s; aspf=s` optional, relaxed default). Concord hosts `rua=mailto:dmarc+<domain_token>@dmarc.concord.example`, automatically parses daily gzipped XML reports from Gmail/Yahoo/Microsoft, flags shadow/spoofing IPs in the B2B Console, and guides domains safely from `p=none` → `p=quarantine` → `p=reject`. |
| **ARC (Authenticated Received Chain)** | RFC 8617 | Enabled on Stalwart for all alias forwards (`info@tenant.com` → external Gmail) and shared-list redistributions, sealing original `Authentication-Results` so forwarded messages do not fail recipient DMARC checks. |
| **TLS 1.3, `MTA-STS` & `TLS-RPT`** | RFC 8461 / RFC 8460 | Enforce TLS 1.2+ (prefer TLS 1.3) on `465`, `587`, `993`, `995`, and `443`. Disable plaintext `AUTH` prior to `STARTTLS`. Automatically serve `/.well-known/mta-sts.txt` (`mode: enforce`) for opted-in tenant domains and ingest `TLS-RPT` JSON reports to alert on MITM or certificate negotiation failures. |
| **`DANE` (`TLSA`) & `BIMI` Readiness** | RFC 7672 | Publish DNSSEC-signed `TLSA` records on Concord's `mx1`/`mx2` hostnames; validate tenant `BIMI` `SVG Tiny PS` logos and VMC/CMC certificates so enterprise brands render verified inbox avatars. |
| **FCrDNS (`PTR` ↔ `A` ↔ `EHLO`)** | RFC 5321 | Every outbound KumoMTA IP has a unique `PTR` resolving to `mta-<pool>-<n>.concord.example`, whose `A` record resolves back to that exact IP, matching the SMTP `EHLO` banner verbatim. |

---

### 2. Protocol-Level Attack Defenses

1. **SMTP Smuggling Prevention:**
   - Both Stalwart (inbound) and KumoMTA / `concord-core` (outbound) strictly enforce canonical `<CRLF>.<CRLF>` end-of-data framing and **reject bare `<LF>` or bare `<CR>` line endings** (`550 5.6.11`), eliminating cross-MTA SMTP smuggling vulnerabilities that bypass DMARC.
2. **CRLF & Header Injection Guard:**
   - `concord-core` rejects any API field (`From`, `To`, `Subject`, custom headers) containing `\r`, `\n`, or NUL bytes, strips caller-supplied `DKIM-Signature`, `Authentication-Results`, `Received`, and `Return-Path` headers, and enforces `RFC 5322` `998`-byte line-length folding.
3. **Anti-Spoofing & Cross-Tenant Envelope Lock:**
   - Every SMTP session and REST/MCP token is bound to a single `org_id` (and optional `domain_id` / `allowed_from`). Concord verifies **both** the RFC 5321 envelope `MAIL FROM` and the RFC 5322 header `From:` (and `Sender:`) belong to an `active`, DNS-verified domain owned by that exact `org_id`.
4. **Inbound Cousin-Domain, IDN Homograph & Display-Name Spoof Detection:**
   - Webmail and inbound parse webhooks flag Punycode lookalike domains (`xn--pple-43d.com`), display-name impersonation (external sender whose display name matches an internal org executive), and `Reply-To` domain mismatches with a high-visibility warning banner.

---

### 3. Content, Attachment & Webmail Security

1. **Dual-Path Streaming Malware & Bomb Defense (`internal/scan`):**
   - Applied identically to **inbound MX** and **outbound API/SMTP** attachments:
     - **Magic-Byte Verification:** Blocks executable/script payloads disguised behind benign extensions (`.exe`, `.dll`, `.scr`, `.bat`, `.cmd`, `.vbs`, `.js`, `.hta`, `.msi`, `.lnk`, `.iso`).
     - **Archive Bomb Protection:** Rejects archives exceeding `3` nesting levels, `10,000` member files, or `100:1` decompression ratio.
     - **ClamAV (`clamd` TCP `INSTREAM`):** Scans streaming chunks against hourly `freshclam` signatures (with version-keyed `SHA-256` clean-result caching in Valkey). Fails closed (`451` temp-defer inbound / `503` outbound) if scanner pool is unhealthy.
2. **Outbound Phishing & URL Reputation Guard:**
   - Outbound links in `probation` and `marketing` streams are checked against **Spamhaus DBL**, **PhishTank**, and **Google Safe Browsing** lookup lists. Public URL shorteners (`bit.ly`, `tinyurl.com`, etc.) are rejected in marketing templates to prevent spam-filter penalties and link-cloaking abuse.
3. **Zero-XSS Webmail Sandbox:**
   - HTML emails in the React 19 Webmail UI are sanitized via strict allowlist (`DOMPurify`), rendered inside an isolated `sandbox=""` `<iframe>` with `Content-Security-Policy: default-src 'none'; img-src cid: https://img-proxy.concord.example; style-src 'unsafe-inline'`, and **block remote tracking pixels by default** until user consent.
4. **Scanner-Safe One-Click Unsubscribe & Bot Filtering:**
   - Corporate email security gateways (Mimecast, Proofpoint, Microsoft Defender Safe Links) pre-click `GET` URLs in incoming emails. Concord **never unsubscribes a user on a bare `GET`**—`GET /unsubscribe/{token}` renders a confirmation button, while only signed `POST /unsubscribe/{token}` (`List-Unsubscribe=One-Click` per RFC 8058) executes instant 1-click opt-out! Similarly, open/click analytics filter known security-scanner user-agents and **Apple Mail Privacy Protection (MPP)** proxy pre-fetches into a separate `bot_or_mpp` metric so campaign metrics remain accurate.

---

### 4. Secrets, Access Control & Data Privacy

- **Envelope Encryption (`AES-256-GCM` + `AAD`):** Every DKIM private key, TOTP secret, and customer webhook signing secret is encrypted with a unique per-record `256-bit DEK`, wrapped by a rotatable `KEK` (`v1`, `v2`), binding `org_id || resource_id` as Additional Authenticated Data (`AAD`).
- **`Argon2id` Credential Hashing:** All human passwords and API/SMTP/MCP tokens use `Argon2id` (`m=64 MiB, t=3, p=2`); keys carry structured prefixes (`concord_live_`, `concord_test_`, `concord_mcp_`) supporting GitHub/GitLab secret-scanning auto-revocation.
- **Privacy Retention & Body Redaction:** Organizations can configure automatic body/attachment purge TTLs for sensitive transactional emails (e.g., purge OTP/medical bodies from SeaweedFS after `24h`–`30d` while preserving non-PII delivery status in `email_events`), plus 1-click GDPR subject erasure (`DELETE /v1/privacy/erase`).

---

## Part II: Production Observability & Deliverability Intelligence

### 1. The Three Pillars + External Reputation Telemetry

```mermaid
flowchart LR
    subgraph Sources["Concord Services & External ISPs"]
        GO["Go Services (OTel SDK + slog + Prom)"]
        MAIL["KumoMTA & Stalwart (Prom + Webhooks)"]
        ISP["Google Postmaster, MS SNDS, DMARC RUA, TLS-RPT, DNSBLs"]
    end

    subgraph Pipeline["Telemetry Backbone"]
        PROM["VictoriaMetrics (Prometheus-compatible metrics)"]
        TEMPO["Grafana Tempo (OTel Distributed Traces)"]
        LOKI["Grafana Loki (PII-Redacted JSON Logs)"]
    end

    subgraph Action["Dashboards & Automated Response"]
        GRAF["Grafana Ops & Tenant Deliverability UI"]
        ALERT["Alertmanager (PagerDuty / Slack / Ops Webhooks)"]
        CB["concord-worker-ops (Auto Circuit Breakers)"]
    end

    GO --> PROM & TEMPO & LOKI
    MAIL --> PROM & LOKI
    ISP --> CB --> PROM
    PROM --> GRAF & ALERT
    TEMPO & LOKI --> GRAF
```

---

### 2. End-to-End OpenTelemetry (`OTel`) Distributed Tracing

Every message receives a globally unique W3C `traceparent` at ingress (`POST /v1/send`, `SMTP 587`, or `MX 25`) propagated across:

1. `concord-core` HTTP/SMTP span (`auth`, `valkey_lua_gate`, `clamav_scan`, `seaweedfs_put`)
2. **NATS JetStream** message headers (`traceparent`)
3. `concord-worker-tx` / `concord-worker-mkt` (`liquid_render`, `dkim_load`, `kumo_inject`)
4. **KumoMTA** spool metadata (`X-Concord-Trace-ID`) → emitted back in the async delivery/bounce webhook to `concord-worker-ops`!

Operators can paste any `message_id` into Grafana and inspect the exact millisecond waterfall from API intake to remote Gmail `250 2.0.0 OK`.

---

### 3. PII-Safe Structured Logging (`log/slog`)

- All Go binaries emit structured JSON logs containing `ts`, `level`, `service`, `trace_id`, `org_id`, `domain_id`, `message_id`, `stream`, `recipient_domain`, `smtp_code`, and `enhanced_code` (RFC 3463, e.g., `5.7.26`).
- **Strict Redaction Policy:** `Subject` headers, message bodies, Liquid template variables, full recipient local-parts (logged as `sha256_prefix@gmail.com` in system logs), `Authorization` headers, and DKIM material are **never** written to stdout/Loki.

---

### 4. Golden Signals, Prometheus Metrics & Alerting Matrix

| Metric | Target / Threshold | Alert Severity & Automated Action |
| :--- | :--- | :--- |
| `concord_ip_dnsbl_listed{ip, rbl}` | **`== 0`** (checked every 5m across Spamhaus ZEN, Barracuda, SpamCop) | **P1 Page Immediately** + auto-drain affected IP from KumoMTA pool |
| `concord_tx_e2e_duration_seconds` (`p99`) | **`< 1.0s`** (`> 2.5s` for 3m) | **P1 Page** — scale `concord-worker-tx` / inspect KumoMTA `tx_pool` |
| `concord_core_outbox_fallback_total` | **`== 0` rate** (`> 0` means NATS quorum degraded) | **P2 High** — inspect NATS JetStream RAFT cluster health |
| `concord_isp_deferral_ratio{isp, pool}` (recorded from `concord_isp_delivery_results_total{isp,pool,outcome}`: the `deferred` share) | **`< 5%`** (`> 15%` `421`s for 10m) | **P2 High** — KumoMTA `shaping.toml` auto-throttles; ops reviews Postmaster |
| `concord_domain_hard_bounce_ratio_24h` (histogram by `stream`; the breaker judges each domain in code, no domain label) | **`<= 4.0%`** (min 100 sends) | **Automated Tenant Action** — trips domain marketing circuit breaker + tenant webhook |
| `concord_domain_complaint_ratio_24h` (histogram by `stream`, as above) | **`<= 0.08%`** (FBL + Postmaster) | **Automated Tenant Action** — pauses marketing stream + notifies org admins |
| `concord_clamav_signature_age_seconds` | **`< 7200s` (`2h`)** (`> 14400s` / `4h`) | **P2 High** — `freshclam` update stalled |
| `concord_tls_rpt_failure_total{policy_type, result_type}` (the console shows the domain) | **`== 0`** | **P3 Warning** — surfaces certificate/MTA-STS issue in tenant DNS console |
| `concord_cert_expiry_seconds` | **`> 14 days`** | **P2 High** — ACME Let's Encrypt renewal check |

---

## Part III: Platform, Runtime & Supply-Chain Security

> Decisions: [ADR-013](./docs/adr/ADR-013-separated-mail-core-and-api-first-contracts.md) · [ADR-018](./docs/adr/ADR-018-container-images-and-supply-chain-security.md) · [ADR-022](./docs/adr/ADR-022-zero-trust-runtime-security.md)

### 1. Zero-trust service mesh around the Mail Core

| Layer | Control |
| :--- | :--- |
| Identity | Istio ambient (ztunnel) issues SPIFFE identities per Kubernetes service account; all pod-to-pod traffic is mTLS |
| L4 policy | Cilium default-deny; only listed adapters can reach `concord-core:8443`; only `concord-core` and the migrator can reach PgBouncer tenant roles |
| L7 policy | Istio `AuthorizationPolicy` per RPC path (`/concord.core.v1.DeliveryService/*` → `concord-worker` only) |
| In-app | `concord-core` re-checks the caller SPIFFE ID against a per-RPC allow list, then principal scopes (defense in depth) |
| Node | WireGuard node-to-node encryption; Talos (no SSH, immutable, API-only); Tetragon alerts on any `exec` in Go pods |

### 2. Secrets & keys

- **Root of trust:** self-managed OpenBao Transit holds the KEKs ([ADR-028](./docs/adr/ADR-028-self-managed-infrastructure.md)). DEKs are per record (ADR-011). KEK rotation re-wraps DEKs in a background job without decrypting payloads.
- **Dynamic credentials:** OpenBao database engine issues 24 h PostgreSQL credentials per service via External Secrets Operator.
- **Git:** only SOPS + age encrypted bootstrap values; `gitleaks` runs in pre-commit and CI.
- **CI:** GitHub OIDC only (GHCR, cosign, cloud, OpenTofu state). No long-lived tokens in repo secrets except environment-scoped DNS/seed credentials.

### 3. Software supply chain

| Stage | Control |
| :--- | :--- |
| Source | Branch ruleset, signed commits, CODEOWNERS, merge queue, Conventional Commits |
| Dependencies | Renovate (digest-pinned actions/images), `govulncheck`, dependency-review (license + CVE), OSSF Scorecard |
| Build | ko reproducible builds, `-trimpath`, hermetic GitHub-hosted runners with `harden-runner` |
| Artifacts | cosign keyless signatures, SPDX SBOM attestation, SLSA build provenance |
| Deploy | Kyverno `verifyImages` (signature + provenance subject = this repo's `release.yml`), digest-only references |
| Runtime | Trivy Operator continuous CVE scans of running images; Tetragon runtime policies |

### 4. Kubernetes pod baseline (Kyverno-enforced)

`runAsNonRoot`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, `seccompProfile: RuntimeDefault`, no `hostPath`/`hostNetwork` outside the `concord-mail` namespace, resource requests required, images from `ghcr.io/<org>/*` only.

### 5. Application security testing

- SAST: CodeQL (`security-extended`), gosec (via golangci-lint).
- Fuzzing: SMTP framing, MIME, search AST, SPF/DMARC parsers, VERP codec (PR smoke + nightly long runs).
- DAST: OWASP ZAP baseline against staging API/console nightly.
- Annual third-party penetration test plus a bug bounty after GA.

---

## Part IV: Service Level Objectives (SLOs-as-Code)

Defined with Sloth in `deploy/observability/slos/` ([ADR-024](./docs/adr/ADR-024-observability-stack-lgtm-and-slos-as-code.md)); multi-window, multi-burn-rate alerts are generated from them.

| SLO | SLI | Objective (30 d) |
| :--- | :--- | :--- |
| Send API availability | non-5xx / all `POST /v1/send/*` | 99.95% |
| Send API latency | `concord-core.SendMessage` p99 < 35 ms | 99% of minutes |
| SMTP submission availability | sessions not ending in `4xx` caused by Concord (`421`, `451 4.3.x`) | 99.95% |
| Transactional end-to-end | accepted → handed to remote MTA < 1 s (excluding remote deferrals) | 99% |
| Inbound acceptance | MX sessions not rejected for internal errors | 99.99% |
| Search latency | p99 < 45 ms | 99% of minutes |
| MCP tool availability | non-error tool results excluding user errors | 99.9% |
| DNS verification freshness | domains checked within 6 h | 99.9% |

### Synthetic canaries (every 5 min)

API health, MCP `tools/list`, SMTP banner + STARTTLS + AUTH on 465/587, IMAP login, MTA-STS policy fetch, and a **send-and-receive loop** (Concord → external seed mailbox → IMAP fetch → verify `Authentication-Results`).
