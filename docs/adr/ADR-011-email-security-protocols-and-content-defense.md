# ADR-011: Comprehensive Email Protocol Security & Content Defense

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Modern email platforms face advanced protocol-layer exploits (SMTP smuggling, DKIM replay/header injection, alias-forwarding DMARC breakage, TLS downgrade MITM, security-scanner false unsubscribes) alongside content-layer threats (disguised malware, URL-shortener phishing, tracking pixels, and Webmail XSS).

## Decision

Adopt defense-in-depth across protocol, cryptographic, and content layers (detailed in [SECURITY_AND_OBSERVABILITY.md](../../SECURITY_AND_OBSERVABILITY.md)):

1. **Dual DKIM (`2048-bit RSA` + `Ed25519`) with Mandatory Header Oversigning** (`From:From:To:To:Subject:Subject:Date:Date`) + `90–180d` Cloudflare CNAME rotation.
2. **Forward-Safe `ARC` Sealing**, hosted **`MTA-STS` (`/.well-known/mta-sts.txt`)**, **`TLS-RPT`**, **`DANE` (`TLSA`)**, **`BIMI`** readiness, and automated **`DMARC` (`rua`) XML ingestion**.
3. **SMTP Smuggling & CRLF Hardening:** Reject bare `<LF>` / `<CR>` framing across Stalwart, KumoMTA, and `concord-core`; enforce strict cross-tenant `MAIL FROM` and `From:` domain ownership.
4. **Scanner-Safe Compliance & Webmail Zero-XSS Sandbox:** Execute `RFC 8058` One-Click Unsubscribe strictly on signed `POST` (rendering a human confirmation button on `GET` so enterprise security scanners never mass-unsubscribe recipients); render Webmail HTML in a CSP-locked `sandbox=""` `<iframe>` blocking remote tracking pixels by default; block public URL shorteners and Spamhaus DBL/PhishTank URLs on outbound marketing streams.
5. **Envelope Encryption with Bound `AAD`:** Wrap per-record `256-bit DEK`s under rotatable `KEK`s via `AES-256-GCM` binding `org_id || resource_id` as Additional Authenticated Data.

## Consequences

- **Positive:** Eliminates entire classes of protocol spoofing, replay, and scanner-triggered opt-out bugs while giving B2B brands enterprise deliverability trust.
- **Negative / Mitigations:** Slightly larger outbound headers from Dual RSA+Ed25519 DKIM (~400 extra bytes); negligible impact on bandwidth with full backward and forward compatibility.
