# ADR-005: SeaweedFS Content-Addressed Storage & Dual-Path ClamAV Virus Scanning

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Concord stores millions of small `.eml` payloads and user attachments while protecting both inbox users (inbound malware) and Concord's outbound IP reputation (preventing compromised B2B accounts from distributing malware).

## Decision

1. Store all raw `.eml` files and attachments in **SeaweedFS** via its S3-compatible API (`weed server -s3` single binary at launch → distributed erasure-coded cluster with optional **Cloudflare R2** cold tiering), keyed by `<org_id>/<sha256[0:2]>/<sha256>`.
2. Enforce **mandatory streaming malware inspection** on *both* inbound MX and outbound API/SMTP attachment paths using:
   - Go MIME magic-byte inspection & executable/extension mismatch blocking.
   - Bounded archive depth & compression-ratio checks (`zip-bomb` protection).
   - **ClamAV (`clamd` TCP `INSTREAM`)** kept updated hourly by `freshclam`.

## Alternatives Considered

- **Local Filesystem (`Maildir`):** Exhausts OS inodes at millions of small files and complicates multi-node failover.
- **MinIO:** Changed licensing/admin features over time and is less optimized for billions of tiny 10 KB `.eml` files than SeaweedFS's Haystack volume architecture.
- **Inbound-Only Antivirus:** Leaves outbound sending IPs exposed if a B2B customer's API key is compromised to send malicious attachments.

## Consequences

- **Positive:** `O(1)` disk seeks at billion-file scale; automatic per-tenant attachment deduplication (`SHA-256`); fail-closed malware protection for both users and sending IP reputation.
- **Negative / Mitigations:** `clamd` signature database requires ~1–1.2 GB RAM; mitigated by running a shared stateless `clamd` TCP service scaled independently of Go pods.
