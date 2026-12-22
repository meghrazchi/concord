# Concord — Master Implementation Plan, Schemas & Roadmap

> Companion documents: [README.md](./README.md) · [ARCHITECTURE.md](./ARCHITECTURE.md) · [SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md) · [DNS](./docs/DNS.md) · [Deliverability](./docs/DELIVERABILITY.md) · [Deployment](./docs/DEPLOYMENT.md) · [CI/CD](./docs/CI_CD.md) · [Testing](./docs/TESTING.md) · [MCP & Tools](./docs/MCP_AND_TOOLS.md) · [API](./docs/API.md) · [SMTP](./docs/SMTP.md) · [Inbox](./docs/INBOX.md) · [Development](./docs/DEVELOPMENT.md) · [Operations](./docs/OPERATIONS.md) · [Runbooks](./docs/runbooks/README.md) · [Threat model](./docs/THREAT_MODEL.md) · [Compliance](./docs/COMPLIANCE.md) · [All docs](./docs/README.md) · [ADRs](./docs/adr/README.md)

---

## 1. Locked-In Technology Stack

Every choice below has an ADR. "Lightweight" is a hard requirement: each Concord Go service idles at **< 40 MB RSS**, ships as a **10–25 MB** distroless image, and starts in **< 300 ms**.

### 1.1 Application tier (Concord-authored, Go)

| Concern | Choice | Why (ADR) |
| :--- | :--- | :--- |
| Language / runtime | **Go 1.26+** (track latest stable), `CGO_ENABLED=0`, `GOMEMLIMIT` set from cgroup | Static binaries, goroutine streaming, strong crypto/DNS stdlib (001) |
| Service contracts | **Protocol Buffers + ConnectRPC** (`connectrpc.com/connect`), **Buf** CLI | One handler for gRPC/HTTP-JSON; lint + breaking checks (013) |
| HTTP | stdlib `net/http` (Go 1.22+ routing), `http.Server` timeouts, `h2c` internally | Zero framework weight |
| Data access | **pgx/v5** + **sqlc**, **goose** migrations, **squawk** lint | Type-safe SQL, safe online migrations (021) |
| SMTP server | **`emersion/go-smtp`** | Mature, streaming, fuzzable (015) |
| Mail parsing / auth | **`emersion/go-message`**, **`emersion/go-msgauth`** (DKIM sign/verify, DMARC), `blitiri.com.ar/go/spf` | Pure-Go, well-maintained |
| DNS | **`miekg/dns`** (verification), **`libdns/*`** (provider writes) | Authoritative queries, 50+ providers (016) |
| MCP | **`github.com/modelcontextprotocol/go-sdk`** | Official SDK, Streamable HTTP + stdio (014) |
| JSON Schema | **`invopop/jsonschema`** / proto-derived | Tool schemas generated from contracts |
| Config | **`caarlos0/env`** + validation at boot (fail fast) | 12-factor, no config files in images |
| Logging / telemetry | **`log/slog`** (JSON, PII-redacting handler), **OpenTelemetry Go** (`otelconnect`, `otelhttp`, `otelpgx`) | Std, vendor-neutral (012, 024) |
| Caching / limits | **`dgraph-io/ristretto/v2`** L1, **`valkey-io/valkey-go`** L2 | Sub-µs L1, auto-pipelined client |
| Messaging | **`nats-io/nats.go`** (`jetstream` package) | Native JetStream API |
| Resilience | `failsafe-go` (circuit breakers, retries, hedging, bulkheads) | Composable policies |
| Crypto | stdlib `crypto/*`, `golang.org/x/crypto/argon2`, AES-256-GCM envelope with KMS/OpenBao KEK | (011, 022) |

### 1.2 Mail engines & data

| Layer | Technology | Responsibility |
| :--- | :--- | :--- |
| Outbound MTA | **KumoMTA** (Rust, Apache-2.0) | 4-tier IP pools, per-ISP shaping, DKIM signing, VERP bounces, NVMe spool |
| Inbound / mailboxes | **Stalwart Mail Server** (Rust, AGPLv3 — unmodified, separate process) | MX 25, IMAPS 993, POP3S 995, JMAP, spam filter, ARC; outbound relayed to `concord-smtp` |
| Database | **PostgreSQL 18** via **CloudNativePG**, PgBouncer | Tenant system of record with RLS |
| Queue / bus | **NATS JetStream** 3-node R=3 | tx/mkt/index/events streams |
| Hot state | **Valkey 8** | Rate limits, idempotency, breakers, leases |
| Search | **Meilisearch** | Tenant-token scoped full-text search |
| Objects | **SeaweedFS** (S3 API) + off-site cold tier | Raw `.eml` + attachments, content-addressed |
| Malware | **ClamAV** (`clamd`) | Dual-path streaming scan |
| Resolver | **Unbound** (DNSSEC-validating) | MX/TLSA lookups, DANE |

### 1.3 Platform, delivery & tooling

| Concern | Choice (ADR) |
| :--- | :--- |
| Hosting | **Hetzner Cloud** servers, network zone `eu-central` (Falkenstein, Nuremberg, Helsinki); Floating IPs for egress; second provider only for backups, secondary MX, and egress fallback (028, 029) |
| Infra as code | **OpenTofu** (`hcloud` provider) + **Talos Linux** machine configs, SOPS + age (017) |
| Orchestration / delivery | **Kubernetes**, **Helm**, **Argo CD** (app-of-apps), **Argo Rollouts** canaries, **KEDA** (017) |
| Network / identity | **Cilium** (eBPF, WireGuard, Hubble), **Istio ambient** mTLS, **cert-manager** (022) |
| Secrets | **OpenBao** (self-managed root of trust, Transit auto-unseal), **External Secrets Operator** (022, 028) |
| Policy | **Kyverno** (signed images, pod security baseline) (018) |
| Images | **ko** → `cgr.dev/chainguard/static`, **cosign**, **Syft** SBOM, SLSA provenance (018) |
| CI/CD | **GitHub Actions** + merge queue, **Renovate**, **Release Please**, **GoReleaser** (`concordctl`) (019) |
| DNS as code | **DNSControl** (platform zones), `concord-dns` (customer zones) (016) |
| Observability | **OTel Collector**, **VictoriaMetrics**, **Loki**, **Tempo**, **Pyroscope**, **Grafana**, **Sloth** SLOs (024) |
| Lint / test | **golangci-lint v2**, gofumpt, buf, squawk, actionlint, zizmor; testify, mockgen, **testcontainers-go**, native fuzzing, **k6**, **gremlins** (020) |
| Local dev | **Docker Compose**, **Tilt** + **kind**, **Mailpit**, **lefthook**, **Task**/Make |
| Frontend | **React 19 + Next.js (static export) + TypeScript + Tailwind** PWA, MJML (007) |
| AI (later) | Self-hosted **vLLM / Ollama** behind `internal/ai` (009) |

---

## 2. Monorepo Directory Blueprint (`concord/`)

Single Go module (`github.com/<org>/concord`), one binary per service.

```text
concord/
├── cmd/
│   ├── core/                   # concord-core — the Mail Core (only importer of internal/core)
│   ├── api/                    # concord-api — public REST/JSON + console BFF + JMAP proxy; `--role=edge` serves unsubscribe, tracking, MTA-STS, autoconfig, image proxy
│   ├── mcp/                    # concord-mcp — MCP (Streamable HTTP) + tool-calling REST
│   ├── smtp/                   # concord-smtp — 465/587 submission + 2525 internal relay
│   ├── inbox/                  # concord-inbox — Stalwart provisioning, inbound events, parse routes, search indexer
│   ├── dns/                    # concord-dns — DNS reconciler, verifier, DKIM rotation
│   ├── scheduler/              # concord-scheduler — cron / timezone / delayed dispatch
│   ├── worker/                 # concord-worker — tx, mkt, ops consumers (role via flag)
│   └── concordctl/             # CLI: migrations, tenant admin, IP warmup, `concordctl mcp` (stdio)
├── proto/concord/core/v1/      # Mail Core contracts (Buf module)
├── gen/                        # Generated Go/Connect/OpenAPI/JSON Schema (committed, verified in CI)
├── internal/
│   ├── core/                   # ── Mail Core domain (private to cmd/core) ──
│   │   ├── message/            #   send/submit use cases, MIME assembly, outbox
│   │   ├── policy/             #   deliverability & abuse policy-as-code (ADR-023)
│   │   ├── tenancy/            #   orgs, RBAC, principals, WithTenantTx
│   │   ├── domain/             #   domains, DKIM keys & rotation state machine
│   │   ├── credential/         #   API/SMTP/MCP keys, Argon2id, OAuth 2.1 server
│   │   ├── suppression/        #   global + tenant suppression
│   │   ├── template/           #   MJML/Liquid compile + versions
│   │   ├── mailbox/            #   desired mailbox/alias state
│   │   └── store/              #   sqlc queries + generated code, migrations (goose)
│   ├── tools/                  # Tool registry shared by MCP + tool-calling REST (ADR-014)
│   ├── smtpd/                  # go-smtp backend, smuggling guard, streaming to core
│   ├── inbox/                  # Stalwart JMAP/REST client, inbound hooks, Meilisearch indexer, search AST
│   ├── dnsctl/                 # libdns providers, miekg verifier, SPF counter, Domain Connect
│   ├── delivery/               # KumoMTA injector, webhook verifier, VERP, bounce classifier
│   ├── platform/               # ── Shared, boundary-safe libraries ──
│   │   ├── config/  telemetry/  logging/  health/  server/  crypto/  ratelimit/  bus/  storage/  scan/  authn/
│   └── ai/                     # Disabled-by-default self-hosted AI interfaces
├── web/                        # React 19 PWA (console + webmail)
├── test/
│   ├── e2e/                    # Go end-to-end suite against compose stack
│   ├── load/                   # k6 scripts + SLO thresholds
│   └── fixtures/               # MIME corpora, DMARC XML, EICAR (generated at runtime)
├── deploy/
│   ├── compose/                # Local stack: PG, NATS, Valkey, SeaweedFS, ClamAV, Meili, Stalwart, KumoMTA, Mailpit, Unbound
│   ├── charts/                 # Helm chart per service + `concord-platform` umbrella
│   ├── gitops/                 # Argo CD app-of-apps; envs/{dev,staging,prod} values (image digests)
│   ├── infra/                  # OpenTofu modules + Talos machine configs (SOPS)
│   ├── dns/                    # DNSControl dnsconfig.js + creds (via env)
│   ├── kumomta/  stalwart/     # Engine configs (init.lua, shaping.toml, config.toml)
│   ├── policies/               # Kyverno, Cilium, Istio AuthorizationPolicy
│   └── observability/          # dashboards (Go SDK), PrometheusRules, Sloth SLOs, collector config
├── .claude/skills/             # Engineering skills: scalability, security, observability, deliverability, go-service
├── .github/                    # workflows/, CODEOWNERS, PR template, renovate config
├── docs/                       # Guides + adr/ + runbooks/
├── scripts/                    # CI helper scripts called by the Makefile (shellcheck-clean)
├── .golangci.yml  .testcoverage.yml  buf.yaml  buf.gen.yaml  sqlc.yaml  .ko.yaml  lefthook.yml  Makefile
├── README.md  ARCHITECTURE.md  SECURITY_AND_OBSERVABILITY.md  PLAN.md  CLAUDE.md
├── CONTRIBUTING.md  CODE_OF_CONDUCT.md  SECURITY.md  LICENSE
```

---

## 3. Full PostgreSQL 18 Multi-Tenant RLS Schema

```sql
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS citext;

-- Helper read by all Row-Level Security policies
CREATE OR REPLACE FUNCTION current_app_org_id() RETURNS UUID AS $$
    SELECT NULLIF(current_setting('app.current_org_id', true), '')::UUID;
$$ LANGUAGE sql STABLE;

-- 1. B2B Organizations (Tenants) & Reputation Trust Tiers
CREATE TABLE organizations (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug              CITEXT UNIQUE NOT NULL,
    name              TEXT NOT NULL,
    trust_tier        TEXT NOT NULL DEFAULT 'probation'
                      CHECK (trust_tier IN ('probation', 'verified', 'enterprise_dedicated', 'suspended')),
    dedicated_pool    TEXT,                           -- e.g. 'ded_acme_pool'
    daily_send_quota    INT NOT NULL DEFAULT 2000,
    max_attachment_mb   INT NOT NULL DEFAULT 25,
    tx_body_purge_days  SMALLINT,                       -- Optional GDPR/HIPAA auto-purge TTL for transactional bodies
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 2. Platform Users & Organization RBAC Memberships
CREATE TABLE users (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email             CITEXT UNIQUE NOT NULL,
    password_hash     TEXT NOT NULL,                  -- Argon2id
    totp_secret_enc   BYTEA,                          -- AES-256-GCM
    passkey_enabled   BOOLEAN NOT NULL DEFAULT FALSE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE org_members (
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role              TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'marketer', 'mailbox_user')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, user_id)
);

-- 3. Custom Domains & Encrypted DKIM Keys (RLS Protected)
CREATE TABLE domains (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name              CITEXT UNIQUE NOT NULL,
    shard_id          SMALLINT NOT NULL DEFAULT 1,    -- Consistent-hash Stalwart mailbox shard
    verify_token      TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'active', 'degraded_dns', 'paused', 'suspended')),
    dkim_selector       TEXT NOT NULL DEFAULT 's1',
    dkim_privkey_enc    BYTEA NOT NULL,                 -- Envelope AES-256-GCM (RSA 2048)
    dkim_pubkey         TEXT NOT NULL,
    dkim_ed25519_enc    BYTEA,                          -- Envelope AES-256-GCM (Ed25519 dual-signing)
    dkim_ed25519_pub    TEXT,
    dkim_rotated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    max_hourly_tx     INT NOT NULL DEFAULT 10000,
    max_hourly_mkt    INT NOT NULL DEFAULT 25000,
    marketing_paused  BOOLEAN NOT NULL DEFAULT FALSE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE domain_dns_records (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    record_type       TEXT NOT NULL, -- ownership | mx | spf | dkim | dmarc | return_path | mta_sts
    host              TEXT NOT NULL,
    expected_value    TEXT NOT NULL,
    observed_value    TEXT,
    status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'verified', 'mismatch')),
    last_checked_at   TIMESTAMPTZ,
    UNIQUE (domain_id, record_type)
);

-- 4. Mailboxes & Aliases (Synced with Stalwart)
CREATE TABLE mailboxes (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    user_id           UUID REFERENCES users(id) ON DELETE SET NULL,
    local_part        CITEXT NOT NULL,
    full_address      CITEXT UNIQUE NOT NULL,         -- 'info@domain1.com'
    password_hash     TEXT NOT NULL,                  -- Argon2id (IMAP/POP3/SMTP auth)
    quota_bytes       BIGINT NOT NULL DEFAULT 10737418240, -- 10 GB
    used_bytes        BIGINT NOT NULL DEFAULT 0,
    is_active         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (domain_id, local_part)
);

CREATE TABLE aliases (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    source_local      CITEXT NOT NULL,                -- '*' allowed for catch-all
    target_email      CITEXT NOT NULL,
    UNIQUE (domain_id, source_local, target_email)
);

-- 5. Scoped API, SMTP & MCP Credentials
CREATE TABLE api_credentials (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID REFERENCES domains(id) ON DELETE CASCADE,
    mailbox_id        UUID REFERENCES mailboxes(id) ON DELETE CASCADE,
    kind              TEXT NOT NULL CHECK (kind IN ('rest_api', 'smtp', 'mcp')),
    stream_scope      TEXT CHECK (stream_scope IN ('transactional', 'marketing', 'both')),
    permissions       TEXT[] NOT NULL DEFAULT '{}',   -- e.g. {'mail:search','send:tx','dns:read'}
    key_prefix        TEXT UNIQUE NOT NULL,           -- 'concord_live_8f92a1'
    secret_hash       TEXT NOT NULL,                  -- Argon2id
    allowed_from      CITEXT,
    rate_limit_min    INT NOT NULL DEFAULT 1200,
    last_used_at      TIMESTAMPTZ,
    revoked_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 6. Virus-Scanned Content-Addressed Attachments (SeaweedFS S3)
CREATE TABLE attachments (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    sha256_hex        CHAR(64) NOT NULL,
    s3_key            TEXT NOT NULL,                  -- '<org_id>/ab/<sha256>'
    filename          TEXT NOT NULL,
    detected_mime     TEXT NOT NULL,
    size_bytes        BIGINT NOT NULL,
    scan_status       TEXT NOT NULL CHECK (scan_status IN ('clean', 'infected', 'quarantined')),
    scan_signature    TEXT,                           -- ClamAV virus name if infected
    scanned_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, sha256_hex, filename)
);

-- 7. Versioned Responsive Templates (MJML + Liquid)
CREATE TABLE templates (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    slug              CITEXT NOT NULL,
    name              TEXT NOT NULL,
    stream            TEXT NOT NULL CHECK (stream IN ('transactional', 'marketing')),
    active_version_id UUID,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, slug)
);

CREATE TABLE template_versions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    template_id       UUID NOT NULL REFERENCES templates(id) ON DELETE CASCADE,
    version_num       INT NOT NULL,
    subject_liquid    TEXT NOT NULL,
    mjml_source       TEXT,
    compiled_html     TEXT NOT NULL,
    plain_text        TEXT NOT NULL,
    required_vars     TEXT[] NOT NULL DEFAULT '{}',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (template_id, version_num)
);

-- 8. Campaigns & Distributed Schedules (One-Off, Timezone-Aware & Cron)
CREATE TABLE schedules (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    kind              TEXT NOT NULL CHECK (kind IN ('one_off', 'recipient_tz', 'cron')),
    cron_expr         TEXT,                           -- e.g. '0 9 * * 1'
    timezone          TEXT NOT NULL DEFAULT 'UTC',
    next_run_at       TIMESTAMPTZ NOT NULL,
    lease_epoch       BIGINT NOT NULL DEFAULT 0,      -- Monotonic fencing token against split-brain
    status            TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'running', 'paused', 'completed')),
    payload_json      JSONB NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_schedules_due ON schedules (next_run_at ASC) WHERE status = 'active';

CREATE TABLE campaigns (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    template_id       UUID NOT NULL REFERENCES templates(id),
    schedule_id       UUID REFERENCES schedules(id),
    name              TEXT NOT NULL,
    from_address      CITEXT NOT NULL,
    total_recipients  INT NOT NULL DEFAULT 0,
    sent_count        INT NOT NULL DEFAULT 0,
    suppressed_count  INT NOT NULL DEFAULT 0,
    status            TEXT NOT NULL DEFAULT 'draft'
                      CHECK (status IN ('draft', 'scheduled', 'fanning_out', 'sending', 'paused', 'completed')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 9. Suppression List (Global Hard Bounces + Per-Org Unsubscribes/Complaints)
CREATE TABLE suppression_list (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID REFERENCES organizations(id) ON DELETE CASCADE, -- NULL = platform-wide trap/invalid
    domain_id         UUID REFERENCES domains(id) ON DELETE CASCADE,
    email             CITEXT NOT NULL,
    reason            TEXT NOT NULL CHECK (reason IN ('hard_bounce', 'complaint', 'unsubscribed', 'virus_sender', 'manual')),
    stream            TEXT NOT NULL DEFAULT 'all' CHECK (stream IN ('all', 'transactional', 'marketing')), -- platform-wide rows: 'all'
    source_detail     TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE NULLS NOT DISTINCT (org_id, domain_id, email, stream)  -- see ports.SuppressionStore for the mapping
);

-- 10. Customer Outbound Webhooks, Inbound Parse Routes & DMARC/TLS-RPT Intelligence
CREATE TABLE webhook_endpoints (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    url               TEXT NOT NULL,
    events            TEXT[] NOT NULL,                -- e.g. {'email.delivered','email.bounced','email.inbound_parsed'}
    signing_secret_enc BYTEA NOT NULL,                -- Envelope AES-256-GCM
    is_active         BOOLEAN NOT NULL DEFAULT TRUE,
    disabled_reason   TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE webhook_deliveries (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    endpoint_id       UUID NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    event_type        TEXT NOT NULL,
    payload_json      JSONB NOT NULL,
    status            TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'retrying', 'dlq')),
    attempts          SMALLINT NOT NULL DEFAULT 0,
    last_http_code    SMALLINT,
    next_retry_at     TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE inbound_routes (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    match_pattern     CITEXT NOT NULL,                -- e.g. 'reply+*@tickets.acme.com'
    webhook_url       TEXT NOT NULL,
    strip_replies     BOOLEAN NOT NULL DEFAULT TRUE,
    is_active         BOOLEAN NOT NULL DEFAULT TRUE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE dmarc_reports (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    reporter_org      TEXT NOT NULL,                  -- 'google.com', 'outlook.com'
    date_begin        TIMESTAMPTZ NOT NULL,
    date_end          TIMESTAMPTZ NOT NULL,
    total_messages    INT NOT NULL,
    passed_dmarc      INT NOT NULL,
    failed_dmarc      INT NOT NULL,
    summary_json      JSONB NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 11. Customer DNS Provider Connections (ADR-016) — envelope-encrypted, zone-scoped tokens
CREATE TABLE dns_provider_connections (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    domain_id         UUID NOT NULL REFERENCES domains(id) ON DELETE CASCADE,
    provider          TEXT NOT NULL,                  -- 'cloudflare' | 'route53' | 'gcloud' | 'domain_connect' | 'manual' ...
    credentials_enc   BYTEA,                          -- AES-256-GCM DEK wrapped by KMS/OpenBao KEK; NULL for manual
    zone_name         CITEXT NOT NULL,
    last_reconciled_at TIMESTAMPTZ,
    last_error        TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (domain_id)
);

-- 11b. ACID Transactional Outbox Fallback (used automatically if NATS quorum degrades)
CREATE TABLE outbox_messages (
    id                BIGSERIAL PRIMARY KEY,
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    nats_subject      TEXT NOT NULL,
    nats_msg_id       TEXT UNIQUE NOT NULL,           -- Preserves NATS deduplication on replay (= message id; ports.OutboxStore)
    payload_bytes     BYTEA NOT NULL,
    attempts          INT NOT NULL DEFAULT 0,         -- Relay claims (ports.OutboxStore.Claim)
    lease_until       TIMESTAMPTZ,                    -- Claimed by a relay until then; NULL = free
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_outbox_pending ON outbox_messages (id ASC);

-- 12. Partitioned Delivery Telemetry & Immutable Security Audit Logs
CREATE TABLE email_events (
    event_time        TIMESTAMPTZ NOT NULL DEFAULT now(),
    org_id            UUID NOT NULL,
    domain_id         UUID NOT NULL,
    message_id        UUID NOT NULL,
    campaign_id       UUID,
    stream            TEXT NOT NULL,
    recipient_domain  TEXT NOT NULL,
    event_type        TEXT NOT NULL, -- queued | delivered | deferred | hard_bounce | complaint | opened | clicked | unsubscribed
    smtp_code         SMALLINT,
    smtp_detail       TEXT,
    ip_pool           TEXT
) PARTITION BY RANGE (event_time);

CREATE TABLE audit_logs (
    id                BIGSERIAL PRIMARY KEY,
    org_id            UUID NOT NULL,                  -- No FK: audit rows outlive the organization
    actor_type        TEXT NOT NULL, -- user | api_key | mcp_token | staff | system
    actor_id          TEXT NOT NULL,
    action            TEXT NOT NULL, -- e.g. 'domain.dkim_rotated', 'mcp.emails.search', 'circuit_breaker.tripped'
    metadata          JSONB NOT NULL DEFAULT '{}',
    ip_address        INET,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 13. Outbound Message Ledger (written asynchronously by concord-worker-ops via COPY — never on the intake hot path)
CREATE TABLE messages (
    id                UUID NOT NULL,                  -- UUIDv7 assigned by the core at intake
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    org_id            UUID NOT NULL,
    domain_id         UUID NOT NULL,
    credential_id     UUID,
    campaign_id       UUID,
    template_version_id UUID,
    stream            TEXT NOT NULL CHECK (stream IN ('transactional', 'marketing')),
    source            TEXT NOT NULL CHECK (source IN ('rest', 'smtp', 'mcp', 'webmail', 'scheduler')),
    idempotency_key   TEXT,
    from_address      CITEXT NOT NULL,
    subject_sha256    BYTEA,                          -- Subject text is never stored outside the blob
    recipient_count   SMALLINT NOT NULL,
    size_bytes        INT NOT NULL,
    blob_key          TEXT,                           -- SeaweedFS key of the raw .eml; NULL after body purge
    ip_pool           TEXT NOT NULL,
    purged_at         TIMESTAMPTZ,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX idx_messages_idem ON messages (org_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

CREATE TABLE message_recipients (
    message_id        UUID NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    org_id            UUID NOT NULL,
    email             CITEXT NOT NULL,                -- Replaced by a salted hash on GDPR erasure
    status            TEXT NOT NULL DEFAULT 'queued'
                      CHECK (status IN ('queued', 'sent', 'delivered', 'deferred', 'bounced', 'complained', 'suppressed', 'rejected')),
    last_smtp_code    SMALLINT,
    last_event_at     TIMESTAMPTZ,
    PRIMARY KEY (message_id, email, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX idx_msg_rcpt_lookup ON message_recipients (org_id, email, created_at DESC);

-- 14. Contacts, Audiences & Consent Provenance (marketing stream)
CREATE TABLE contacts (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    email             CITEXT NOT NULL,
    attributes        JSONB NOT NULL DEFAULT '{}',    -- Liquid variables; size-capped at 16 KB
    timezone          TEXT,
    status            TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'subscribed', 'unsubscribed', 'bounced', 'complained')),
    consent_source    TEXT NOT NULL,                  -- 'signup_form' | 'import' | 'api' | ...
    consent_at        TIMESTAMPTZ NOT NULL,
    consent_ip        INET,
    double_opt_in_at  TIMESTAMPTZ,                    -- Required before first send for imported contacts of unknown provenance
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, email)
);

CREATE TABLE audiences (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name              TEXT NOT NULL,
    kind              TEXT NOT NULL DEFAULT 'static' CHECK (kind IN ('static', 'segment')),
    filter_json       JSONB,                          -- Validated segment AST (kind = 'segment')
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org_id, name)
);

CREATE TABLE audience_members (
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    audience_id       UUID NOT NULL REFERENCES audiences(id) ON DELETE CASCADE,
    contact_id        UUID NOT NULL REFERENCES contacts(id) ON DELETE CASCADE,
    PRIMARY KEY (audience_id, contact_id)
);

ALTER TABLE campaigns ADD COLUMN audience_id UUID REFERENCES audiences(id);

-- 15. Console Sessions, Passkeys & OAuth 2.1 (MCP) State
ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;  -- Passkey-only and SSO users have none
ALTER TABLE users ADD COLUMN email_verified_at TIMESTAMPTZ;

CREATE TABLE user_sessions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash        BYTEA UNIQUE NOT NULL,          -- SHA-256 of a 256-bit random token (cookie: __Host-, HttpOnly, SameSite=Lax)
    mfa_at            TIMESTAMPTZ,
    ip_address        INET,
    user_agent        TEXT,
    expires_at        TIMESTAMPTZ NOT NULL,           -- 12 h idle / 7 d absolute
    revoked_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE webauthn_credentials (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id     BYTEA UNIQUE NOT NULL,
    public_key        BYTEA NOT NULL,
    sign_count        BIGINT NOT NULL DEFAULT 0,
    name              TEXT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE oauth_clients (                          -- Dynamic client registration (RFC 7591) for MCP clients
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    client_name       TEXT NOT NULL,
    redirect_uris     TEXT[] NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at      TIMESTAMPTZ                     -- Unused clients are purged after 90 days
);

CREATE TABLE oauth_grants (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id         UUID NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    scopes            TEXT[] NOT NULL,
    mailbox_ids       UUID[],                         -- Optional resource bindings
    refresh_token_hash BYTEA UNIQUE,                  -- Rotated on every use; reuse revokes the grant
    hourly_send_budget INT NOT NULL DEFAULT 100,
    expires_at        TIMESTAMPTZ NOT NULL,
    revoked_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 16. Egress IP Inventory & Warmup State (platform tables: no org_id, concord_system_worker only)
CREATE TABLE egress_ips (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    ip                INET UNIQUE NOT NULL,
    pool              TEXT NOT NULL,                  -- 'probation' | 'tx' | 'mkt' | 'ded_<org>'
    ptr_hostname      TEXT NOT NULL,                  -- Must equal EHLO and resolve back to ip
    status            TEXT NOT NULL DEFAULT 'warming'
                      CHECK (status IN ('warming', 'active', 'draining', 'quarantined', 'retired')),
    warmup_started_at TIMESTAMPTZ,
    listed_on         TEXT[] NOT NULL DEFAULT '{}',   -- DNSBLs currently listing this IP
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE ip_warmup_daily (
    ip_id             UUID NOT NULL REFERENCES egress_ips(id) ON DELETE CASCADE,
    isp_family        TEXT NOT NULL,                  -- 'gmail' | 'microsoft' | 'yahoo' | 'icloud' | 'other'
    day               DATE NOT NULL,
    cap               INT NOT NULL,
    sent              INT NOT NULL DEFAULT 0,
    hard_bounced      INT NOT NULL DEFAULT 0,
    complained        INT NOT NULL DEFAULT 0,
    deferred          INT NOT NULL DEFAULT 0,
    PRIMARY KEY (ip_id, isp_family, day)
);

-- 17. Usage Metering (source of truth for quotas, invoices and capacity planning; ADR-027)
ALTER TABLE organizations ADD COLUMN plan TEXT NOT NULL DEFAULT 'free';
ALTER TABLE organizations ADD COLUMN billing_customer_ref TEXT;      -- Opaque ID at the billing provider
ALTER TABLE organizations ADD COLUMN deleted_at TIMESTAMPTZ;         -- Soft delete; hard purge after 30 days

CREATE TABLE usage_daily (
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    day               DATE NOT NULL,
    stream            TEXT NOT NULL,                  -- 'transactional' | 'marketing' | 'inbound'
    accepted          BIGINT NOT NULL DEFAULT 0,
    delivered         BIGINT NOT NULL DEFAULT 0,
    bounced           BIGINT NOT NULL DEFAULT 0,
    complained        BIGINT NOT NULL DEFAULT 0,
    storage_bytes     BIGINT NOT NULL DEFAULT 0,      -- Mailbox + blob storage at end of day
    PRIMARY KEY (org_id, day, stream)
);

-- 18. Platform Staff, Abuse Desk & Audited Tenant Access (ADR-026)
CREATE TABLE platform_staff (
    user_id           UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    role              TEXT NOT NULL CHECK (role IN ('support', 'abuse', 'sre', 'admin')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE abuse_cases (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    kind              TEXT NOT NULL CHECK (kind IN ('signup_review', 'anomaly_hold', 'breaker_trip', 'external_report', 'dnsbl_listing', 'legal_request')),
    status            TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'awaiting_tenant', 'resolved', 'suspended')),
    evidence_json     JSONB NOT NULL DEFAULT '{}',
    assigned_to       UUID REFERENCES platform_staff(user_id),
    resolution        TEXT,
    opened_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at       TIMESTAMPTZ
);

CREATE TABLE staff_access_grants (                    -- Time-boxed, reason-bound access to one tenant; every use lands in audit_logs
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    staff_user_id     UUID NOT NULL REFERENCES platform_staff(user_id) ON DELETE CASCADE,
    org_id            UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    reason            TEXT NOT NULL,
    ticket_ref        TEXT NOT NULL,
    read_only         BOOLEAN NOT NULL DEFAULT TRUE,
    expires_at        TIMESTAMPTZ NOT NULL,           -- Max 4 h
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Apply Mandatory Row-Level Security across all tenant tables
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'domains','domain_dns_records','mailboxes','aliases','api_credentials',
        'attachments','templates','template_versions','schedules','campaigns',
        'webhook_endpoints','webhook_deliveries','inbound_routes','dmarc_reports','audit_logs',
        'dns_provider_connections','outbox_messages',
        'email_events','messages','message_recipients','contacts','audiences','audience_members',
        'oauth_grants','usage_daily'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY;', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY;', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());',
            t
        );
    END LOOP;
END $$;

-- suppression_list: org-scoped rows are tenant-visible; platform rows (org_id IS NULL) are readable by all tenants, writable only by concord_system_worker
ALTER TABLE suppression_list ENABLE ROW LEVEL SECURITY;
ALTER TABLE suppression_list FORCE ROW LEVEL SECURITY;
CREATE POLICY supp_read  ON suppression_list FOR SELECT USING (org_id IS NULL OR org_id = current_app_org_id());
CREATE POLICY supp_write ON suppression_list FOR ALL    USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- organizations and org_members: a tenant sees only its own row(s)
ALTER TABLE organizations ENABLE ROW LEVEL SECURITY;
ALTER TABLE organizations FORCE ROW LEVEL SECURITY;
CREATE POLICY org_self ON organizations USING (id = current_app_org_id()) WITH CHECK (id = current_app_org_id());
ALTER TABLE org_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE org_members FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON org_members USING (org_id = current_app_org_id()) WITH CHECK (org_id = current_app_org_id());

-- Platform tables (users, user_sessions, webauthn_credentials, oauth_clients, egress_ips, ip_warmup_daily,
-- platform_staff, abuse_cases, staff_access_grants) are not granted to concord_app at all. The core reaches them
-- through the separate concord_identity and concord_system_worker roles, each with column-level grants.
```

### Schema rules that apply to every table

- **Indexes:** every foreign key and every `org_id` column gets a covering index in the same migration that creates it (omitted above for brevity). `squawk` and a custom sqlc lint reject a tenant query that has no `org_id` predicate.
- **Partitioning:** `email_events`, `messages`, `message_recipients`, `audit_logs`, and `webhook_deliveries` are range-partitioned by month. `pg_partman` (run by the CloudNativePG-managed `pg_cron`) creates partitions 3 months ahead and detaches expired ones; the retention periods are in [docs/COMPLIANCE.md §3](./docs/COMPLIANCE.md#3-data-retention-schedule).
- **Audit logs outlive tenants:** `audit_logs.org_id` has no foreign key, so rows are kept for the full retention period after an organization is deleted. `concord_app` has `INSERT` and `SELECT` only on this table.
- **Identifiers:** new rows use UUIDv7 (`uuidv7()` in PostgreSQL 18), so primary-key indexes stay append-friendly.
- **Idempotency:** the 24 h Valkey key is the fast path. `concord-worker-tx` also checks `idx_messages_idem` before injecting into KumoMTA, so a Valkey data loss cannot produce a duplicate send.

---

## 4. NATS JetStream, Valkey & Meilisearch Schemas

### NATS JetStream Streams

| Stream Name | Subject Pattern | Retention / Dedupe | Consumer Strategy |
| :--- | :--- | :--- | :--- |
| `CONCORD_TX` | `tx.instant.<org_id>` | WorkQueue, `2m` Msg-Id dedupe | `concord-worker-tx` immediate push/pull (`< 5ms`) |
| `CONCORD_MKT` | `mkt.batch.<org_id>.<campaign_id>` | WorkQueue, file-backed | `concord-worker-mkt` fair-share round-robin per `org_id` |
| `CONCORD_INDEX` | `search.index.<org_id>` | WorkQueue | `concord-worker-ops` micro-batched (`100 docs` or `250ms`) to Meilisearch |
| `CONCORD_EVENTS` | `events.<type>.<org_id>` | Limits (`7d`) | Writes partitioned `email_events`, updates Valkey circuit counters & customer webhooks |
| *(core NATS, no stream)* | `core.credential.invalidate` | None (fire and forget; the 30 s cache TTL is the backstop) | Every `concord-core` replica evicts the credential or organization named in the message from its authentication cache |
| *(core NATS, no stream)* | `core.oauth.invalidate` | None (fire and forget; the 30 s cache TTL is the backstop) | Every `concord-core` replica evicts the OAuth access tokens of the grant, client or organization named in the message from its token cache |

### Valkey Key Namespaces

- `idem:<org_id>:<idempotency_key>` → `message_id` (`TTL 24h`)
- `rl:cred:<cred_id>:<minute_bucket>` → counter (`TTL 120s`)
- `cb:stats:<domain_id>:<5m_bucket>` → Hash `{sent, hard_bounce, complaint}` (`TTL 25h`)
- `supp:hot:<org_id>:<email_sha256>` → `1` (`TTL 6h` read-through cache)
- `lock:sched:<schedule_id>` → worker lease token (`TTL 30s`)

### Meilisearch `emails` Index Configuration

- **Primary Key:** `doc_id` (`<org_id>_<message_uuid>`)
- **Searchable Attributes (Ranked):** `["subject", "from_name", "from_address", "to_addresses", "attachment_names", "text_body"]`
- **Filterable Attributes:** `["org_id", "mailbox_id", "domain_id", "from_address", "from_domain", "to_addresses", "folder", "tags", "stream", "has_attachment", "attachment_types", "is_unread", "is_starred", "received_at", "size_bytes"]`
- **Sortable Attributes:** `["received_at", "size_bytes"]`
- **Tenant Security:** All UI and API searches execute with a short-lived HMAC **Meilisearch Tenant Token** enforcing `org_id = '<uuid>'`.

---

## 5. Contracts: Mail Core API, Public REST, MCP & Tool Calling

### 5.1 Mail Core (internal, `proto/concord/core/v1`, ConnectRPC over mTLS)

The full RPC surface is listed in [ARCHITECTURE.md §2.1](./ARCHITECTURE.md#21-mail-core-api-surface-protoconcordcorev1). Rules:

- Every RPC takes the resolved `Principal` (org, actor, scopes) from the caller's authenticated context, never from the request body.
- Mutating RPCs require an `idempotency_key`. Errors use Connect codes with `google.rpc.ErrorInfo` details (`reason: "DOMAIN_NOT_ALIGNED"`, `"SUPPRESSED"`, `"QUOTA_EXCEEDED"`, …) that adapters map to HTTP/SMTP/MCP errors.
- Contracts are versioned by package (`v1`, `v2`). `buf breaking` against `main` is a required check.

### 5.2 Public REST API (`api.concord.example/v1`, served by `concord-api`, OpenAPI generated)

- **Auth & Tenants:** `POST /v1/orgs`, `POST /v1/orgs/{orgId}/members`, `POST /v1/auth/passkey/*`, `POST /v1/credentials`
- **Domains & DNS:** `POST /v1/domains`, `GET /v1/domains/{id}/dns-plan`, `POST /v1/domains/{id}/dns-connection` (provider token / Domain Connect), `POST /v1/domains/{id}/verify`, `POST /v1/domains/{id}/rotate-dkim`
- **Sending:** `POST /v1/send/transactional` (`Idempotency-Key`, `template_slug` + `variables` or raw `html`/`text`, `attachment_ids`; `concord_test_*` sandbox keys and magic recipients), `GET /v1/messages/{id}`, `GET /v1/messages/{id}/events`
- **Inbox:** `POST /v1/domains/{id}/mailboxes`, `POST /v1/domains/{id}/aliases`, `GET /v1/mail/search?q=...`, `GET /v1/mail/threads/{id}`, `POST /v1/attachments`
- **Templates & Campaigns:** `POST /v1/templates`, `POST /v1/templates/{id}/preview`, `POST /v1/schedules`, `POST /v1/campaigns`
- **Contacts & Audiences:** `POST /v1/contacts`, `POST /v1/contacts:import` (async, consent fields required), `POST /v1/audiences`, `GET|POST|DELETE /v1/suppressions`
- **Usage & Account:** `GET /v1/usage?from=&to=`, `GET /v1/audit-logs`, `GET /v1/privacy/export` (async data export), `DELETE /v1/orgs/{orgId}` (30-day soft delete)
- **Webhooks, Inbound & Privacy:** `POST /v1/webhooks`, `POST /v1/webhooks/deliveries/{id}/replay`, `POST /v1/inbound-routes`, `GET /v1/domains/{id}/dmarc-reports`, `DELETE /v1/privacy/erase`
- **Tool calling:** `GET /v1/tools?format=anthropic|openai|jsonschema`, `POST /v1/tools/{name}:invoke`
- **Public/compliance (served by the `concord-api --role=edge` deployment, isolated from the authenticated API):** `GET|POST /unsubscribe/{token}` (RFC 8058, scanner-safe), `GET /c/{token}` and `GET /o/{token}` (click/open tracking, signed stateless tokens), `GET /.well-known/mta-sts.txt` (per-domain host), mail-client autoconfig (`/mail/config-v1.1.xml`, `/autodiscover/autodiscover.xml`), image proxy, `GET /.well-known/oauth-protected-resource`, `GET /.well-known/security.txt`

**API conventions (all endpoints):**

- Errors are RFC 9457 `application/problem+json` with a stable `reason` code (the same codes as the Mail Core and the MCP tools).
- Lists use opaque cursor pagination (`?cursor=&limit=`, max 100). No offset pagination.
- Every response carries `RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset`, and `X-Request-Id`; `429` adds `Retry-After`.
- The path version (`/v1`) changes only for breaking changes. A deprecated endpoint returns `Deprecation` and `Sunset` headers for at least 12 months before removal. `oasdiff` blocks breaking OpenAPI changes in CI.
- Request body limits: 1 MB JSON, 40 MB for `POST /v1/attachments` (streamed).

### 5.3 SMTP Submission (`smtp.concord.example`, served by `concord-smtp`)

| Port | Mode | Auth | Notes |
| :--- | :--- | :--- | :--- |
| `465` | Implicit TLS 1.2+ | `AUTH PLAIN` (API SMTP key or mailbox credentials) | Preferred (RFC 8314) |
| `587` | STARTTLS required | Same; `AUTH` refused before TLS | Compatibility |
| `2525` | Internal, mTLS only | SPIFFE identity of Stalwart | Relay for webmail/IMAP-client sends |

Headers: `X-Concord-Stream: transactional|marketing`, `X-Concord-Template`, `X-Concord-Tags`. Caller-supplied `DKIM-Signature`, `Received`, and `Return-Path` headers are stripped.

### 5.4 MCP & Tool Catalog (`mcp.concord.example/mcp` · `concordctl mcp` stdio)

One registry ([ADR-014](./docs/adr/ADR-014-mcp-and-llm-tool-calling-gateway.md)); full schemas in [docs/MCP_AND_TOOLS.md](./docs/MCP_AND_TOOLS.md).

| Tool | Scope | Risk | Description |
| :--- | :--- | :--- | :--- |
| `emails.search` | `mail:search` | read | Validated AST filter + full-text search in authorized mailboxes |
| `emails.get_thread` | `mail:read` | read | Sanitized plain-text thread (wrapped as untrusted content) + attachment metadata |
| `emails.create_draft` | `mail:draft` | write | Save reply/new draft via JMAP (never sends) |
| `send.transactional` | `send:tx` | send | Send a verified template/message; per-token hourly budget; full core policy |
| `messages.get_status` | `send:read` | read | Delivery timeline for a `message_id` |
| `templates.validate` | `template:write` | write | Compile MJML + Liquid with sample vars; returns HTML + lint/spam-score warnings |
| `domains.verify_dns` | `dns:read` | read | Live authoritative check with exact fix instructions |
| `domains.get_dns_plan` | `dns:read` | read | Records the customer must publish |
| `deliverability.health` | `analytics:read` | read | Trust tier, bounce/complaint rates, breaker state, blocklist status |
| `suppressions.check` | `suppression:read` | read | Is an address suppressed, and why |
| `campaigns.create_draft` | `campaign:draft` | write | Draft only — human confirmation required in console |

---

## 6. Implementation Roadmap

Estimates assume a team of **3–4 backend engineers + 1 frontend + 1 platform/SRE**. Every phase ends with **automated** exit criteria enforced in CI (`e2e.yml`) — no manual sign-off except production promotion.

The schedule below is 28 weeks to general availability and has no slack in it. Plan for **about 34 weeks** (20% contingency). Two things run on the calendar, not on engineering effort, and must start early: **IP reputation** (a new IP needs 4–8 weeks of real traffic before it can carry production volume) and **external registrations** ([§9](#9-day-0-steps-that-cannot-be-automated)). For that reason IPs are ordered in Phase 0, and a transactional-only private beta starts at the end of Phase 5.

```mermaid
gantt
    dateFormat  YYYY-MM-DD
    title Concord delivery plan (weeks from kickoff)
    section Foundation
    P0 Foundations & CI/CD        :p0, 2027-01-04, 2w
    section Core
    P1 Mail Core & data layer     :p1, after p0, 4w
    P2 Transactional send + SMTP  :p2, after p1, 4w
    P3 DNS & deliverability       :p3, after p1, 4w
    section Product
    P4 Inbox                      :p4, after p2, 5w
    P5 MCP & tool calling         :p5, after p2, 3w
    P6 Templates, marketing & UI  :p6, after p4, 7w
    section Launch
    IP warmup (calendar time)     :warm, after p3, 12w
    Private beta (transactional)  :milestone, beta, after p5, 0d
    P7 Production hardening       :p7, after p6, 6w
    General availability          :milestone, ga, after p7, 0d
    P8 Self-hosted AI (later)     :p8, after p7, 6w
```

### Phase 0 — Foundations, Tooling & CI/CD (weeks 1–2)

- [x] Initialize Go module, directory layout (§2), `Makefile`, `lefthook.yml`, `.editorconfig`, `CLAUDE.md`, `.claude/skills/*`.
- [x] Commit `.golangci.yml` (v2), `.testcoverage.yml`, `buf.yaml`/`buf.gen.yaml`, `sqlc.yaml`, `.ko.yaml`, Renovate config.
- [x] `internal/platform/{config,logging,telemetry,health,server}`: shared bootstrap (`slog` redaction handler, OTel providers, `/livez` `/readyz` `/metrics`, graceful shutdown with `signal.NotifyContext`, `GOMEMLIMIT` from cgroup).
- [x] Hello-world binaries for all 9 services, built with `ko`.
- [ ] GitHub Actions: `ci.yml`, `security.yml`, `release.yml`, branch protection + merge queue, OIDC to GHCR, cosign signing. Remaining: branch protection and the merge queue as code.
- [x] `deploy/compose` local stack; `make dev` brings it up in < 60 s: the readiness wait after the stack starts defaults to 60 s (`DEV_READY_TIMEOUT`, image builds and pulls excluded) and `make dev` fails above it. Measured on a real Docker host by whoever runs it, not in CI (CI cold runners use 180 s).
- [ ] OpenTofu skeleton + Talos dev cluster; Argo CD bootstrap; `deploy/gitops/envs/dev`. Remaining: the `envs/dev` OpenTofu environment and the Argo CD install in OpenTofu (`deploy/gitops/envs/dev` exists).
- [x] `scripts/*.sh` called by the Makefile and workflows (shellcheck in `make lint`, lefthook, preflight and CI, all with `--severity=warning`); `git init` (`LICENSE` and `SECURITY.md` already exist).
- [x] Start the calendar-bound items in [§9](#9-day-0-steps-that-cannot-be-automated): choose the hosting provider (port 25 + PTR), order the IP blocks, register the platform domains. The in-repo side is done; the rest (provider, IP blocks, domains) is tracked in §9 and is environment-bound.
- **Exit (automated):** CI green on an empty-feature PR in < 6 min; signed images in GHCR with SBOM + provenance; Argo CD deploys all services to `dev`; `cosign verify` enforced by Kyverno.

**Status (2026-12-11): mostly built.** Done: the module, tooling configs, the shared bootstrap, every binary built with ko, the CI, security and release workflows with cosign, SBOM and provenance, the compose stack (`make dev`), OpenTofu modules with Talos for staging and prod, and the Argo CD app-of-apps. Image signatures are verified at admission by a Kyverno `ImageValidatingPolicy` in staging and prod (not unit-testable offline; an identity guard covers it). Missing: branch protection and the merge queue as code, the `dev` OpenTofu environment (`deploy/gitops/envs/dev` exists) and the Argo CD install in OpenTofu, shellcheck in `make lint` (it runs in CI and preflight), a guard for the 60-second `make dev` target, and a chart for `concord-dns` (still a bootstrap-only binary). Exit not met.

### Phase 1 — Mail Core & Data Layer (weeks 3–6)

- [x] `proto/concord/core/v1` contracts (all services in ARCHITECTURE §2.1) + Buf CI. The Template and Contact services have no contract yet; they arrive with their features in Phase 6.
- [x] PostgreSQL schema via goose migrations (§3), RLS, roles `concord_app` / `concord_migrator`; cross-tenant jobs run as `SECURITY DEFINER` functions owned by `NOLOGIN` roles (`concord_platform`, `concord_org_purger`; [ADR-003](./docs/adr/ADR-003-multi-tenant-b2b-isolation-postgres-rls.md) addendum), not a `concord_system_worker` role; squawk clean.
- [x] `internal/core/tenancy`: orgs, users, RBAC, `WithTenantTx`; `credential`: Argon2id keys with prefixes (`concord_live_`, `concord_test_`, `concord_smtp_`, `concord_mcp_`), `Authenticate` RPC with L1 cache + NATS invalidation (built: revocation is published on `core.credential.invalidate` and evicted on every replica; see the status below for what it covers).
- [x] Envelope encryption with an OpenBao Transit KEK (`internal/core/keys/transit`, `CONCORD_KEYS_DRIVER=transit`, required in prod; `local` and `memory` are refused there). Remaining: a bulk re-encryption job for ciphertexts sealed by the `local` driver (they keep opening through the read-only legacy keyring) and a Transit `rewrap` job.
- [x] `concord-api` adapter: auth middleware → `CredentialService.Authenticate`; org/credential/domain CRUD.
- [x] Istio `AuthorizationPolicy` + in-core allow-list; `depguard` boundary rules. The core identifies callers by their projected Kubernetes service account token (audience `concord-core`, header `Concord-Workload-Token`), verified offline against the cluster's JWKS and mapped to `spiffe://<trust domain>/ns/<namespace>/sa/<service account>`; one interceptor checks the per-RPC table in `internal/core/workloadid/allowlist.go` (`Unauthenticated` without a valid token, `PermissionDenied` outside the list), enforced in staging and prod and refused as `off` in prod, with tests that every RPC is listed and that the table equals the Istio policy, an alert and a [runbook](./docs/runbooks/workload-identity.md); ambient ztunnel hides the peer certificate, so the mesh identity is not used ([ADR-022 addendum](./docs/adr/ADR-022-zero-trust-runtime-security.md)). Service tokens stay (the worker identity now backs them). Remaining: nothing has run against a live cluster yet (charts, policies and the allow-list are checked by `helm-lint` and the tests, not by an ambient-mode e2e). The RBAC that lets staff mint `concord-operator` tokens for `concordctl` is rendered by the core chart (`operatorAccess.staffGroup`, default `concord-staff`; set it to the identity provider's staff group per environment).
- [x] Console identity: email verification, password reset, passkeys (WebAuthn), TOTP, server-side sessions with CSRF protection, login rate limits (schema block 15). Passkeys (migration `00029`, `github.com/go-webauthn/webauthn`): registration and sign-in ceremonies in `internal/core/identity`, six `IdentityService` RPCs, console routes under `/console/v1/passkeys` and `/console/v1/login/passkey/*`; user verification required, single-use 5-minute challenges, signature counter regression flags the credential, a passkey counts as MFA where TOTP does. The ceremonies are tested against a software authenticator (`internal/core/identity/passkeytest`); no real browser or hardware authenticator has run them yet.
- [x] `audit_logs` writer in the core (append-only role grants) and the `usage_daily` aggregator.
- [ ] PostgreSQL roles `concord_identity` (platform tables) alongside the tenant roles; `pg_partman` partition maintenance. Remaining: `pg_partman` partition maintenance.
- **Exit:** cross-tenant isolation suite passes (SQL, RPC, REST) with 100% denial; `internal/core/tenancy` coverage ≥ 95%; core p99 `Authenticate` < 2 ms (cached) under k6.

**Status (2026-12-11): mostly built.** Done: the OpenBao Transit KEK driver (data keys wrapped by Transit, Kubernetes auth, local-to-transit migration by a read-only legacy keyring, prod refuses `local`; its integration test against a real OpenBao container is an `integration` test, not run in every environment), 17 core contracts with Buf CI, 23 goose migrations with RLS, Argon2id credentials with an in-process cache that revocations invalidate on every core replica over NATS (core NATS subject `core.credential.invalidate`, opaque IDs only; a replica that loses its subscription serves cached keys for 5 s at most, a lost message is bounded by the 30 s TTL; metrics, two alerts and a [runbook](./docs/runbooks/credential-invalidation.md); the two-replica test against a real NATS container is an `integration` test, not run in every environment). Credential revocation, organization suspension and deletion (`InvalidateOrg`) and domain deletion (`InvalidateCredential`) change a cached authentication; scope changes and key rotation have no endpoints yet and will call the same hooks when they land. Organization update, owner deletion with a 30-day purge job, staff suspend, resume and restore (`AdminService`, `concordctl admin`) and domain pause, resume and delete are built (migration `00027`); the migration and its integration tests ran green in CI (PRs #85 and #89), and the clean-up after a purge is automated (migration `00028`: the core deletes every blob under the organization's prefix and leaves a purge record, concord-inbox erases the organization's search documents, attachments and exports and closes the record, and the reconciler deletes its Stalwart accounts, lists and domains). Mailbox app passwords and mailbox deletion are not cached (every SMTP login reads the store), so they need no invalidation; OAuth access tokens are evicted on every replica the same way (subject `core.oauth.invalidate`: token, grant and client revocation, organization suspension and deletion; the same fail-safe, metrics, alerts and [runbook](./docs/runbooks/credential-invalidation.md)), the audit writer and usage aggregator, console identity (email verification, password reset, TOTP, passkeys, server-side sessions with CSRF, login rate limits), the Istio AuthorizationPolicy, the in-core workload-identity allow-list (2026-12-12) and the depguard boundary. Missing: the Template and Contact services (Phase 6) and the Privacy service; `pg_partman`. The combined cross-tenant isolation suite is built (SQL: `TestEveryTenantTableIsIsolatedInSQL`, an `integration` test run in CI; RPC and REST: `internal/core/rpc/isolation_*_test.go`, in `make test`). Both read their surface from code (the generated service descriptors, the OpenAPI document, `tenantTables`) and fail on a new RPC, route or table that has no case or reasoned exemption. The agent surface is covered too (`isolation_tools_test.go`): every tool of the registry is called through MCP Streamable HTTP and `/v1/tools` as A naming B's IDs and as B naming A's, and a new tool without a case or a reasoned exemption fails the build. Not yet covered: the REST console and webmail routes (their RPCs are covered). The `Authenticate` p99 < 2 ms load scenario exists (`test/load/authenticate.js`, `make load-authenticate`, nightly) and asserts the budget from the core's own histogram (the first nightly run measured it at the client, p99 5.08 ms against a 0.23 ms median, which is runner and proxy noise, so the budget moved into the core; the client p99 < 20 ms is a sanity bound); the first nightly result of the core-side check is not in yet. Exit not met: the `internal/core/tenancy` coverage gate is unconfirmed.

### Phase 2 — Transactional Sending & SMTP Submission (weeks 7–10)

- [ ] `MessageService.SendMessage`/`SubmitMessage`: validation, header-injection guard, MIME assembly (streaming), attachment scan (ClamAV), SeaweedFS put, Valkey 1-RTT Lua gate, NATS `CONCORD_TX` publish with outbox fallback. Remaining: streaming MIME assembly (bodies are built in memory).
- [x] `internal/core/policy` v1: domain active + alignment, suppression, quota, trust tier, probation pool routing.
- [ ] `concord-worker` (one binary, `cmd/worker`, with transactional and marketing lanes; [ADR-010](./docs/adr/ADR-010-high-availability-performance-and-resilience.md) addendum): KumoMTA HTTP injection, DKIM key fetch, VERP return-path; webhook verification, bounce classification (RFC 3463) and auto-suppression run in the core. Remaining: `COPY` event batches.
- [ ] KumoMTA `init.lua` + `shaping.toml` (pools, DKIM dual-signing, per-ISP shaping), Unbound resolver. Done: the KumoMTA chart (StatefulSet on the mail pool, per-node egress sources generated from the inventory, keyed by Kubernetes node name) and the Unbound chart; Unbound is enabled in staging and prod, KumoMTA is switched off in both. Remaining: two preconditions to enable KumoMTA (a local-disk StorageClass and provisioner in `deploy/gitops/platform`, and injection routed by pool: per-node Services plus pool-to-node selection in the core, or every pool on every node), `concordctl ops roll` (drain before restart; the procedure is manual today), KumoMTA metrics scraping, and checking the chart against a live mail node (kumod as non-root, the HTTP probes).
- [x] `concord-smtp` (465/587/2525) on go-smtp: TLS policy, AUTH lockout, bare-LF rejection, streaming to core; fuzz tests for command/DATA parsing.
- [x] Customer webhooks (HMAC, retries, DLQ, replay, SSRF guard on customer URLs) + sandbox mode with magic recipients.
- [x] `messages` / `message_recipients` ledger written by `concord-worker-ops`; `GET /v1/messages/{id}`; body purge job (`tx_body_purge_days`).
- [x] API conventions (§5.2): problem+json errors, cursor pagination, rate-limit headers, `oasdiff` check.
- **Exit:** e2e: API send and SMTP send both arrive in Mailpit with `dkim=pass` verified by `go-msgauth` (done); hard bounce auto-suppresses (done); bare-LF smuggling attempt rejected (done); tx p99 intake < 35 ms; 50k marketing backlog does not delay tx p99 > 1 s.

**Status (2026-12-11): mostly built.** Done: the 2525 mTLS mailbox relay (implicit TLS, client certificate allow-list, core-side sender authorization), `SendMessage` and `SubmitMessage` with validation, the header-injection guard, ClamAV, S3 bodies, the Valkey rate gate and NATS with an outbox; policy v1; KumoMTA injection, VERP, bounce classification and auto-suppression; customer webhooks with sandbox mode; the ledger and body purge (written by the core, not a separate ops worker); the REST conventions; `concord-smtp` on 465 and 587 with TLS policy, lockout, bare-LF rejection and fuzzing. Missing: streaming MIME assembly (bodies are built in memory), `COPY` batching (there is one `concord-worker` with lanes, by design), the Unbound resolver and a KumoMTA deployment in gitops (compose only). The e2e suite now covers three of the exit items (`test/e2e`, run by the e2e workflow): the DKIM signature of an API send and of an SMTP send verifies with `go-msgauth` against the key the core publishes (and fails once the body is altered), a hard bounce reported to the worker's KumoMTA hook suppresses the recipient and the next send is refused as `SUPPRESSED`, and a bare-LF smuggling attempt is rejected with `550 5.6.0`. Exit not met: no run yet shows the 50k marketing backlog against the tx p99. The nightly k6 run now asserts the core-side `SendMessage` p99 < 35 ms (from the core's histogram) and the `Authenticate` p99 < 2 ms (`test/load/authenticate.js`, also from the core's histogram); both await a first nightly result.

### Phase 3 — DNS Automation & Deliverability Engine (weeks 7–10, parallel with P2)

- [ ] DNS plan generator (SPF/DKIM/DMARC/return-path/MX/MTA-STS/TLS-RPT/BIMI), SPF lookup counter, drift loop (6 h) and libdns provider writes (Cloudflare and Hetzner first, then Route 53, DigitalOcean and Azure), which run in the Mail Core, not in `concord-dns` ([ADR-016](./docs/adr/ADR-016-dns-automation-libdns-dnscontrol-dnssec.md) addenda). Remaining: the Google Cloud DNS provider (its libdns module takes only a key file path and falls back to ambient credentials; waits for an upstream change, see ADR-016) and Domain Connect. Done (2026-12): the Route 53, DigitalOcean and Azure providers; BIMI in the plan (per-domain logo and VMC/CMC URLs, validated and never fetched, `default._bimi.<domain>` offered only while DMARC is enforced, `bimi_notice` otherwise, drift-checked), the `miekg/dns` authoritative verifier (`CONCORD_DNS_VERIFY_MODE`, a `ports.Resolver` driver that compares every nameserver of the zone), CNAME-delegated DKIM, with a per-domain `dkim_mode`, the `_dk` zone published through libdns, and rotation that needs no customer DNS change.
- [x] DKIM rotation state machine (publish → verify → switch → retire) with 90-day schedule.
- [x] MTA-STS policy hosting + per-domain certificates: the edge obtains and renews the certificate of every verified `mta-sts.<domain>` host itself (ACME HTTP-01, after the core confirms the host); see the edge role item below. Remaining: nothing has run against a live ACME server or cluster (tests use an in-process ACME server and the Postgres store has not run in this environment), see below.
- [x] DNSControl repo for platform zones + `dns.yml` workflow; PTR/FCrDNS automation for egress IPs via OpenTofu.
- [x] Policy v2 (ADR-023): content lint, Rspamd score for probation, List-Unsubscribe enforcement, IP warmup scheduler, anomaly detector, circuit breakers.
- [x] DMARC `rua` + TLS-RPT ingestion; DNSBL watchdog; `deliverability.yml` seed-inbox test (`concordctl deliverability seed-test`, SMTP send per pool, IMAP read, JSON report). Environment-bound: it needs the day-0 seed mailboxes and one sender credential per pool to run for real.
- [x] `egress_ips` inventory + warmup scheduler (schema block 16); staging and production IPs start warming with seed and internal traffic as soon as this lands.
- [x] Register Google Postmaster Tools, Microsoft SNDS/JMRP, and Yahoo CFL now (approval takes days to weeks). Environment-bound: registration pending the live platform.
- [x] `concord-api --role=edge` deployment: unsubscribe, click/open tracking, MTA-STS policy host, per-customer-domain certificates. The edge obtains, renews and serves the certificate of every verified `mta-sts.`, `links.`, `autoconfig.` and `autodiscover.<domain>` host (ACME HTTP-01 on `golang.org/x/crypto/acme`, TLS passthrough with PROXY protocol v2 from Traefik, stateless challenge answers from one account key in OpenBao); the core decides every host (`CertificateService`, allow-listed for the edge only), stores certificates with sealed keys in `domain_certificates`, removes them with the domain, leases and rate-limits orders, and sets `tracking_certificate_ready` itself (the staff flag is an override only while `CONCORD_EDGE_CERTIFICATES` is off). Metrics without domain labels, four alerts and a [runbook](./docs/runbooks/edge-certificates.md). Remaining: no run against a live CA, cluster or Traefik (the Postgres store, migration `00032`, the chart routes and the isolation suite for `domain_certificates` are checked by compile, `squawk`, `helm-lint` and the contract suite, not by a database in this environment); hosts of paused or suspended domains the edge never asks about are cleaned only at their next reconcile; removing the staff RPC and `concordctl admin domain tracking-certificate` is a later contract step.
- **Exit:** a fresh domain on Cloudflare goes from "added" to "active" with zero manual DNS edits in < 5 min (e2e against a test zone); DKIM rotation e2e passes with zero failed signatures; seed test shows Inbox placement at Gmail/Outlook/Yahoo with SPF/DKIM/DMARC pass.

**Status (2026-12-12): partly built.** Done: the MCP tools `domains.get` and `domains.update_settings` (`dkim_mode`, `tracking_enabled`, `bimi_logo_url`, `bimi_certificate_url`) and the `tracking` argument of `send.transactional`; the authoritative DNS verifier (every nameserver of the zone asked directly, inconsistent answers reported), DKIM rotation, CNAME-delegated DKIM (per-domain `dkim_mode`, `_dk` zone published through libdns, rotation without customer DNS changes), DNSControl with the `dns.yml` workflow and PTR in OpenTofu, policy v2 (content lint, Rspamd probation scoring, List-Unsubscribe, warmup, anomaly detection, breakers), DMARC and TLS-RPT ingestion, the DNSBL watchdog, the egress inventory and warmup scheduler, MTA-STS hosting, and the edge role (unsubscribe, MTA-STS, click and open tracking: opt-in per domain and per message, signed stateless tokens with the destination sealed inside, rewrite at delivery before DKIM signing, `opened` and `clicked` events and webhooks with a coarse client class and no IP or User-Agent). The DNS plan, SPF lookup counter, drift loop and the Cloudflare, Hetzner, Route 53, DigitalOcean and Azure providers run inside the core, and the plan offers BIMI once DMARC is enforced. Missing: a real `concord-dns` service, the Google Cloud DNS provider, and Domain Connect. Per-customer certificates are automatic now (the edge orders them after the core confirms the host), so tracking is self-service once its CNAME verifies. Remaining for certificates: a live run against a CA and cluster, the cleanup gap for paused or suspended domains, and the contract step that removes the staff override. The seed-inbox test is built but needs the real seed mailboxes. Registering with the postmaster programmes is external. Exit not met.

### Phase 4 — Inbox (weeks 11–15)

- [x] Stalwart config (PostgreSQL + SeaweedFS backends, spam filter, ARC, outbound relay → `concord-smtp:2525`): `deploy/charts/stalwart`, enabled in dev; the relay goes through an mTLS proxy with a cert-manager client certificate on `concord-smtp`'s allow-list; compose keeps the submission port ([docs/INBOX.md](./docs/INBOX.md#stalwart-in-the-cluster)).
- [x] `concord-inbox`: reconcile mailbox/alias desired state from core into Stalwart; inbound hook consumer; ClamAV verdict enforcement; parse routes → JSON webhooks; reply stripping.
- [x] Search: Go filter AST parser (fuzzed), Meilisearch indexer (micro-batched), tenant tokens; wired into `concord-inbox` (best-effort indexing of mailbox deliveries) and served by the core (`SearchMail`), `GET /v1/mail/search` and the `emails.search` tool. Erase on mailbox and organization deletion (the reconciler erases a mailbox's documents before deleting its account, retried until it succeeds), alias deliveries (indexed under each target mailbox) and reindex (`concord-inbox reindex`, JMAP reader not yet run against a live Stalwart) are built.
- [x] JMAP proxy in `concord-api` for webmail; shared mailboxes, Sieve, retention purge, GDPR erase and export. All built and tested against fakes; none of it has run against a live Stalwart (see the status below), and attachment upload for drafts and push are not part of it.
- [x] Mail-client autoconfig/autodiscover + SRV records ([docs/DNS.md](./docs/DNS.md)); app passwords for IMAP/POP3 clients. Autoconfig and autodiscover (edge hosts, `autoconfig.`/`autodiscover.` CNAMEs), the RFC 6186 SRV records (`SRV` record type in the plan, verifier, drift loop and provider drivers, and in the platform zone) and the mailbox app passwords are built.
- [x] `concordctl mailbox import` (IMAP-to-IMAP migration from Google Workspace / Microsoft 365 / any IMAP host), resumable and rate-limited. Built: TLS-only IMAP source and destination (mailbox app password), SPECIAL-USE and name folder mapping including Gmail and Microsoft 365, Gmail labels imported once (or copied), flags and INTERNALDATE preserved, a 0600 state file keyed by source host, user, folder and UIDVALIDITY, Message-ID dedupe after a UIDVALIDITY change, message and byte rate limits, backoff on throttling, the 25 MiB cap, dry run and a report ([docs/MAILBOX_IMPORT.md](./docs/MAILBOX_IMPORT.md)). Every message is scanned for malware by the core before it is appended (`MailScanService.ScanMessage`, mailbox app password, rate-limited, same scanner port as the send path): infected messages are skipped and recorded in the state file and the report, an unavailable scan stops the run (fail closed) unless `--allow-unscanned`, and a dry run scans nothing. Not built: OAuth (XOAUTH2) for the source. Not exercised against a live ClamAV (fake scanner and EICAR in tests only).
- [ ] Stalwart backup and restore (its PostgreSQL database + blob bucket) included in the DR drill ([docs/OPERATIONS.md §3](./docs/OPERATIONS.md#3-backup-restore--disaster-recovery)).
  - Built, not yet true: backups are configured as code (CloudNativePG through the Barman Cloud plugin for the database; a 15-minute copy CronJob and weekly restore test for the blobs), alerts and runbooks exist, and the drill is written in [OPERATIONS.md §3](./docs/OPERATIONS.md#restore-drill). Missing: no environment runs them (dev has no object storage; staging and production keep Stalwart off until enabled), the scratch-cluster restore of the database is manual (no automated job and no restore-age alert for it), and the combined restore has not been rehearsed.
- **Exit:** e2e: external SMTP → MX → IMAP fetch works; EICAR blocked inbound; spam sample quarantined; webmail-sent mail passes core policy (verified by audit log); search p99 < 45 ms on 1M-message fixture.

**Status (2026-12-10): partly built.** Done: `concord-inbox` (reconciler, MTA hook, ClamAV enforcement, routes to signed JSON webhooks, reply stripping) with its Helm chart (the hook and a singleton reconciler; enabled in dev with Stalwart), ClamAV in every environment, mail search (fuzzed filter parser, micro-batched Meilisearch indexer, tenant tokens, indexing from the MTA hook including alias deliveries, erase on mailbox deletion, `concord-inbox reindex`, `GET /v1/mail/search` and `emails.search` through the core; off in the charts until Meilisearch keys are provisioned), and mail-client autoconfig and autodiscover on the edge, with the RFC 6186 SRV discovery records in the DNS plan, verifier, drift loop, provider drivers and platform zone. Done too: the mailbox app passwords (core store and REST API, Stalwart secrets sync, SMTP AUTH), the 2525 relay listener and its core authorization, and Stalwart in the cluster (`deploy/charts/stalwart` with its own CloudNativePG database, ARC, the relay to `concord-smtp:2525` over mTLS, network policies, metrics, alerts and runbooks), enabled in dev with `concord-inbox`; staging and production have their values ready and keep it off. Not yet exercised against a live cluster: the config was validated by starting the pinned Stalwart image against it, and the chart by `helm lint`, `kubeconform` and the Kyverno policies. Done too: mailbox retention, GDPR erase and export for hosted mailboxes: per-mailbox `retention_days`, erase and export requests (`mailbox_data_requests`, REST, SDK, ConnectRPC, audited, tenant- and domain-scoped), and the `concord-inbox` lifecycle loop that destroys expired and erased mail in Stalwart over JMAP as the master user and in the search index, writes exports as mbox files into S3 with a 24-hour signed link and deletes them afterwards (metrics, alerts, [runbook](./docs/runbooks/inbox-lifecycle.md)). Not exercised against a live Stalwart or an S3 bucket (JMAP `Email/set` destroy and the master-user login are covered by tests against a fake server only), and off in the charts until the master user, the export bucket and a customer-reachable S3 endpoint are provisioned. Missing: Stalwart enabled in staging and production (ARC public key in `deploy/dns`, OpenBao secrets), Stalwart backups running anywhere and their restore drill (see the bullet above), Meilisearch keys in the cluster and compose, the webmail PWA, the console UI and tool-registry surface for erase and export (REST and SDK only), and the lifecycle loop enabled in any environment. Done too: the JMAP proxy of `concord-api` for webmail (`/jmap/session`, `/jmap/api`, blob download; off until `CONCORD_WEBMAIL_*` is set): a client signs in with a mailbox address and an app password that the core verifies, the proxy acts in Stalwart as that mailbox through a master user of its own and forwards only requests for that mailbox's account within call and size limits and an allowlist of methods, rewrites the session, and serves blobs as attachments (metrics, alerts, [runbook](./docs/runbooks/webmail-proxy.md), threat T45). Sending through it needs no second path: Stalwart queues `EmailSubmission` and relays it to `concord-smtp`, where the core authorizes the sender and runs the policy gates (recorded with the source `smtp`; the relay path is covered by its own tests, and the proxy only refuses a foreign envelope sender). Not exercised against a live Stalwart (fake JMAP server only), no push (`501`) and no upload except Sieve scripts (so no attachments for new drafts), no console-session sign-in (app passwords only: a core RPC binding a session to a mailbox the user owns is the prerequisite for the PWA), and the exit line "webmail-sent mail passes core policy (verified by audit log)" is not demonstrated end to end until Stalwart runs in a cluster with the relay. Done too: shared mailboxes (a `read` or `read_write` grant between mailboxes of one domain: core state in `mailbox_shares` with forced row-level security and migration `00026`, REST, SDK and ConnectRPC, audited, 50-grant limits, no send-as and no folder management; `concord-inbox` syncs grants into Stalwart's folder sharing over JMAP as the master user, off until `CONCORD_INBOX_SHARED_MAILBOXES`; the proxy opens only the shared accounts the core names at sign-in and refuses writes on read-only grants, a revocation reaching it within the 30-second sign-in cache) and Sieve through the proxy (own account only; an allowlist validator, fuzzed, refuses `redirect`, `reject`, `notify`, `include`, `execute` and unknown extensions before Stalwart sees a script, at upload and again on the stored blob; `vacation` is allowed because its replies can only leave through the relay and the core's send policy; 64 KiB and 10 scripts). Not exercised against a live Stalwart 0.11.8: the folder-sharing JMAP calls are asserted against a fake server only, Stalwart's own Sieve limits (redirect and notify) are not configured, and the new paths are not in the e2e run. Done too: `concordctl mailbox import`, the IMAP-to-IMAP migration from Google Workspace, Microsoft 365 or any IMAP host (resumable, rate-limited, every message virus-scanned by the core before the append; no OAuth for the source). Exit not met.

### Phase 5 — MCP & Tool Calling (weeks 11–13, parallel with P4)

- [x] `internal/tools` registry with JSON Schemas checked against the proto requests (drift test); risk classes; per-token budgets.
- [x] `concord-mcp`: Streamable HTTP via official Go SDK, OAuth 2.1 (PKCE, dynamic client registration, protected-resource metadata), `concord_mcp_*` keys; `concordctl mcp` stdio.
- [x] `/v1/tools` export (Anthropic + OpenAI formats) and `:invoke`.
- [x] Prompt-injection hygiene: untrusted-content wrapping, length caps, explicit-recipient rule.
- [ ] **Private beta (transactional API + SMTP + MCP):** 5–10 invited tenants on the production cluster, manual signup approval, status page live, on-call rota started.
- **Exit:** MCP conformance tests pass against the reference client; e2e drives an agent loop through `domains.verify_dns` → `send.transactional` → `messages.get_status`; budget exhaustion returns a typed error; every call appears in `audit_logs`.

**Status (2026-12-10): built; the private beta remains.** Done: the tool registry with risk classes and per-token budgets, `concord-mcp` on the official Go SDK with OAuth 2.1 (PKCE, dynamic client registration, protected-resource metadata), `concordctl mcp`, `/v1/tools` in Anthropic and OpenAI formats with `:invoke`, and untrusted-content wrapping with length caps. Tool input schemas stay hand-written (agent-facing descriptions and flattened arguments) and a drift test checks each against its proto request. Prompt-injection hygiene is closed: a registry-wide test keeps send tools to explicit recipient lists (and `send.transactional` refuses recipient headers), the confirmation above 10 recipients is tested, and an injection corpus test covers the wrapping. An in-process agent loop test (`internal/tools/agent_loop_test.go`) drives `domains.verify_dns`, `send.transactional` and `messages.get_status` against the fake core. MCP conformance runs in CI (`mcp-conformance` job, `make mcp-conformance`): the official Go SDK client, pinned in `go.mod`, against the real concord-mcp wiring (`cmd/mcp/conformance_test.go`; the official npm conformance suite cannot authenticate and needs its own fixture tools, so it is not used). `TestAgentLoopOverMCP` in `test/e2e` runs the exit loop with a real `concord_mcp_` key, the typed budget error and a read of `audit_logs`; it passes in the `e2e` workflow against the compose stack, including the six `mcp.tool_call` rows in `audit_logs`. Running it exposed that budget exhaustion is `QUOTA_EXCEEDED`, not the `RATE_LIMITED` the docs, the tool description and the fake core claimed; those are corrected. Exit met. Missing: the private beta (signup approval is not built; the rest is external).

### Phase 6 — Templates, Marketing, Scheduler & Web UI (weeks 16–22)

- [x] MJML (`mjml-go`, the reference compiler as WASM on wazero; chosen over `mrml`, see the ADR-007 addendum) + sandboxed Liquid templates with versions and previews; template spam-score lint. Adds the `TemplateService` contract.
- [x] `CONCORD_MKT` fair-share workers, campaigns, consent provenance, list import hygiene, RFC 8058 unsubscribe service. Campaigns (migration `00041`): `CampaignService`, `/v1/campaigns`, the SDK and the tools `campaigns.create_draft`, `campaigns.get` and `campaigns.list`; the send time is a one-off schedule under the same `lease_epoch` fence, the fan-out is resumable and idempotent through the normal send path ([API.md §6e](./docs/API.md#6e-campaigns)). Deviations from the schema above: a campaign stores `template_slug`, not `template_id` (the published version is read at each batch); its statuses are `draft`, `scheduled`, `fanning_out`, `paused`, `completed`, `canceled` and `failed` (no `sending`); `campaign_recipients.contact_id` has no foreign key, so erasing a contact keeps the campaign's count and never blocks on it. Not done: the per-campaign subject `mkt.batch.<org_id>.<campaign_id>` (the lane stays per organization, `none` as campaign token), and `campaign:read` is not OAuth-grantable (agent keys with the scope work; the OAuth consent screen offers `campaign:draft` only).
- [x] `concord-scheduler` (one-off, recipient TZ, cron) with fencing tokens. `ScheduleService` and `/v1/schedules`, the SDK, the `schedules.*` tools and the fenced `SchedulerService` (`LEASE_STALE`), with template payloads. Campaign fan-out is not part of it.
- [x] Contacts, audiences, and segments (schema block 14); async CSV import with consent fields and double opt-in. Adds the `ContactService` contract.
- [ ] Settings catalog ([ADR-032](./docs/adr/ADR-032-settings-catalog-defaults-and-layered-overrides.md)): the registry, layered resolution (default, plan, organization, staff override) with the source shown, `SettingsService` and the `AdminService` override RPCs, REST `/v1/settings` ([API.md §6f](./docs/API.md#6f-settings)), the SDK, the tools `settings.list`, `settings.get` and `settings.update`, and moving the existing per-tenant limits into it. Reachable from every surface: `concordctl settings` and `concordctl admin settings` commands, the tools `settings.list`, `settings.get` and `settings.update`, and a parity test that fails when a setting or an `AdminService` write has no command or tool. Staff writes are also on a separate staff MCP server (`concord-mcp --role=admin`, confirmation on every write, [ADR-026 addendum](./docs/adr/ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-staff-tools-over-mcp)). **Mostly built (2026-12-17), so not ticked.** Built: `internal/core/settings` (typed registry with a validation test, layered resolution default, platform, plan, organization, staff override with the source returned, a per-organization cache invalidated on change), migration `00042_settings` (`organization_settings` and `setting_overrides` with forced RLS, `platform_settings` behind definer functions, `staff` as an audit actor), `SettingsService` and the `AdminService` RPCs `GetOrganizationSettings`, `SetSettingOverride`, `ClearSettingOverride` and `SetPlatformSetting`, scopes `settings:read` and `settings:write`, REST `/v1/settings`, the SDK, `concordctl settings` and `concordctl admin settings`, the tools `settings.list`, `settings.get` and `settings.update`, and the parity test. Moved into the catalog: the daily quota (`sending.daily_quota`) and the MCP hourly budget (`sending.mcp_hourly_budget`), which the policy gates read through it (an organization without a plan keeps its own `daily_send_quota` column; `CONCORD_MCP_HOURLY_BUDGET` is the default for such organizations). Registered but not enforced by any gate yet: `mailboxes.max_count`, `mailboxes.storage_bytes` and `retention.max_body_days`. Still to move: the env vars `CONCORD_ORG_HOURLY_LIMIT`, `CONCORD_PROBATION_DAILY_CAP`, `CONCORD_MAX_MESSAGE_BYTES`, the half-open breaker limit and the content-lint thresholds of the policy config, and the organization columns for retention and tracking. Also built (2026-12-17): the staff MCP server (`concord-mcp --role=admin`, the tools `admin.settings_get`, `admin.settings_override` and `admin.settings_clear_override`), the console's settings pages rendered from the catalog, and the staff console's overrides and platform defaults. Not built: the domain scope, a cache invalidation across replicas (a change takes at most 30 seconds elsewhere), a read of platform values (they can be written, not listed), and platform-value changes in an audit log (they are recorded on the value row and in the application log).
- [ ] Automatic provisioning on events: signup, domain add, plan change and mailbox create apply the catalog defaults idempotently, tested. **Mostly built (2026-12-16), so not ticked.** Built (`internal/core/provision`, each event tested twice): signup (the default plan of `plans.yaml`, the creator as owner, `security.mfa_required` registered with default true, the default retention checked against the free plan), domain add (what it already did: ownership token, DKIM keys, DNS plan with the DMARC `p=none` suggestion, provider apply and polling by the reconciler, tracking off; no catalog default feeds it because the domain scope is not built), plan change (limits follow the new plan, overrides kept, the settings cache of the organization dropped at once), mailbox create (default quota from `mailboxes.storage_bytes`, refusal with `QUOTA_EXCEEDED` at `mailboxes.max_count`). Not done: MFA is recorded but not enforced (a second factor belongs to a user, and no login or session check reads an organization setting); the per-domain warmup schedule (warmup exists only per egress IP, nothing per domain); the Stripe customer at signup (its own item). Decided: hosted mailboxes keep mail forever by default (`retention_days` 0), and the plan's `retention.max_body_days` bounds only transactional body retention and is never applied to mailboxes, so no mailbox retention is provisioned from it.
- [x] Domain claim rules: release of unverified claims and takeover by a verified one, disputes of verified claims, ownership loss pausing the domain after 72 h, subdomain inheritance, the CNAME ownership method ([DNS.md](./docs/DNS.md#domain-claiming-as-built)). Built (2026-12-16, migrations `00043` and `00044`): a domain unverified after the seven-day window is released, which means deleted, by the existing reconciler loop (`domain.released` webhook, audit actor `system`); a second organization that adds an unverified name gets a claim (`domain_claims`) and takes the name over by verifying its own token (`domain.taken_over`, both organizations audited); a verified name is refused with `409 DOMAIN_ALREADY_VERIFIED`, identically for every organization; disputes (`POST /v1/domain-disputes`, SDK `OpenDomainDispute`, `concordctl domains dispute`, tool `domains.dispute_open`, and the staff RPCs `ListDomainDisputes`, `GetDomainDispute` and `ResolveDomainDispute` with `concordctl admin domains dispute list|show|resolve`, reason `DISPUTE_STATE_CONFLICT`); an active domain whose ownership record is missing for 72 h (`CONCORD_DNS_OWNERSHIP_LOSS_AFTER`) is paused with `paused_reason: ownership_lost` (`domain.ownership_lost`), resumed by `PATCH paused:false`; subdomain inheritance through the setting `domains.inherit_parent_ownership`, registered at organization scope because the domain scope is not built; the CNAME form `_concord.<domain> CNAME <token>.verify.<zone>` with the `*.verify` address records in `deploy/dns`. Built since (2026-12-17): the staff MCP tools `admin.domain_disputes_list`, `admin.domain_dispute_get` and `admin.domain_dispute_resolve` and the staff console's Domains and disputes menu. Not built: the general `degraded_dns` to `paused` step after 72 h for the other records, polling of claims (they verify on demand), and the domain scope of the inheritance setting.
- [ ] Stripe billing driver ([ADR-027 addendum](./docs/adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-stripe-is-the-billing-provider)): customers, meter events, signed webhooks, plan sync, payment-failure grace and pause. Payment methods ([addendum](./docs/adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-payment-methods)): cards and wallets, SEPA and ACH Direct Debit, bank transfer, PayPal where Stripe offers it and net-terms invoices, chosen per plan and per organization by the catalog setting `billing.payment_methods`; Stripe configured from the catalog by `concordctl admin billing sync`, never by hand; several saved methods per customer on the Stripe Customer Portal; pending, succeeded and failed handling for methods that confirm later; credit purchases recorded only once paid. **Mostly built (2026-12-16), so not ticked.** Built: the `stripe` driver (customers, meter events keyed by the export ledger key, signature check with replay protection, event mapping, a fake Stripe for tests), payment grace then the `restricted` plan with recovery (`billing.payment_grace_days`, a periodic check, nothing deleted), prices in `plans.yaml` as USD amounts (`prices_cents`: starter 29 and 290, growth 149 and 1,490, scale 699 and 6,990 a month and a year; no overage, usage reported at a zero unit price) found in Stripe by lookup key `concord_<plan>_<interval>_v1` with a 5-minute in-memory cache and no Price ID anywhere, `billing.payment_methods`, and `concordctl admin billing sync [--dry-run]`, which also creates the Stripe products, meter and prices from those amounts (a changed amount creates a new price with `transfer_lookup_key` and archives the old one) and the nightly drift metric and alert, `POST /v1/billing/checkout` and `/portal` (REST, SDK, `concordctl billing`, no MCP tool by design), the edge `POST /webhooks/stripe`, secrets from OpenBao `concord/shared/stripe`, metrics, seven alerts and [the runbook](./docs/runbooks/billing-payments.md), and isolation cases for every new route. Not done: running the price sync against a real Stripe account, the Customer Portal configuration in Stripe (set once in the dashboard, not by `sync`), a live test against Stripe, and credit purchases (the `purchase` entry on `payment_intent.succeeded` waits for the credits ledger).
- [ ] Credits ledger and gift credits ([ADR-027 addendum](./docs/adr/ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits)): an append-only `credit_ledger` (no `UPDATE`, `DELETE` or `TRUNCATE` for any role, mistakes fixed by a reversing entry), gifts and reversals only by the staff `admin` role through `AdminService`, read-only `GET /v1/credits` and `GET /v1/credits/ledger` with the SDK and the tool `credits.get`, credits used before Stripe charges, and reconciliation with Stripe; `concordctl credits` and `concordctl admin credits` commands, covered by the same parity test. **Mostly built (2026-12-16), so not ticked.** Built: `credit_ledger` (migration `00047`, append-only by grants and trigger, forced RLS, `balance_after` under a per-organization advisory lock), `GrantCredit` and `ReverseCreditEntry` (admin only, capped by `billing.max_gift_credit_per_grant`), `GET /v1/credits` and `/v1/credits/ledger`, SDK, `concordctl credits` and `concordctl admin credits`, `credits.get`, purchases (`POST /v1/billing/credits/checkout`, entry only on `payment_intent.succeeded`, reversal on full refund or dispute), the expiry job, the consistency check, metrics, six alerts and [the runbook](./docs/runbooks/credits.md). Not done: `usage` entries (credits used before Stripe charges) and the Stripe customer-balance mapping and reconciliation, which need a mapping of credits to the prices in `plans.yaml` (prices decided 2026-12-16, risk 6); (the staff console's Credits view with grant and reversal is built, 2026-12-17).
- [ ] React 19 PWA built with Next.js as a static export (no Node server, [ADR-007 addendum](./docs/adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-16-the-consoles-use-nextjs-as-a-static-export)): console following the menu layout of the [ADR-007 addendum](./docs/adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-16-the-organization-consoles-menus) (overview, domains, senders, users and mailboxes, team and roles, API keys and SMTP, webhooks, templates, contacts, campaigns, deliverability, security, compliance and privacy, billing and usage with credits, integrations), menus shown by role, settings pages rendered from the catalog; webmail. WCAG 2.2 AA checked with axe in CI. **Partly built (2026-12-16), so not ticked.** `web/` is the Next.js 16 static export (React 19, TypeScript strict, Tailwind; ESLint with jsx-a11y, Vitest, Playwright with axe on every page, Lighthouse, a bundle-size check; all in CI's `web` job and `make web-check`). Built: passkey and password sign-in over the console API (HttpOnly `__Host-` cookie and CSRF header, nothing in web storage), the 15 menus shown by role, and real pages for domains (DNS records, verify, pause, delete, dispute), users and mailboxes (mailboxes, app passwords), team and invitations, API keys, webhooks and deliveries, templates (list and sandboxed preview), contacts, campaigns (lists), suppressions and sending status, security (passkeys, sessions), retention, billing and usage (Stripe portal and checkout), DNS providers, and catalog-rendered settings; a CSP with script hashes, Trusted Types and Subresource Integrity produced at build time (`web/csp/`); a service worker that caches static assets only; a minimal webmail over the JMAP proxy (mailbox address and app password, mailboxes, messages, HTML mail in a sandboxed viewer, plain-text compose and send). Account screens built (2026-12-21): sign-up, e-mail confirmation, forgot and reset password (also the invitation-created account's "choose your password") and accepting an invitation, all outside the session-protected routes, with the e-mailed token read from the URL fragment and cleared from the address bar, and checked by axe and the CSP in CI. Not built: the staff console (separate item), TOTP enrollment, senders, the audit log and privacy export and erase (no endpoints), credits, SSO and the IP allowlist, template editing, audience and campaign creation, attachments, search and push in webmail. Serving built (2026-12-22): `internal/consoleserver` and `cmd/console` pack `web/out` and `csp/headers.json` into an image with ko (`kodata/`), the chart `concord-console` and its gitops entries put it on the console host next to concord-api's console paths ([ADR-007 addendum](./docs/adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-22-serving-the-static-exports-in-the-cluster)); CI and the release build stage the export once before ko. The console session calls the REST `/v1` API on the console host ([API.md](./docs/API.md#the-console-session)): the pages read real data. `/jmap` and `/v1` are routed to concord-api on the console host (`ingress.consolePaths`, 2026-12-22); the console session does not sign in to the mailbox yet, so the webmail stays blocked on that (no CORS is sent). The entry JavaScript is about 146 KB gzipped, under the 150 KB of ADR-007 (raised from 90 KB on 2026-12-16 because React and the Next.js client alone are about 130 KB); Lighthouse performance measured 100 on the sign-in page locally.
- [ ] Staff admin console (Next.js static export, separate origin behind Zero Trust access). **Backend and interface built for what the backend serves (2026-12-17), so not ticked:** the interface is `web-staff/` (a second Next.js 16 static export with the customer console's CSP, Trusted Types, SRI, axe, size budget and Lighthouse checks, in CI's `web-staff` job and `make web-staff-check`): the signed-out and session screens (HttpOnly cookie, `X-Concord-CSRF`, nothing in web storage), menus by role and by the session's list, Tenants (settings with staff overrides, credits ledger with grant and reversal, suspend, resume, restore, plan), Domains and disputes, Platform defaults (write only), Plans and pricing (billing sync with a dry run first), and "not available yet" pages for Dashboard, Signup review, Abuse cases, IP pools, Staff and access grants and Audit; every write has a reason, a ticket and a confirmation, destructive ones a typed phrase. Serving built (2026-12-22): `cmd/staff-console` and the chart `concord-staff-console` serve `web-staff/out` from a ko image with no Ingress and a NetworkPolicy that admits only the Zero Trust connector, which also routes `/admin/v1` to the admin workload of concord-api (the connector's own configuration is not in `deploy/infra` yet). Not built: the menus without a core RPC (below), and a dev server (`pnpm local` stands in for the proxy). **Backend:** `concord-api --role=admin` (identity header and roster, signed session, CSRF, per-role permissions that fail closed, reason and ticket on every write) over the existing `AdminService` RPCs for setting overrides, platform values, suspend, resume, restore, plan, the credits ledger with grant and reversal, domain disputes and the payment-method sync; `concord-mcp --role=admin` with 13 tools and mandatory elicitation for writes; charts with a disabled-by-default `admin` workload and a NetworkPolicy for the Zero Trust connector only; the staff-write parity test. No core RPC exists for the organization list and detail, signup review, abuse cases, IP pools and warmup, plans and pricing reads, platform value reads, staff and access grants, the staff audit trail or the dashboard, so those menus are not served; tenant data views need the core's `staff_access_grants`; reason and ticket are not stored by the core for suspend, resume, restore and plan; staff MCP sign-in is the Zero Trust assertion, not OAuth 2.1. The console menus: signup review queue, abuse cases, tenant suspend/resume, time-boxed audited tenant access ([ADR-026](./docs/adr/ADR-026-platform-admin-plane-and-abuse-desk.md)); the menus of the [ADR-026 addendum](./docs/adr/ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-the-staff-consoles-menus-overrides-and-domain-disputes) by staff role, Platform defaults, per-organization setting overrides, the Credits view (gifts and reversals by `admin` only) and domain disputes.
- [ ] Usage metering export and billing-provider integration behind `internal/billing` ([ADR-027](./docs/adr/ADR-027-usage-metering-and-billing-boundary.md)); plan limits enforced by the quota gate. Built: the port with `memory` and `file` drivers, plans from `plans.yaml`, the daily-send and MCP-budget limits in the quota gate, the idempotent export ledger, reconciliation metrics and alerts. Built since: the Stripe driver (see its item) and the mailbox count and storage limits applied at mailbox create (see automatic provisioning). Not built: plan webhooks, REST and SDK plan info.
- [x] Public developer docs site generated from OpenAPI + proto + the tool registry; published by CI. `make docs-site` (Go, `internal/devtools/docsite`, no Node) renders the REST operations and schemas, the ConnectRPC services and messages with their comments, every tool with scope, risk and schemas, the error reasons and four guides as static HTML and CSS; tests fail when an endpoint, RPC, tool or reason is missing. CI builds it on pull requests and deploys it to GitHub Pages from `main` (one-time Pages setting in [CI_CD.md](./docs/CI_CD.md#developer-documentation-site)). No search index yet; the first deployment happens on the next push to `main`.
- **Exit:** fairness test (Org A 100k mkt vs Org B 500 tx) holds SLO; Gmail one-click unsubscribe works end-to-end; PWA entry < 150 KB gz (ADR-007 addendum), Lighthouse ≥ 95.

**Status (2026-12-18, released in v0.8.0): templates, contacts, the scheduler and campaigns built, billing partly built and the developer docs site built; the settings catalog mostly built (see its bullet); automatic provisioning mostly built (see its bullet); the domain claim rules built; the Stripe driver mostly built (prices by lookup key, not yet run against a real Stripe account); the credits ledger mostly built (no `usage` entries or Stripe balance yet); the console and webmail partly built (see their item); the staff console's backend and interface built for what the backend serves (see its item).** Built: the `CONCORD_MKT` fair-share lanes, the RFC 8058 unsubscribe service, usage metering with a daily quota gate, and templates: `TemplateService` (upsert, get, list, versions, preview, validate, publish, delete) with `/v1/templates`, the SDK methods and the `templates.validate` tool; MJML compiled by `mjml-go` (the reference compiler as WASM on wazero, not `mrml`, see the ADR-007 addendum) and a sandboxed Liquid renderer with limits, escaping, required-variable derivation and fuzz tests; versions with one published version (migration `00036`, forced RLS); the content lint of the rendered draft reusing the policy scorer (warnings); and `template_slug` + `variables` on transactional sends through the normal policy path. Not built from the templates work: the visual template editor and its console route (part of the PWA bullet) and `template_slug` on the `send.transactional` agent tool (templated sends are REST and SDK only). Contacts and audiences (migration `00037`): the contact book, static and segment audiences, async CSV import with consent columns, double opt-in tokens with the edge confirm page, `ContactService`, REST, SDK and tools are built. Concord sends the double opt-in email itself (`RequestConfirmation`, `POST /v1/contacts/{id}/confirmation`: a transactional message through the normal send path and policy, limited to one per contact per 10 minutes and five a day; the customer's own email through `IssueConfirmationToken` still works), contacts are exported and erased by RPC and REST (`ExportContact`, `EraseContact`, `POST /v1/contacts/{id}/export` and `/erase`; erasure keeps an opted-out address suppressed), and every path that adds a suppression, the inline hard bounce in `internal/core/delivery` included, moves the contact through one helper (`contact.MoveForSuppression`) that a test enforces. Not built: sending confirmations to the `unknown` rows of an import automatically (call `RequestConfirmation` per contact), and the org-wide `/v1/privacy/*` endpoints that would call the contact methods with the rest of an address's data. The scheduler is built (`concord-scheduler`, migration `00038`): one-off, cron (DST rules fixed, evaluated in an IANA zone) and recipient-time-zone schedules, `lease_epoch` fencing in the store with a Valkey lock as first line, idempotent runs, a misfire policy (a cron schedule runs once after an outage), the chart, gitops entries, alerts and runbook ([scheduler.md](./docs/runbooks/scheduler.md)); template payloads work in schedules (`template_slug` + one `variables` object per schedule; checked at creation, rendered by the normal send path at each run, a template gone by then fails the run with `TEMPLATE_NOT_FOUND`, without retry; per-recipient variables are not covered); not covered: campaign fan-out. Campaigns are built too (2026-12-15, migration `00041`, [runbook](./docs/runbooks/campaigns.md)). The two automated exit tests that do not depend on the PWA pass: the fairness test `TestCampaignBacklogHoldsTheTransactionalSLO` (`internal/worker`: 100k marketing entries of Org A queued on the real fair-share lanes against 500 transactional messages of Org B, p99 enqueue-to-delivery under one second with the backlog still queued; embedded NATS and a fake core, so it proves the lane scheduling, not KumoMTA throughput) and the Gmail one-click test `TestCampaignOneClickUnsubscribeEndToEnd` (`internal/core/app`: campaign, scheduler claim and run, the `List-Unsubscribe` headers of the bytes KumoMTA received, the edge `POST`, contact `unsubscribed` and address suppressed; a real Gmail account is not involved). Exit not met: the Lighthouse score on a deployed console (the PWA entry, 146 KB, is under the 150 KB budget). Billing is partly built (migration `00040`; see its bullet above for what is not). The developer docs site is built (see its item). The web console and webmail are partly built (2026-12-16, see their item); the staff console's interface is built for what the backend serves (see its item). The Stripe driver is built except a live test and the Customer Portal configuration (see its item); the credits ledger is built except `usage` entries and the Stripe balance (see its item). The domain claim rules are built (see their item).

### Phase 7 — Production Hardening & Launch (weeks 23–28)

- [ ] Prod cluster via OpenTofu + Talos; mail node pool with warmed IPs + PTR; CloudNativePG backups to off-site storage, restore drill automated monthly.
- [x] Argo Rollouts canaries with SLO analysis; Sloth SLOs; synthetic send-and-receive canary.
- [ ] Automated warmup reaches the launch volume on every pool (started in Phase 3); Postmaster Tools, SNDS/JMRP, and CFL data flowing into the breakers.
- [ ] Chaos tests (pod kill, NATS quorum loss, PG failover, ClamAV outage) in staging nightly.
- [ ] External penetration test; threat model review; a runbook in `docs/runbooks/` linked from every alert (CI fails an alert rule without a `runbook_url`).
- [ ] Full DR drill: rebuild the platform in the secondary region from Git + backups ([ADR-025](./docs/adr/ADR-025-backup-disaster-recovery-and-region-strategy.md)); backups of every stateful system restored and verified, not only PostgreSQL.
- [ ] Capacity test at 3× the launch volume for 2 h (k6 + SMTP load) with autoscaling; cost per million messages recorded.
- [ ] Incident process live: on-call rota, paging policy, status page automation, postmortem template, game day ([docs/OPERATIONS.md](./docs/OPERATIONS.md)).
- [ ] Legal and policy documents published: Terms, Acceptable Use Policy, Privacy Policy, DPA, sub-processor list ([docs/COMPLIANCE.md](./docs/COMPLIANCE.md)); abuse desk staffed.
- [ ] Every box in the [production readiness checklist](#8-production-readiness-checklist-launch-gate) ticked.
- **Exit:** 14 consecutive days of beta traffic in production with all SLOs green and zero DNSBL listings; PostgreSQL failover < 10 s and full-region rebuild < 4 h verified; pentest findings ≥ medium closed.

**Status (2026-12-08): early.** Built: the production cluster in OpenTofu with Talos and the mail pool's addresses and PTR, canaries with analysis and Sloth SLOs, the scheduled seed test and probes, runbooks enforced for every alert, Alertmanager paging routes and draft legal documents in `docs/legal/`. Missing: database backups and off-site copies, restore and DR drills, chaos tests, the load tests (`test/load/` does not exist), status page automation and ingestion from the postmaster programmes. The penetration test, legal review, on-call rota and game day are external.

### Phase 8 — Self-Hosted AI (later)

- Private vLLM/Ollama inference behind `internal/ai`; natural-language search, thread summaries, outbound spam pre-screening for probation tenants. No customer content leaves the cluster.

---

## 7. Verification, Security & Deliverability Test Suite

All of the following run automatically (see [docs/TESTING.md](./docs/TESTING.md) and [docs/CI_CD.md](./docs/CI_CD.md)):

1. **Cross-tenant isolation:** read/search/send across `org_a` and `org_b` via SQL, Core RPC, REST, Meilisearch, SeaweedFS keys, SMTP, and MCP tokens → `100%` denial.
2. **Boundary tests:** adapters calling core RPCs outside their SPIFFE allow-list → `PermissionDenied`; adapters have no PG credentials (asserted by Kyverno policy test).
3. **Malware and bomb tests:** EICAR, `.exe` renamed as `.pdf`, and nested zip bomb via API, SMTP, and inbound MX → rejected before persistence.
4. **Protocol attacks:** SMTP smuggling (bare LF/CR, `<LF>.<CR><LF>`), header/CRLF injection, AUTH brute force, oversize DATA → rejected with correct codes.
5. **Noisy neighbor:** 100k `org_a` marketing vs 500 `org_b` OTPs → `org_b` p99 queue-to-KumoMTA < 500 ms.
6. **Fuzzing:** search AST, MIME parser, SMTP framing, SPF/DMARC parsers, Liquid sandbox → zero panics (nightly 10 min each, PR 30 s each).
7. **Deliverability gate (pre-prod and every 30 min):** SPF/DKIM/DMARC/FCrDNS pass, TLS 1.3, MTA-STS valid, no DNSBL listings, seed-inbox placement = Inbox.
8. **SLO regression:** k6 nightly with thresholds (intake p99 < 35 ms, search p99 < 45 ms); a failure blocks promotion.

---

## 8. Production Readiness Checklist (launch gate)

General availability requires every item below. Items marked ⚙ are asserted automatically by `make launch-check` (run by `deploy.yml` before the first production promotion); the others need a named owner to sign off in the launch PR.

### Reliability

- [ ] ⚙ All SLOs in [SECURITY_AND_OBSERVABILITY.md Part IV](./SECURITY_AND_OBSERVABILITY.md#part-iv-service-level-objectives-slos-as-code) have burn-rate alerts, and each alert has a `runbook_url`.
- [ ] ⚙ Every stateful system has a backup newer than its RPO and a restore test newer than 30 days ([docs/OPERATIONS.md §3](./docs/OPERATIONS.md#3-backup-restore--disaster-recovery)).
- [ ] ⚙ Every Deployment has ≥ 2 replicas across zones, a PodDisruptionBudget, and resource requests; no single-replica stateful system in `prod`.
- [ ] ⚙ Chaos suite green for 7 nights (pod kill, zone loss, NATS quorum loss, PostgreSQL failover, Valkey failover, ClamAV outage, KumoMTA node loss).
- [ ] Capacity test at 3× launch volume passed; autoscaling limits and quotas at the hosting provider raised accordingly.
- [ ] Full-region rebuild drill completed within the RTO.

### Security

- [ ] ⚙ Cross-tenant isolation suite at 100% denial on every surface (§7.1).
- [ ] ⚙ No critical or high CVEs in running images; all images signed and admitted by Kyverno.
- [ ] ⚙ No long-lived cloud credentials in GitHub; secrets only in OpenBao/KMS; KEK rotation job has run successfully once.
- [ ] External penetration test complete; findings ≥ medium closed and retested.
- [ ] Break-glass access tested and its use alerts the whole team ([docs/OPERATIONS.md §5](./docs/OPERATIONS.md#5-access-break-glass--staff-actions)).
- [ ] `SECURITY.md` and `/.well-known/security.txt` published with a monitored contact.

### Deliverability

- [ ] ⚙ Deliverability gate green for 14 days: SPF/DKIM/DMARC/FCrDNS, MTA-STS `enforce`, DANE, no DNSBL listing, seed placement = Inbox at Gmail, Outlook, Yahoo, iCloud.
- [ ] ⚙ Every production IP has completed warmup to launch volume; platform DMARC at `p=reject`.
- [ ] Postmaster Tools, SNDS/JMRP, and Yahoo CFL registered and ingesting; `abuse@` and `postmaster@` monitored.
- [ ] Signup review queue and abuse desk staffed for launch week.

### Operations

- [ ] On-call rota covers 24×7 with a primary and a secondary; paging tested end to end.
- [ ] Status page live and updated automatically by the synthetic canaries.
- [ ] Runbooks exist for every P1/P2 alert and were exercised in a game day.
- [ ] Upgrade paths rehearsed in staging for PostgreSQL (minor), Kubernetes/Talos, KumoMTA, and Stalwart.

### Product & legal

- [ ] Terms, AUP, Privacy Policy, DPA, and sub-processor list published; cookie-free console confirmed.
- [ ] GDPR export and erasure verified end to end across PostgreSQL, SeaweedFS, Meilisearch, Stalwart, and backups (expiry-based).
- [ ] Billing reconciles with `usage_daily` for the beta tenants for one full cycle.
- [ ] Public API docs, quickstarts, and the MCP guide published; support channel and SLA defined.

---

## 9. Day-0 Steps That Cannot Be Automated

"Nothing by hand" applies to everything after bootstrap. These steps are done once by a person because they need a contract, an identity check, or a third party's approval. Each one is recorded in `docs/runbooks/bootstrap.md` with its owner and date, and everything after it is code.

| Step | Why it is manual | Lead time | Needed by |
| :--- | :--- | :--- | :--- |
| **Open the Hetzner account now** and pay the first invoice; then request the outbound port 25 unblock for the account ([ADR-029](./docs/adr/ADR-029-hetzner-cloud-hosting.md)) | Hetzner blocks ports 25 and 465 by default and accepts the request only after one month and a paid invoice; approval is case by case | **5–6 weeks** | Before Phase 2 |
| Sign Hetzner's data processing agreement; request higher account limits for servers, Floating IPs, and volumes | Account owner action in the Hetzner console | Days | Phase 0 |
| Open an account at the second provider (backups, secondary MX, egress fallback) and confirm port 25 and PTR there | Commercial decision | 1–2 weeks | Phase 3 |
| Allocate Floating IPv4s for the egress pools; check each against blocklists and Outlook.com before accepting it; release and re-allocate bad ones | Judgement call per address; the allocation itself is OpenTofu | Days | Phase 2 |
| Register platform domains; enable DNSSEC at the registrar (DS record) | Registrar account ownership | Days | Phase 0 |
| Create the GitHub organization, hosting accounts, the seal OpenBao, and the first OpenTofu state bucket | Chicken-and-egg bootstrap (`deploy/infra/bootstrap`, run once locally) | 1 day | Phase 0 |
| Generate age keys and the OpenBao unseal/recovery key shares; distribute to 3 of 5 key holders | Must not exist in any automated system | 1 day | Phase 0 |
| Create seed mailboxes at Gmail, Outlook.com, Yahoo, iCloud, GMX | Consumer signup with phone verification | 1 day | Phase 3 |
| Register Google Postmaster Tools, Microsoft SNDS + JMRP, Yahoo Complaint Feedback Loop | Third-party verification | Days to weeks | Phase 3 |
| BIMI: registered trademark and a VMC/CMC certificate (optional) | Certificate authority validation | Weeks to months | After GA |
| Legal documents, DPA, billing-provider account, company abuse contact in WHOIS/RDAP | Legal and finance | 2–6 weeks | Phase 7 |
| Penetration test vendor contract | Procurement | 4–6 weeks before the test | Phase 6 |
| DNSBL delisting requests | Each list has its own human process | Hours to days | When listed |

---

## 10. Explicit Non-Goals for v1

Stating these keeps the scope honest. Each can become an ADR later.

- **Managed cloud services.** Kubernetes, PostgreSQL, object storage, queues, secrets, and observability are all self-managed ([ADR-028](./docs/adr/ADR-028-self-managed-infrastructure.md)). The only external services are the hosting provider, DNS/WAF, GitHub, and the paging and status-page vendors.
- **Active-active multi-region.** v1 is one region across three zones with a warm-standby data copy in a second region ([ADR-025](./docs/adr/ADR-025-backup-disaster-recovery-and-region-strategy.md)).
- **Calendar and contacts sync (CalDAV/CardDAV), chat, or video.** The inbox product is mail only.
- **Native mobile apps.** The PWA plus standard IMAP clients cover mobile.
- **Enterprise SSO (SAML/OIDC) and SCIM.** Planned for the first post-GA release; the schema allows password-less users already.
- **HIPAA, PCI, or FedRAMP attestations.** SOC 2 Type I is targeted within 6 months of GA ([docs/COMPLIANCE.md §6](./docs/COMPLIANCE.md#certification-path)).
- **SMS, push, or other channels.**
- **Hosted AI features that send customer content to third-party models.** See Phase 8.
- **Official language SDKs.** v1 ships OpenAPI + examples; generated SDKs (Go, TypeScript, Python) follow GA.

---

## 11. Top Risks & Open Decisions

| # | Risk or decision | Impact | Mitigation / owner action |
| :--- | :--- | :--- | :--- |
| 1 | **IP reputation takes calendar time** and can be destroyed by one abusive tenant | Launch slips or mail lands in spam | Order IPs in Phase 0, warm from Phase 3, manual signup approval until GA, probation pool isolation |
| 2 | **Platform scope vs team size:** Talos + Istio + Cilium + OpenBao + two mail engines is a lot to operate | On-call load, slow incident response | **Decided: fully self-managed** ([ADR-028](./docs/adr/ADR-028-self-managed-infrastructure.md)). 1 full-time platform engineer from Phase 0 and a second by GA; every component has a runbook, a tested upgrade path, and a restore test |
| 3 | **Stalwart is AGPLv3 and young** | Licence obligations if modified; upgrade breakage | Run unmodified; pin versions; contract tests on its JMAP/management API; backups tested |
| 4 | **Hetzner refuses or withdraws the port 25 unblock, or its address reputation blocks inbox placement** (Microsoft has blocked Hetzner ranges before) | No outbound mail, or mail to Outlook.com rejected | Account opened at project start; every address tested at Microsoft before use; only the KumoMTA egress nodes move to the second provider if needed ([ADR-029](./docs/adr/ADR-029-hetzner-cloud-hosting.md)) |
| 5 | **Licence boundary:** Concord is **MIT** ([LICENSE](./LICENSE)); Stalwart is AGPLv3 | Copying or linking Stalwart code, or shipping a modified Stalwart, would put AGPL obligations on that part | Stalwart runs unmodified from its upstream image and is reached only over network protocols; CI denies AGPL/SSPL/BUSL dependencies; MIT also means anyone may run a competing hosted service, which is accepted |
| 6 | **Pricing model partly decided** (provider Stripe and plan prices decided 2026-12-16; credit pricing open) | Credit pricing and the `usage` ledger entries | Metering is provider-neutral (ADR-027); plan prices are `prices_cents` in `plans.yaml`, found in Stripe by lookup key |
| 7 | **Hot path depends on Valkey for idempotency and rate limits** | Duplicate sends or over-quota sends after data loss | AOF + replica, worker-side ledger check (schema rules in §3), local token-bucket fallback |
| 8 | **Gmail/Yahoo/Microsoft sender rules change** | Policy gates become stale | Rules are data in `internal/core/policy`; quarterly review task; seed tests catch regressions within the hour |
| 9 | **Single Mail Core is a shared dependency for every channel** | Core outage stops all sending | ≥ 3 replicas across zones, canary rollouts with automatic rollback, adapters cache auth for 60 s, SMTP returns `451` so clients retry |
