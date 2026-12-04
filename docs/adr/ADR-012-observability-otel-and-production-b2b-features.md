# ADR-012: End-to-End OpenTelemetry Observability & Real-World B2B Subsystems

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Debugging asynchronous email delivery across HTTP gateways, NATS queues, workers, and outbound MTAs is opaque without distributed correlation, while logging raw email subjects/bodies violates customer privacy. Furthermore, production B2B customers require webhooks, inbound email-to-JSON parsing, CI sandboxes, and GDPR retention controls to adopt an email platform.

## Decision

1. **End-to-End OpenTelemetry (`OTel`) + PII-Redacted `slog`:**
   - Propagate W3C `traceparent` across `concord-core` → NATS headers → Go workers → KumoMTA spool metadata (`X-Concord-Trace-ID`) → async bounce/delivery webhooks into **Grafana Tempo**.
   - Emit structured `slog` JSON logs to **Loki** strictly redacting `Subject`, bodies, Liquid variables, and local-parts while indexing `message_id`, `org_id`, `domain_id`, `smtp_code`, and `enhanced_code`.
   - Enforce **Prometheus** SLO burn-rate alerts and 5-minute automated **DNSBL** (`Spamhaus`, `Barracuda`, `SpamCop`) IP watchdogs with automatic KumoMTA IP pool draining.
2. **First-Class B2B Production Subsystems:**
   - **Signed Customer Webhooks (`HMAC-SHA256`)** with exponential retries, `72h` Dead-Letter Queue, and 1-click replay.
   - **Inbound Parse Router** converting `reply+*@domain` emails into sanitized, ClamAV-scanned JSON webhooks.
   - **`concord_test_*` Sandbox Simulator** with magic test recipients (`bounce@sandbox.concord.dev`, `complaint@sandbox.concord.dev`, `defer@sandbox.concord.dev`).
   - **Apple MPP / Bot Open Filtering**, **Shared Team Mailboxes & Sieve**, and configurable **Transactional Body-Purge TTLs + GDPR Erasure**.

## Consequences

- **Positive:** Single-click root-cause visibility from API call to remote ISP `250 OK` without exposing PII in logs; complete feature parity with Tier-1 B2B email providers.
- **Negative / Mitigations:** High-volume trace volume on million-recipient campaigns; mitigated by `100%` tail-sampling on errors/bounces/slow traces (`> 1s`) and `1–5%` head-sampling on healthy bulk marketing deliveries.
