# ADR-015: Go Transactional SMTP Submission Service (`concord-smtp`)

- **Status:** Accepted
- **Date:** 2026-12-04
- **Amends:** ADR-002 (Stalwart no longer delivers outbound mail directly)

## Context

Many applications (legacy apps, CMSs, monitoring tools, printers) can only send email via SMTP. Mailbox users sending from Apple Mail or the webmail also produce outbound mail. If any of these paths reach KumoMTA without passing the Mail Core's policy pipeline, an attacker with stolen mailbox credentials can spam from Concord's IPs.

## Decision

1. Build **`concord-smtp`** in Go on **`github.com/emersion/go-smtp`**, listening on:
   - `465` (implicit TLS) and `587` (STARTTLS required) for **API-key SMTP auth** (`AUTH PLAIN` with a `concord_smtp_*` key) and **mailbox-user auth**.
   - `2525` internal, mTLS only: Stalwart's outbound relay ("next hop"), so webmail/JMAP `EmailSubmission` and IMAP-client sends pass the same policy.
2. `concord-smtp` is a **thin streaming adapter**. It enforces TLS ≥ 1.2, rejects bare `<LF>`/`<CR>` (SMTP smuggling), caps message size, and streams `DATA` (never buffering whole messages in memory) to `concord-core.SubmitMessage` over a client-streaming ConnectRPC call. The core makes every policy decision (sender-domain ownership, suppression, quota, trust tier, malware scan) and returns a final SMTP reply code (`250`, `451 4.7.1`, `550 5.7.1` …).
3. **Per-connection protections:** login rate limits with exponential lockout in Valkey, `MAIL FROM`/`From:` alignment enforced against the key's `allowed_from`, a maximum of 50 RCPT per transaction for transactional keys, and an `X-Concord-Stream: transactional` default.

## Alternatives Considered

- **Stalwart or KumoMTA as the submission server:** Both can authenticate, but policy would then live in Lua/TOML hooks outside the Mail Core, duplicating suppression and quota logic.
- **Postfix with a policy daemon:** Proven, but adds a C daemon plus a custom policy protocol, two config languages, and weaker streaming integration.

## Consequences

- **Positive:** Every outbound byte (API, SMTP, webmail, MCP) passes one policy engine. The server is a small, fuzzable Go binary (~15 MB RSS idle), and SMTP replies carry precise enhanced status codes from the core.
- **Negative / Mitigations:** We own an SMTP server surface. This is mitigated by go-smtp's maturity, native Go fuzz tests on the DATA/command parser, `swaks`-based conformance tests in CI, and keeping MX (port 25) on Stalwart rather than reimplementing it.
