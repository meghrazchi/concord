# Concord — Robust & High-Performance System Architecture

> Companion documents: [README.md](./README.md) · [SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md) · [PLAN.md](./PLAN.md) · [DNS](./docs/DNS.md) · [Deliverability](./docs/DELIVERABILITY.md) · [Deployment](./docs/DEPLOYMENT.md) · [CI/CD](./docs/CI_CD.md) · [Testing](./docs/TESTING.md) · [MCP & Tools](./docs/MCP_AND_TOOLS.md) · [ADRs](./docs/adr/README.md)

---

## 1. Core Architectural Guarantees & SLOs

Concord is engineered to serve external B2B organizations at high throughput with **zero single points of failure (SPOF)**, **deterministic tail latencies**, and **architectural immunity to spam and noisy neighbors**.

| Metric / Guarantee | Production Target (SLO) | Enforcing Mechanism |
| :--- | :--- | :--- |
| **Platform Availability (API & MX)** | **`99.99%`** | Multi-AZ stateless Go pods + dual-DC MX (`10 mx1`, `20 mx2`) + RAFT NATS/SeaweedFS + CloudNativePG Postgres HA |
| **Transactional Intake Latency (`POST /v1/send`)** | **`p50 < 8ms` · `p99 < 35ms`** | L1 in-RAM auth/domain cache + 1-RTT Valkey Lua gate + RAFT `R=3` NATS JetStream publish |
| **Transactional Queue-to-SMTP Handoff** | **`p50 < 25ms` · `p99 < 150ms`** | Dedicated `CONCORD_TX` NATS push consumers + pre-warmed KumoMTA connection pools |
| **Full-Text + Filtered Email Search** | **`p50 < 15ms` · `p99 < 45ms`** | Go AST filter pre-validation + Rust Meilisearch mmap index + HMAC Tenant Tokens |
| **Message Durability (Accepted `202`)** | **`99.9999%` (`0` silent drops)** | NATS `R=3` disk quorum + automatic PostgreSQL ACID Outbox fallback + KumoMTA NVMe spool |
| **Recovery Point / Time (RPO / RTO)** | **`RPO < 60s` · `RTO < 10m`** | Continuous `pgBackRest` WAL streaming to Cloudflare R2 + cross-node SeaweedFS replication |

---

## 2. Service Boundaries — The Mail Core and Its Adapters

Concord is built around **one rule**: *only the Mail Core (`concord-core`) owns tenant state and decides whether a message may be sent.* Every other service is a thin, stateless **adapter** that translates a protocol (HTTP, MCP, SMTP, JMAP, DNS, cron) into calls to the core's versioned ConnectRPC API ([ADR-013](./docs/adr/ADR-013-separated-mail-core-and-api-first-contracts.md)).

```mermaid
flowchart LR
    subgraph Clients
        APP["Customer backends"]
        AGENT["AI agents / LLM apps"]
        LEGACY["Apps & devices (SMTP)"]
        HUMAN["Console & Webmail users"]
        IMAPC["IMAP/POP3 clients"]
        INET["Internet MTAs"]
    end

    subgraph Adapters["Stateless adapters — no tenant DB credentials"]
        API["concord-api<br/>REST / Console BFF"]
        MCP["concord-mcp<br/>MCP + tool calling"]
        SMTP["concord-smtp<br/>465 / 587 / 2525 relay"]
        INBOX["concord-inbox<br/>mailboxes, inbound events,<br/>parse routes, indexing"]
        DNS["concord-dns<br/>DNS reconciler"]
        SCHED["concord-scheduler"]
        WORK["concord-worker<br/>tx / mkt / ops"]
    end

    CORE[["concord-core — Mail Core<br/>policy · tenancy · domains · credentials<br/>templates · suppression · message lifecycle"]]

    subgraph Engines["Mail engines"]
        KUMO["KumoMTA (egress)"]
        STAL["Stalwart (MX · IMAP · POP3 · JMAP)"]
    end

    subgraph Data["State (owned by core unless noted)"]
        PG[("PostgreSQL 18")]
        NATS[("NATS JetStream")]
        VK[("Valkey")]
        S3[("SeaweedFS S3")]
        MEILI[("Meilisearch — inbox-owned")]
    end

    APP --> API
    AGENT --> MCP
    LEGACY --> SMTP
    HUMAN --> API
    IMAPC --> STAL
    INET -->|"MX :25"| STAL

    API & MCP & SMTP & INBOX & DNS & SCHED & WORK -->|"ConnectRPC + mTLS"| CORE
    CORE --> PG & NATS & VK & S3
    NATS --> WORK --> KUMO
    STAL -->|"outbound relay :2525"| SMTP
    STAL -->|"inbound hooks"| INBOX
    INBOX --> MEILI
    KUMO -->|"delivery / bounce webhooks"| WORK
```

| Service | Kind | Owns | Talks to | Scales on |
| :--- | :--- | :--- | :--- | :--- |
| **`concord-core`** | **Mail Core** (system of record) | PostgreSQL tenant schema, send policy, NATS publish, Valkey gates, blob writes | PG, NATS, Valkey, SeaweedFS, ClamAV | CPU + RPS (HPA), ≥ 3 replicas |
| `concord-api` | Edge adapter | Nothing (stateless) | core | RPS |
| `concord-api --role=edge` | Public edge (same binary, separate Deployment) | Nothing. Serves unsubscribe, click/open tracking, MTA-STS policies, mail-client autoconfig, image proxy | core | RPS (isolated from the authenticated API) |
| `concord-api --role=admin` | Staff console BFF (separate origin, Zero Trust access) | Nothing ([ADR-026](./docs/adr/ADR-026-platform-admin-plane-and-abuse-desk.md)) | core `AdminService` | — |
| `concord-mcp` | Edge adapter | Nothing (OAuth sessions via core) | core | Concurrent sessions |
| `concord-smtp` | Edge adapter | Nothing (streams DATA to core) | core | Connections |
| `concord-inbox` | Domain adapter | Meilisearch index, Stalwart provisioning | core, Stalwart, Meilisearch | Inbound events lag (KEDA) |
| `concord-dns` | Reconciler | Nothing (desired state from core) | core, libdns providers, authoritative DNS | Domain count (sharded leases) |
| `concord-scheduler` | Poller | Nothing (leases live in the core) | core | Replicas (a lease per schedule; stale ones fenced) |
| `concord-worker` | Async adapter | Nothing | NATS, KumoMTA, core | NATS consumer lag (KEDA) |

**Boundary enforcement (automated, not by convention):**

1. **Network:** Istio ambient `AuthorizationPolicy` + Cilium policies allow only adapter service accounts to reach `concord-core`; only `concord-core` can reach PostgreSQL tenant roles ([ADR-022](./docs/adr/ADR-022-zero-trust-runtime-security.md)).
2. **Code:** `depguard` in `.golangci.yml` forbids importing `internal/core/...` from any package except `cmd/core`.
3. **Contract:** `buf breaking` blocks incompatible API changes; adapters pin a contract major version (`concord.core.v1`).

### 2.1 Mail Core API surface (`proto/concord/core/v1`)

| Service | Key RPCs |
| :--- | :--- |
| `MessageService` | `SendMessage`, `SubmitMessage` (client-stream, for SMTP), `GetMessage`, `ListEvents` |
| `TemplateService` | `UpsertTemplate`, `PreviewTemplate`, `PublishVersion` |
| `DomainService` | `CreateDomain`, `GetDNSPlan`, `ReportDNSObservation`, `RotateDKIM`, `GetDeliverabilityHealth` |
| `CredentialService` | `Authenticate` (API/SMTP/MCP key → principal), `CreateCredential`, `RevokeCredential` |
| `SuppressionService` | `Check`, `Add`, `Remove`, `Import` |
| `MailboxService` | `CreateMailbox`, `CreateAlias`, `SetQuota` (desired state; `concord-inbox` reconciles Stalwart) |
| `InboundService` | `RecordInbound`, `ResolveRoute` |
| `ContactService` | `UpsertContact`, `ImportContacts`, `UpsertAudience`, `RecordConsent` |
| `IdentityService` | `CreateSession`, `VerifySession`, `RegisterPasskey`, OAuth 2.1 grants for MCP |
| `UsageService` | `GetUsage`, `GetPlanLimits` ([ADR-027](./docs/adr/ADR-027-usage-metering-and-billing-boundary.md)) |
| `PrivacyService` | `EraseSubject`, `ExportSubject`, `DeleteOrganization` |
| `AdminService` | Staff only: `ListAbuseCases`, `SuspendOrganization`, `GrantTenantAccess`, `ReviewSignup` ([ADR-026](./docs/adr/ADR-026-platform-admin-plane-and-abuse-desk.md)) |
| `DeliveryService` | `DeliverMessage` (worker-only, `CONCORD_WORKER_TOKEN`), `ClaimSchedule` |
| `DeliveryEventService` | `RecordDeliveryResults` (KumoMTA results, batch, worker-only, `CONCORD_WORKER_TOKEN`) |

### 2.2 Key flows

#### Transactional send (API or MCP tool call)

```mermaid
sequenceDiagram
    participant C as Client / Agent
    participant E as concord-api / concord-mcp
    participant Core as concord-core
    participant V as Valkey
    participant N as NATS CONCORD_TX
    participant W as concord-worker (transactional lane)
    participant K as KumoMTA
    C->>E: POST /v1/send/transactional (or tools: send.transactional)
    E->>Core: Authenticate + SendMessage (Connect, mTLS)
    Core->>Core: policy gates (domain active, alignment, content lint)
    Core->>V: 1-RTT Lua gate (idempotency, rate, breaker, suppression)
    Core->>N: publish R=3 (Nats-Msg-Id) — outbox fallback on degrade
    Core-->>E: 202 {message_id}
    N->>W: deliver
    W->>K: inject (DKIM-signed, VERP, pool=tx/probation)
    K-->>W: delivered / bounced webhook
    W->>Core: RecordDeliveryResults (batched)
```

As built today (`CONCORD_DISPATCH_DRIVER=nats`), the publish goes through the transactional outbox relay, and the worker asks the core to deliver each entry with `DeliveryService.DeliverMessage`; the core DKIM-signs and hands the message to its transport (`CONCORD_TRANSPORT_DRIVER`: SMTP to `CONCORD_RELAY_ADDR`, or KumoMTA's injection API with a signed VERP return path), so DKIM keys stay in the core ([OPERATIONS.md](./docs/OPERATIONS.md#delivery-queue)). KumoMTA's log hook posts its results to `concord-worker`, which relays them with `DeliveryEventService.RecordDeliveryResults`; both service-only RPCs accept only `CONCORD_WORKER_TOKEN`.

**SMTP submission (apps, devices, webmail)**: `client → concord-smtp :587 (STARTTLS, AUTH) → stream DATA → core.SubmitMessage → same policy + queue → SMTP reply code from core`. Stalwart relays mailbox-user mail via `:2525` (implicit TLS, client certificate allow-list) to `core.RelayMessage`, which resolves the sender to its mailbox, checks the `From:` against the mailbox and its aliases, and then takes the same path ([ADR-015](./docs/adr/ADR-015-transactional-smtp-submission-service.md)).

**Inbound mail**: `Internet MTA → Stalwart MX :25 (SPF/DKIM/DMARC/ARC, spam filter, ClamAV) → store mailbox → hook → concord-inbox → core.RecordInbound → search index + parse-route webhook`.

**MCP / tool calling**: `agent → concord-mcp (OAuth 2.1 / concord_mcp_* key) → tool registry → core RPC → audited result`. Read-only tools return delimited, untrusted plain text; send tools are capped by per-token budgets ([ADR-014](./docs/adr/ADR-014-mcp-and-llm-tool-calling-gateway.md)).

---

## 3. High-Availability Multi-Node Topology

```mermaid
flowchart TD
    subgraph Edge["Global Anycast & Multi-DC Ingress"]
        CF_WAF["Cloudflare Anycast CDN + WAF + DDoS L7 (app, api, mcp, unsub)"]
        DNS_MX["Dual MX (10 mx1, 20 mx2) - DNS only"]
        L4_LB["L4 TCP LB / hostNetwork (25, 465, 587, 993, 995)"]
    end

    subgraph AppPool["K8s app pool — stateless Go (HPA + KEDA)"]
        API["concord-api"]
        MCP["concord-mcp"]
        SMTPD["concord-smtp"]
        CORE["concord-core (Mail Core, >= 3 replicas)"]
        INBOX["concord-inbox"]
        DNSC["concord-dns"]
        SCHED["concord-scheduler (fenced leases)"]
        WORKER["concord-worker (transactional and marketing lanes, fair-share)"]
        CLAM_POOL["ClamAV clamd pool"]
        UNB["Unbound validating resolver (DaemonSet)"]
    end

    subgraph MailPool["K8s mail pool — tainted, hostNetwork, warmed IPs"]
        STAL_SHARDS["Stalwart shards (MX, IMAPS, POP3S, JMAP)"]
        KUMO_NODES["KumoMTA egress (NVMe spool)"]
    end

    subgraph DataHA["K8s data pool — operators"]
        PGB["PgBouncer"]
        PG_HA["PostgreSQL 18 HA (CloudNativePG)"]
        NATS_RAFT["NATS JetStream 3-node R=3"]
        VK_HA["Valkey HA"]
        MEILI_HA["Meilisearch"]
        SWFS_HA["SeaweedFS cluster"]
        R2_DR["Off-site object storage (WAL + cold tier)"]
    end

    CF_WAF --> API & MCP
    DNS_MX --> L4_LB --> STAL_SHARDS
    L4_LB --> SMTPD

    API & MCP & SMTPD & INBOX & DNSC & SCHED & WORKER --> CORE
    CORE --> PGB --> PG_HA
    CORE <--> VK_HA
    CORE --> CLAM_POOL
    CORE --> NATS_RAFT
    CORE --> SWFS_HA
    PG_HA -. "WAL archive (< 60s RPO)" .-> R2_DR

    NATS_RAFT --> WORKER --> KUMO_NODES
    KUMO_NODES -- "HMAC batched webhooks" --> WORKER
    KUMO_NODES --> UNB

    STAL_SHARDS -- "relay :2525 mTLS" --> SMTPD
    STAL_SHARDS --> INBOX --> MEILI_HA
    STAL_SHARDS --> CLAM_POOL
    STAL_SHARDS <--> SWFS_HA
    SWFS_HA -. "Async cold tiering" .-> R2_DR
```

---

### 3.1 Regions and disaster recovery

The topology above runs on **Hetzner Cloud in the `eu-central` network zone**, with Falkenstein, Nuremberg, and Helsinki as the three zones ([ADR-029](./docs/adr/ADR-029-hetzner-cloud-hosting.md)). A second provider holds an encrypted, continuously updated copy of PostgreSQL WAL, blobs, and OpenBao snapshots, plus a secondary MX (store-and-forward) and a few pre-warmed egress IPs. Loss of one location is absorbed without data loss. For the loss of the whole zone or the Hetzner account, the targets are RPO ≤ 15 min and RTO ≤ 4 h. Per-system backup methods, restore tests, and the rebuild procedure are in [docs/OPERATIONS.md §3](./docs/OPERATIONS.md#3-backup-restore--disaster-recovery) ([ADR-025](./docs/adr/ADR-025-backup-disaster-recovery-and-region-strategy.md)).

---

## 4. High-Performance Data-Path Engineering

### 4.1 Two-Tier Caching & Zero-DB Send Hot Path

Querying PostgreSQL on every send becomes a bottleneck past ~5,000 reqs/sec. `concord-core` removes PostgreSQL from its steady-state `SendMessage` hot path (the edge adapter adds one in-cluster hop of ~0.3–1 ms):

1. **L1 In-Process Memory Cache (`dgraph-io/ristretto` in Go, `< 500ns` lookup):**
   - Caches verified `api_credentials` (keyed by `key_prefix`), domain verification status (`active`), org `trust_tier`, and compiled template ASTs with a `60s` TTL.
   - **Instant Cluster-Wide Invalidation:** Whenever a key is revoked, a domain's DNS degrades, or a circuit breaker trips, `concord-core` publishes a tiny event on NATS core pub/sub (`cache.invalidate.<entity>.<id>`), evicting stale L1 entries across all Go pods in **`< 2ms`**.
2. **L2 Single-RTT Valkey Atomic Lua Gate (`< 1ms`):**
   - A single pre-loaded Valkey `EVALSHA` Lua script executes **four checks in one network round-trip**:
     1. `Idempotency-Key` check-and-set (`SET NX EX 86400`).
     2. Sliding-window credential & tenant rate-limit token consumption.
     3. Domain circuit-breaker open/closed flag check.
     4. Hot suppression-list Bloom/Hash lookup (`supp:hot:<org_id>`).
   - **Current state (ADR-031):** only rate limits are in Valkey so far. Each policy gate (MCP budget, probation, hourly rate, daily quota) runs its own atomic fixed-window script, so a send makes up to four round trips and fails closed within at most 4 × `CONCORD_VALKEY_TIMEOUT`. Fixed windows allow up to 2× a limit across a window boundary. Units consumed by an earlier gate are not returned when a later gate refuses. The combined sliding-window script above is the planned follow-up.
3. **Zero-Allocation Streaming & `sync.Pool` Buffers:**
   - MIME assembly, base64 encoding, and `SHA-256` hashing operate over pooled `64 KB` byte slices (`sync.Pool`) and `io.Pipe` streams. Even 100 concurrent `25 MB` attachment uploads use `< 25 MB` of Go heap with near-zero GC pause pressure (`GOGC` + `GOMEMLIMIT` tuned per container).

---

### 4.2 Zero-Message-Loss Intake: RAFT JetStream + ACID Outbox Fallback

To guarantee that **no accepted `202` message is ever lost**:

- **Primary Fast Path:** `concord-core` publishes to the 3-node **NATS JetStream** cluster with synchronous `R=3` disk quorum acknowledgment and `Nats-Msg-Id` deduplication (`2m` window).
- **Automatic Transactional Outbox Fallback:** If NATS quorum latency exceeds `150ms` or loses quorum, `concord-core` trips an internal circuit breaker and writes the message into PostgreSQL's `outbox_messages` table (`UNLOGGED` false, WAL-backed). A background relay drains `outbox_messages` (`FOR UPDATE SKIP LOCKED`) back into NATS with the same `Nats-Msg-Id` once quorum heals—achieving continuous intake availability and zero duplicates.

---

### 4.3 Write Coalescing & High-Throughput Database Tuning

High-volume marketing sends generate millions of delivery, deferral, open, and bounce events. Writing one `INSERT` per webhook would saturate PostgreSQL IOPS:

- **PostgreSQL `COPY` Micro-Batching (`50,000+ events/sec`):** the event writer (not built; ADR-010, addendum 2026-12-11) buffers `CONCORD_EVENTS` in memory per worker for up to `250ms` or `1,000` events, flushing via `pgx.CopyFrom` (binary PostgreSQL `COPY` protocol) into monthly partitioned `email_events` tables *before* sending `Ack` to NATS JetStream.
- **`PgBouncer` Transaction-Mode Compatibility with RLS:**
  - All Go services connect through **PgBouncer (`pool_mode = transaction`)**, multiplexing 10,000+ application coroutines onto ~150 physical PostgreSQL backend processes.
  - Because Concord exclusively uses `SET LOCAL app.current_org_id = '<uuid>'` inside explicit `BEGIN ... COMMIT` blocks (`db.WithTenantTx`), PostgreSQL automatically resets the setting on `COMMIT`/`ROLLBACK`—making RLS **100% safe** with transaction-mode connection pooling.
- **Index & Vacuum Discipline:**
  - Time-series `email_events` and `audit_logs` use `pg_partman` partitions + compact **BRIN indexes** on `event_time` + targeted B-Tree indexes on `(org_id, message_id)`. Old partitions drop instantly (`DROP TABLE`) with **zero `VACUUM` I/O spikes**.

---

### 4.4 Smart Deduplicated Virus Scanning Pipeline

Scanning identical marketing attachments repeatedly wastes CPU:

1. Streaming upload computes `SHA-256` + verifies **MIME magic bytes** and **archive expansion ratios** (`<= 100:1`, depth `<= 3`) on the fly in Go.
2. Before streaming bytes to `clamd`, Go checks Valkey for `scan:clean:<clamav_db_version>:<sha256>`.
3. On cache miss, bytes stream via TCP `INSTREAM` to the `clamd` pool; clean hashes are cached for `2h` keyed by the active `freshclam` signature version (so when a new virus definition arrives, previously cached hashes automatically re-verify on next upload).
4. Clean blobs land once in **SeaweedFS** (`<org_id>/<sha256[0:2]>/<sha256>`).

---

### 4.5 Fair-Share Multi-Tenant Queuing & Fencing Schedulers

- **Noisy-Neighbor Isolation:**
  - `CONCORD_TX` (`tx.instant.<org_id>`) is consumed by the transactional lane of `concord-worker`, which has its own concurrency slots and KumoMTA connection pools (`tx_pool`).
  - `CONCORD_MKT` (`mkt.batch.<org_id>.<campaign_id>`) uses a **Weighted Fair-Share Coordinator** in the marketing lane of `concord-worker`: each active `org_id` can occupy at most `N` concurrent worker slots, round-robining across tenants so a 5M-email enterprise blast progresses smoothly while a small business's 500-email newsletter finishes immediately alongside it.
- **Split-Brain-Proof Distributed Scheduler (`concord-scheduler`):**
  - Uses **fencing tokens** (`monotonic lease_epoch` in PostgreSQL + Valkey distributed lock) when claiming due `schedules` rows (`one_off`, `recipient_tz`, `cron`). If a scheduler pod stalls during a GC/network pause, its stale `lease_epoch` is rejected by downstream state transitions—preventing duplicate campaign fan-outs.
  - As built: `concord-scheduler` has no database. It polls `SchedulerService.ClaimDueSchedules`; the core bumps `lease_epoch` as it leases a row for two minutes and every later call (`ExecuteScheduleRun`, `RenewScheduleLease`, the completion) must name the epoch, which the store compares in the same statement that changes the row. A Valkey lock on the schedule is the first line, the epoch the authority. Runs send through `message.SendScheduled`, the normal send path, so policy applies at run time. Details: [OPERATIONS.md](./docs/OPERATIONS.md#scheduled-sends), [API.md §3a](./docs/API.md#3a-scheduled-sends).

---

### 4.6 Mailbox Sharding & KumoMTA Spool Resilience

- **Horizontal Stalwart Sharding:** Each custom domain is assigned a `shard_id` in `domains`. An edge L4/JMAP router (`HAProxy` / Go proxy) maps authenticated users (`info@domain1.com`) and inbound MX recipients to their assigned Stalwart shard, allowing linear scaling across tens of thousands of concurrent IMAP/POP3 sessions while all shards share the **SeaweedFS** object store.
- **KumoMTA NVMe Spool Absorption:** Every KumoMTA egress node mounts dedicated local NVMe storage for its RocksDB spool. If a major receiver (e.g., Yahoo or a corporate Exchange server) experiences a multi-hour outage or heavy `421` throttling, KumoMTA absorbs millions of deferred messages onto local NVMe with exponential backoff and adaptive `shaping.toml` concurrency reduction—keeping Go workers and NATS queues completely uncongested.

---

## 5. Fault-Tolerance, Backpressure & Graceful Degradation Matrix

Every external or internal failure mode has a deterministic, tested behavior—**never cascading crashes or silent drops**:

| Failure / Overload Scenario | System Behavior & Automatic Mitigation | Impact on Tenants |
| :--- | :--- | :--- |
| **Single Go Pod Crash / Deploy** | Kubernetes readiness probe removes pod; `SIGTERM` drains in-flight HTTP & NATS consumers (`30s` grace). | **Zero impact** |
| **NATS JetStream Quorum Degraded** | `concord-core` flips in `< 150ms` to PostgreSQL ACID `outbox_messages` table; background relay replays to NATS on recovery. | **Zero lost sends** (`p99` intake rises ~10ms during failover) |
| **PostgreSQL Primary Crash** | CloudNativePG promotes synchronous standby (`< 10s`); `PgBouncer` pauses & reconnects transactions; L1 cached sends continue via NATS. | Brief `< 10s` pause on console writes; cached transactional sends keep flowing |
| **Valkey Unavailable / Failover** | Rate-limit checks fail closed within `CONCORD_VALKEY_TIMEOUT` (`100ms`) per gate, and a per-pod breaker refuses at once after 5 failures, so sends get a retryable refusal and are never unbounded. The `ratelimit` check on `/readyz` is advisory (reported as `degraded`), so `concord-core` stays in service for every RPC that does not send. The driver talks to one address (no Sentinel/Cluster client, ADR-031): refusals last until `CONCORD_VALKEY_URL` reaches a writable primary again. A demoted primary at the same address answers `READONLY`, which also fails closed. | Sends refused (retryable) until the configured endpoint reaches a writable primary; reads and management RPCs unaffected |
| **ClamAV Pod Overloaded / Down** | Load balancer routes to healthy `clamd` replicas; if entire pool fails, **fail closed safely**: API returns `503 Retry-After: 5`, Inbound MX returns `451 4.3.0` temporary deferral (remote MTA retries automatically). | Zero unscanned malware ever enters storage or IP pools |
| **Meilisearch Node Restart / Reindex** | Inbound/outbound mail flow unaffected; `CONCORD_INDEX` buffers search documents in NATS JetStream (`7d` retention) until Meilisearch acks; IMAP search still works via Stalwart Tantivy. | Zero mail delay; search catches up automatically in seconds |
| **Gmail / M365 `421` Throttling Spike** | KumoMTA `shaping.toml` halves per-IP concurrency & rate for that ISP automatically, holding messages in NVMe spool. | Automatic reputation preservation; zero IP blocklisting |
| **Tenant API Key Compromised / Spam Burst** | Valkey 5-min sliding window detects bounce `> 4%`, complaint `> 0.08%`, or malware hit `>= 1` → trips circuit breaker + invalidates L1 cache across all pods in `< 2ms`. | Rogue tenant isolated instantly; other B2B tenants untouched |

---

## 6. Production B2B Subsystems

Beyond core SMTP/IMAP/POP3 transport, Concord ships the production subsystems external B2B customers rely on:

1. **Signed Customer Webhooks & Dead-Letter Replay (`internal/webhooks`):**
   - Delivers real-time tenant events (`email.delivered`, `email.bounced`, `email.complained`, `email.opened`, `email.clicked`, `email.inbound_parsed`, `domain.dns_degraded`) signed with `HMAC-SHA256` (`X-Concord-Signature: t=<ts>,v1=<sig>`).
   - Failed deliveries retry with exponential backoff (`10s → 1m → 10m → 1h → 6h`), move to a Dead-Letter Queue after `72h`, and support 1-click UI/API replay.
2. **Inbound Parse & JSON Webhook Router (`internal/inbound`):**
   - Businesses map address patterns (e.g., `reply+*@tickets.acme.com`) to HTTPS endpoints. Concord verifies `SPF`/`DKIM`/`DMARC`, runs ClamAV on attachments, strips quoted thread history, and POSTs structured JSON with short-lived pre-signed SeaweedFS attachment URLs.
3. **Developer Sandbox & Simulator Mode (`concord_test_*`):**
   - Requests authenticated with `concord_test_*` keys run the full validation, MJML/Liquid rendering, ClamAV scan, and Meilisearch sandbox indexing pipeline **without sending external SMTP**. Supports deterministic test recipients (`delivered@sandbox.concord.dev`, `bounce@sandbox.concord.dev`, `complaint@sandbox.concord.dev`, `defer@sandbox.concord.dev`) to test webhook handlers in CI.
4. **Automated `DMARC` (`rua`), `TLS-RPT` & Postmaster Intelligence:**
   - Dedicated inbound parser ingests daily gzipped DMARC XML reports and `TLS-RPT` JSON summaries alongside Google Postmaster Tools / Microsoft SNDS metrics—surfacing shadow senders and TLS failures per domain.
5. **Scanner-Safe Tracking & Unsubscribe (`RFC 8058` + Apple MPP Filtering):**
   - Custom tracking CNAMEs (`links.tenant.com`) get automatic ACME TLS. Security-gateway pre-clicks (`GET`) never trigger accidental unsubscribes (only signed `POST` or explicit human confirmation), and Apple Mail Privacy Protection / scanner bots are separated from genuine human opens/clicks.
6. **Shared Team Mailboxes, Sieve Rules & Privacy Body-Purge Retention:**
   - Supports multi-user shared inboxes (`support@`, `billing@`), RFC 5228 Sieve rules & loop-safe Out-of-Office replies, configurable transactional body/attachment TTL auto-purging (e.g., `24h` purge for OTPs/HIPAA/fintech), and `DELETE /v1/privacy/erase` GDPR erasure.

---

## 7. Multi-Tier Security, Cryptographic Hardening & Observability

> Full protocol rules, attack mitigations, OpenTelemetry tracing, and Prometheus alerting thresholds are specified in **[SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md)**.

1. **Database Kernel Isolation:** PostgreSQL 18 `FORCE ROW LEVEL SECURITY` on all tenant tables + separate DB roles (`concord_app` subject to RLS vs. `concord_migrator` for DDL only).
2. **Protocol & Cryptographic Rigor:**
   - **Dual DKIM (`2048-bit RSA` + `Ed25519`) with Header Oversigning** (`From:From:To:To:Subject:Subject:Date:Date`), **`ARC`** sealing on forwards, **`MTA-STS` + `TLS-RPT` + `DANE`**, **`BIMI`** validation, and strict **bare-`<LF>` rejection** across Stalwart & KumoMTA to block **SMTP Smuggling**.
   - **Envelope Key Encryption:** Per-domain DKIM keys, TOTP secrets, and webhook signing keys use unique per-row `256-bit DEK`s wrapped by rotatable `KEK`s in `AES-256-GCM` with `org_id || resource_id` bound as `AAD`.
3. **Content & Webmail Defense:** Outbound URL checks against **Spamhaus DBL / Safe Browsing** (plus public URL-shortener blocking in marketing streams), dual-path ClamAV + magic-byte + zip-bomb defense, and sandboxed zero-XSS `<iframe>` Webmail rendering with remote tracking-pixel blocking and Punycode homograph warnings.
4. **Cloudflare Perimeter Split:**
   - **Orange Cloud (WAF + Bot Fight + L7 Rate Limit):** `app`, `api`, `mcp`, `unsub`, `track`.
   - **Orange Cloud + Zero Trust Access (mTLS / SSO + Passkey MFA):** `ops` (Grafana, Tempo, Loki, Prometheus, internal cluster admin).
   - **Grey Cloud (DNS Only + Strict `FCrDNS`):** `mx1`, `mx2`, `smtp`, `imap`, `pop`, and `mta-*` egress IPs.
5. **Full-Stack Observability (`OTel` + Prometheus + Loki):**
   - W3C `traceparent` spans propagate end-to-end from `concord-core` → NATS JetStream → Go worker → KumoMTA spool metadata → async delivery/bounce webhook (**Grafana Tempo**).
   - PII-redacted structured `slog` JSON logs (**Loki**) + Prometheus SLO burn-rate alerts and 5-minute automated **DNSBL** (`Spamhaus`, `Barracuda`, `SpamCop`) IP watchdogs.

---

## 8. Reference Infrastructure Sizing Tiers

| Deployment Tier | Monthly Volume | Compute & Storage Topology |
| :--- | :--- | :--- |
| **Tier S — Launch B2B Cluster** | Up to **3M emails/mo** & **1,000 mailboxes** | **3× App/DB Nodes** across three zones (4 vCPU, 16 GB RAM, NVMe: Kubernetes control plane, Go services, Postgres+Standby, 3-node NATS, Valkey, Meili, ClamAV, SeaweedFS) + **2× Mail Nodes** (Stalwart + KumoMTA with 3 clean IPs: `probation`, `tx`, `mkt`). |
| **Tier M — Growth B2B Cluster** | **30M+ emails/mo** & **25,000 mailboxes** | **3× App/Queue/Search Nodes** (3-node NATS RAFT, CloudNativePG Postgres HA + PgBouncer, Valkey HA, 2× ClamAV) + **3× SeaweedFS Storage Nodes** (+ R2 cold tier) + **2× Stalwart Shards** + **3× KumoMTA Egress Nodes** (6–12 warmed IPs). |
| **Tier L — Hyperscale ESP** | **300M+ emails/mo** & **250,000+ mailboxes** | Auto-scaled Go Kubernetes fleet (HPA + KEDA), dedicated PostgreSQL NVMe cluster + read replicas, **ClickHouse** analytics cluster (`EventSink` drop-in), **10+ KumoMTA Egress Nodes** across subnet-diverse IP pools, **N+1 Stalwart Shards**, Reed-Solomon **SeaweedFS + R2** petabyte tier. |

On Hetzner ([ADR-029](./docs/adr/ADR-029-hetzner-cloud-hosting.md)): Tier S and Tier M nodes are Hetzner Cloud servers spread over Falkenstein, Nuremberg, and Helsinki, with dedicated-vCPU types for data and mail nodes. Egress IPs are Floating IPv4s. At Tier L the PostgreSQL and storage pools move to Hetzner dedicated servers joined to the same private network by vSwitch. Exact server types are parameters in `deploy/infra`, chosen from Hetzner's current catalogue.
