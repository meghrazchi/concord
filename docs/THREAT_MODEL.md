# Threat Model

> Decisions: [ADR-003](./adr/ADR-003-multi-tenant-b2b-isolation-postgres-rls.md) · [ADR-011](./adr/ADR-011-email-security-protocols-and-content-defense.md) · [ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md) · [ADR-014](./adr/ADR-014-mcp-and-llm-tool-calling-gateway.md) · [ADR-018](./adr/ADR-018-container-images-and-supply-chain-security.md) · [ADR-022](./adr/ADR-022-zero-trust-runtime-security.md) · [ADR-026](./adr/ADR-026-platform-admin-plane-and-abuse-desk.md) · Controls in detail: [SECURITY_AND_OBSERVABILITY.md](../SECURITY_AND_OBSERVABILITY.md)

This document lists what Concord protects, who attacks it, and which control answers each threat. It is reviewed at the end of every phase, before the penetration test, and whenever a new external surface is added. A threat without a test in the last column is a gap to close.

## 1. Assets

| # | Asset | Why it matters |
| :--- | :--- | :--- |
| A1 | Customer mail content, mailboxes, contacts | Confidential; personal data |
| A2 | Sending reputation (IPs, platform domains, customer domains) | Shared by all tenants; slow to rebuild |
| A3 | DKIM private keys and KEKs | Allow forging mail as a customer |
| A4 | Credentials (API/SMTP/MCP keys, sessions, mailbox passwords) | Access to A1 and the ability to send |
| A5 | Tenant isolation | One tenant must never read or send as another |
| A6 | Availability of sending and receiving | Customers' business mail |
| A7 | Build and deploy pipeline | Controls everything above |

## 2. Actors

| Actor | Capability |
| :--- | :--- |
| Anonymous internet attacker | Reaches API, SMTP, MX, IMAP, MCP, console, tracking and unsubscribe endpoints |
| Malicious tenant | Valid account; wants to spam, phish, reach other tenants, or exhaust resources |
| Compromised tenant credential | A leaked key or a phished user |
| Malicious email sender | Controls the full content of inbound mail read by users **and by AI agents** |
| AI agent acting on injected instructions | Holds a valid MCP token; follows text it read in an email |
| Compromised dependency or CI action | Code execution in build or runtime |
| Insider (staff) | Console and, in an emergency, infrastructure access |
| Hosting or network provider | Sees traffic outside our encryption; controls hardware |

## 3. Trust boundaries

```mermaid
flowchart LR
    I["Internet"] -->|"B1: edge (WAF, TLS)"| AD["Adapters<br/>api · mcp · smtp · edge"]
    I -->|"B2: port 25"| MX["Stalwart MX"]
    AD -->|"B3: mTLS + per-RPC allow-list"| CORE["Mail Core"]
    MX --> INB["concord-inbox"] --> CORE
    CORE -->|"B4: RLS, tenant transaction"| DATA[("PostgreSQL · blobs")]
    CORE --> Q["NATS"] --> W["Workers"] -->|"B5: egress"| K["KumoMTA"] --> I
    ST["Staff"] -->|"B6: Zero Trust + grants"| ADM["Admin BFF"] --> CORE
    CI["GitHub Actions"] -->|"B7: signed images, GitOps"| CL["Cluster"]
```

Adapters hold no database credentials. Compromising one yields the RPCs that adapter is allowed to call, with the principals it can authenticate, and nothing more.

## 4. Threats and controls (STRIDE by boundary)

| ID | Threat | Category | Controls | Verified by |
| :--- | :--- | :--- | :--- | :--- |
| T1 | Read or modify another tenant's data through any API | Information disclosure, elevation | Principal from authenticated context only; RLS forced on every tenant table; tenant-scoped search tokens; blob keys prefixed by organization | Cross-tenant suite on SQL, RPC, REST, SMTP, MCP, search, blobs (100% denial) |
| T2 | Send mail as another tenant's domain | Spoofing | Envelope and header `From` must be a verified domain of the caller's organization; DKIM `d=` alignment gate | Policy tests; e2e spoof attempts |
| T3 | Forge mail by stealing DKIM keys | Spoofing | Envelope encryption with per-record DEK and AAD; keys decrypted only in Mail Core memory (queue workers name the message and never see a key); 90-day rotation; emergency rotation runbook | Crypto package tests (≥ 95% coverage); rotation e2e |
| T4 | SMTP smuggling, header or CRLF injection | Tampering | Bare `LF`/`CR` rejected on every SMTP surface; API fields with control characters rejected; reserved headers stripped | Fuzzing of SMTP framing and MIME; protocol-attack e2e |
| T5 | Credential stuffing and brute force (API, SMTP AUTH, IMAP, console) | Spoofing | Argon2id; lockouts per key and source; WAF rate limits; console: login limited per client address and per account (failures included) through the shared rate limiter, which fails closed; second-factor attempts limited per user; one generic `UNAUTHENTICATED` for unknown addresses, wrong passwords and malformed input, with the same Argon2id work for unknown addresses; TOTP (RFC 6238, ±1 step, replay refused by the last accepted step, secret sealed by the KeyManager) with hashed single-use recovery codes; passkeys planned; anomaly detection on new ASN or geography | `internal/core/identity` lockout tests on the manual clock (per account, per address, window end), generic-failure, TOTP vector, replay and recovery-code tests; lockout canary alerts |
| T6 | Leaked API key in a public repository | Spoofing | Structured prefixes registered with secret scanning for automatic revocation; scopes, domain binding, `allowed_from`; rate limits | Revocation propagation test (< 1 s) |
| T7 | Platform used to send spam or phishing | Abuse of A2 | Probation tier and pool, 11 pre-send gates, content and URL checks, breakers, anomaly holds, manual signup review until GA | Policy tests with mutation testing; seed-inbox tests; abuse game day |
| T8 | **Prompt injection through email content** makes an agent exfiltrate mail or send messages | Elevation, disclosure | Email returned as plain `untrusted_content` with an explicit marker; send tools take explicit recipients only; per-token send budget; no bulk-send tool; mailbox bindings; confirmation prompt above 10 recipients; every call audited | Tool tests with injection corpus; budget exhaustion e2e |
| T9 | Over-broad or stolen MCP token | Elevation | OAuth 2.1 with PKCE; scopes chosen by the user at consent; short-lived access tokens; refresh rotation with reuse detection; tools outside scope are hidden | MCP conformance and scope tests |
| T10 | Malware or archive bombs through attachments (inbound and outbound) | Tampering, denial of service | ClamAV on both paths, magic-byte checks, nesting, member, and ratio limits; fail closed | EICAR, disguised executable, and zip-bomb e2e |
| T11 | Stored XSS or tracking through HTML mail in webmail | Tampering, disclosure | Allowlist sanitizer; sandboxed iframe without scripts; strict CSP; remote images blocked, then proxied | Sanitizer tests with an XSS corpus; CSP check in CI |
| T12 | SSRF through customer-supplied URLs (webhooks, inbound routes, BIMI, image proxy, DNS provider endpoints) | Elevation | Resolve-then-connect with a public-address allowlist check on the connected IP; no redirects to private ranges; egress policy denies cluster and metadata addresses for those pods | SSRF test suite (DNS rebinding, redirects, IPv6-mapped addresses) |
| T13 | Unsubscribe or tracking link abuse (mass unsubscribing others, open redirect) | Tampering | Signed, per-recipient tokens; `POST` required to unsubscribe; click redirects only to URLs signed at send time | Token forgery and open-redirect tests |
| T14 | Resource exhaustion by a tenant (noisy neighbour) or the internet (DoS) | Denial of service | Per-credential, per-organization, per-domain limits; fair-share queues; streaming with backpressure; connection limits on SMTP and MX; WAF for HTTP | Noisy-neighbour test; k6 and SMTP load tests |
| T15 | Compromised adapter pod | Elevation | No database credentials; per-RPC SPIFFE allow-list in mesh and in core; read-only root filesystem, no shell, dropped capabilities; exec alerts (Tetragon) | Boundary tests (`PermissionDenied` outside allow-list); Kyverno policy tests |
| T16 | Supply-chain compromise (dependency, action, base image) | Tampering | Actions and images pinned by digest; `govulncheck`, dependency review; minimal permissions and OIDC in CI; signed images with provenance; admission verifies signature and source workflow | zizmor and Scorecard in CI; Kyverno `verifyImages` test with an unsigned image |
| T17 | Malicious or mistaken change reaches production | Tampering | Protected `main`, required review and CODEOWNERS, merge queue, signed commits; GitOps only; production approval; canary analysis | Repository settings managed as code and audited |
| T18 | Insider reads customer mail | Disclosure | No direct database access; time-boxed, reason-bound grants visible to the tenant; break-glass needs two approvers and pages the team | Staff isolation tests; quarterly access review |
| T19 | Actions cannot be attributed after the fact | Repudiation | Append-only `audit_logs` (insert and select only), retained 24 months, surviving organization deletion; staff and agent actions typed separately | Audit coverage test: every mutating RPC writes a row |
| T20 | Secrets or personal data leak through logs, traces, or metrics | Disclosure | Redacting `slog` handler; `sloglint` rules; no bodies, subjects, or full addresses in telemetry | Log-scan test in e2e that plants markers and asserts they never appear |
| T21 | Interception of mail in transit to or from other providers | Disclosure | TLS 1.3 where offered; MTA-STS and DANE enforced outbound when published; MTA-STS, DANE, and TLS-RPT published inbound | `auth-records` job; TLS-RPT alerts |
| T22 | DNS hijack or drift of platform or customer records | Spoofing, tampering | DNSSEC; registrar lock; DNS as code with drift correction; customer-domain verification every 6 h through the validating recursive resolver (authoritative-only queries are planned, so a poisoned or stale recursive cache can still mislead a check); scoped provider tokens | `dns.yml` preview and audit; drift alert |
| T23 | Loss or ransom of data | Denial of service | Off-site, versioned, object-locked backups written with a write-only role; scheduled restore tests | Backup verification alerts; DR drills |
| T24 | Hosting provider reads disks or memory | Disclosure | Disk encryption on all nodes; WireGuard between nodes; mesh mTLS; secrets envelope-encrypted. Memory access by the provider is **accepted risk** | Node configuration policy |
| T25 | Loss of the root of trust (seal OpenBao, key shares) | Denial of service | 3-of-5 shares with distributed holders; snapshots; quarterly unseal drill ([ADR-028](./adr/ADR-028-self-managed-infrastructure.md)) | Drill record |
| T26 | Forged or replayed service calls: a caller other than `concord-worker` drives `DeliveryService` or `DeliveryEventService`, a tampered queue entry targets another tenant's message, or a forged MTA report changes another tenant's recipients | Spoofing, elevation, tampering | Both service-only RPCs sit behind one service interceptor (`rpc.ServiceAuthenticator`) that accepts only `CONCORD_WORKER_TOKEN` (≥ 32 bytes, SHA-256 then constant-time compare); tenant keys never authenticate there, and each handler re-checks the service principal (`DeliveryService` also requires it to be `concord-worker`); the token is refused empty and never logged. `DeliveryEventService` takes the organization, message and recipient of every result from the signed VERP return path alone (`CONCORD_VERP_SECRETS`), so even a holder of the token cannot attribute a report to a message it did not send, and results are idempotent by event key. The worker's KumoMTA log hook needs its own secret (`CONCORD_KUMO_HOOK_SECRET`), distinct from the worker token. Delivery is idempotent per recipient (only queued or deferred recipients are attempted), so a replayed or duplicated entry does not resend to a recipient with a recorded outcome, and the queue's ack wait exceeds the call timeout so an entry is not redelivered while its call runs (the call timeout is capped at 5 minutes, and the core serves `DeliveryService` with a write deadline beyond that cap, so its server timeouts do not cut the call short); outcomes are recorded even after the caller has gone, so a canceled call does not lead to a second send; entries carry identifiers only, and the worker dead-letters entries whose subject and body disagree on the organization. Production NATS requires authenticated connections; mesh mTLS and the per-RPC SPIFFE allow-list (T15) narrow it further | `internal/core/rpc` delivery and delivery-event tests (tenant key, wrong token, prefix of the token, another service rejected); `internal/core/app` test that both RPCs share the token; `internal/ops/kumoevents` hook-secret tests; worker malformed-entry and duplicate tests |
| T27 | Console session and identity abuse: session fixation or theft, cross-site requests riding the session cookie, account enumeration through sign-up, reset or login answers, guessed or replayed e-mailed tokens, a member acting in another organization or above their role, the identity tables read through a tenant connection | Spoofing, elevation, information disclosure | Opaque 256-bit session, verification, reset, second-step and invitation tokens with kind prefixes; only their SHA-256 is stored and parsed strictly; verification, reset and second-step tokens are single use and short lived (24 h, 30 min, 5 min), consumed atomically; sessions have idle (12 h) and absolute (7 d) expiry, are re-issued on login (a presented session is ended), on TOTP changes and on password change or reset (every session of the user ends). The console cookie is `__Host-`, HttpOnly, Secure, SameSite=Lax; unsafe console requests need the console Origin (or `Sec-Fetch-Site: same-origin`) and an HMAC CSRF token of the session; no CORS. Sign-up, resend and reset answer the same for every address, and mail links carry tokens in the URL fragment. Roles map to the same scopes as API keys (one permission matrix); non-members get `NOT_FOUND`, a role may only manage roles at or below it, only owners touch owners, the last owner cannot be removed. Users, sessions and tokens are platform tables reachable only by `concord_identity` (not `concord_app`), memberships and invitations sit under tenant RLS, identity events are append-only. `IdentityService` accepts only `CONCORD_CONSOLE_TOKEN`, separate from the worker token. Identity mail is sent as the platform organization through the normal send path and policy, and never contains a password | `internal/core/identity` token parser fuzzing, isolation (A cannot act on B), role-matrix, session lifetime and rotation tests; `internal/httpapi` console CSRF, Origin, cookie-attribute, fixation and generic-response tests; `internal/core/rpc` console-token tests; postgres role-separation integration test |

## 5. Accepted risks

| Risk | Reason for accepting |
| :--- | :--- |
| Mail is readable by the receiving provider and, without MTA-STS/DANE on their side, can be downgraded in transit | Inherent to email; end-to-end encryption (S/MIME, PGP) is a possible later feature |
| Mailbox content is not encrypted with per-user keys; operators with break-glass access could read it | Required for search, spam filtering, and webhooks; mitigated by audit and access controls (T18) |
| A full regional cold start needs three people | Chosen over a cloud KMS dependency (ADR-028) |
| Up to 15 minutes of accepted-but-undelivered mail may be delayed or duplicated after a region loss | Cost of active-active is not justified for v1 (ADR-025) |
| `DeliveryService` and `DeliveryEventService` trust one shared service token (`CONCORD_WORKER_TOKEN`), not a per-workload identity, until the in-core SPIFFE allow-list exists (ADR-022) | The token only lets a caller retry delivery of messages that already passed policy (it cannot create or alter mail) and report results for VERP return paths the core signed; rotation is a Secret change and a rolling restart of core and worker |
| Console login lockout counts every attempt for an address, so anyone can lock an account for 15 minutes by failing its login | The window is short and per address; the alternative (counting only failures) needs a check-then-consume limiter operation. Users can still reset the password, and per-address limits stop the attacker's own throughput |
| AI agents can still be misled into drafting wrong replies | Drafts are not sent without a person; sends are budgeted and audited (T8) |

## 6. Review triggers

Update this document in the same pull request when a change adds: a new public endpoint or port, a new place where customer-supplied URLs or HTML are processed, a new agent tool with `write` or `send` risk, a new external service, or a new class of stored secret.
