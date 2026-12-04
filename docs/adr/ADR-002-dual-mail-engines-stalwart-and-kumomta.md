# ADR-002: Split Mail Engines — Stalwart (Mailboxes/Inbound) + KumoMTA (Outbound)

- **Status:** Accepted
- **Date:** 2026-12-04
- **Amended by:** ADR-015 (all outbound submission, including Stalwart-originated mail, is relayed through `concord-smtp` → `concord-core` policy before reaching KumoMTA)

## Context

Concord must provide both full standards-compliant business mailboxes (`IMAPS 993`, `POP3S 995`, `JMAP 443`, `Inbound MX 25`) and massive-throughput outbound delivery for both instant transactional mail and million-recipient marketing blasts without mutual interference.

## Decision

Split the mail protocol tier into two specialized Rust engines:

1. **Stalwart Mail Server** for Inbound MX (`25`), `SPF`/`DKIM`/`DMARC`/`ARC` + spam filtering, `IMAPS` (`993`), `POP3S` (`995`), and `JMAP` (`443`), backed by PostgreSQL and SeaweedFS S3.
2. **KumoMTA** (Apache 2.0) for all outbound SMTP delivery, multi-tier Virtual MTA IP pools, adaptive per-ISP traffic shaping, and signed bounce/delivery webhooks.

## Alternatives Considered

- **Single Engine Only (Stalwart Alone):** Simpler for small deployments, but lacks KumoMTA's specialized ESP-grade multi-tier Virtual MTA Lua policies and fine-grained per-ISP adaptive throttling under heavy multi-business marketing blasts.
- **Postfix + Dovecot + Rspamd:** Battle-tested C daemons, but requires stitching together 5+ services and lacks free open-source native S3/SeaweedFS mailbox storage in Dovecot Community.
- **Custom SMTP/IMAP Server in Go:** Implementing full IMAP4rev2, POP3, JMAP, and ISP queue shaping from scratch carries years of RFC edge-case risk.

## Consequences

- **Positive:** Outbound marketing spikes never degrade IMAP/POP3/Webmail latency; KumoMTA scales horizontally under permissive Apache 2.0 licensing; Stalwart gives native S3 storage plus fast JMAP for the mobile Webmail UI.
- **Negative / Mitigations:** Two mail configs to maintain; mitigated via automated Go provisioning clients (`internal/stalwart` and `internal/kumo`) and Helm charts reconciled by Argo CD (ADR-017).
