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

## Addendum 2026-12-08: the s3 blob driver as built

The Mail Core's `ports.BlobStore` now has an S3 driver (`CONCORD_BLOB_DRIVER=s3`, `internal/core/blob/s3`) for SeaweedFS (`weed server -s3`), AWS S3, Cloudflare R2 and MinIO. It departs from the decision above in two ways.

1. **Keys are hashed, not content-addressed.** Objects are stored at `<org_id>/<hex(sha256(key))[0:2]>/<hex(sha256(key))>`, where `key` is the caller's blob key (the message ID for raw MIME), not the SHA-256 of the content. Content addressing deduplicates only identical plaintext, and every object is encrypted client-side under a fresh data key (point 2), so identical messages never produce identical objects; addressing by content would also need a reference count before the purge job could delete anything. The organization prefix keeps per-tenant scoping and lets an erasure remove one prefix; the hashed key keeps the two-character fan-out and reveals nothing beyond the organization ID. Attachment deduplication, if it is built, will be a separate store with its own reference counting.
2. **Client-side envelope encryption.** Content is sealed before upload with AES-256-GCM under a per-object data key wrapped by the key manager with associated data `org_id || key` (ADR-011 §5, `internal/core/blob/envelope`), in 64 KiB chunks so reads stream. Server-side encryption (`CONCORD_S3_SSE`) may be requested in addition. This removes the storage provider from the trust boundary (THREAT_MODEL T24) and makes a moved or altered object fail to open.

Client: `github.com/aws/aws-sdk-go-v2/service/s3` with a custom endpoint and path-style addressing, chosen over minio-go because it was already in the module graph (through the coverage tool), covers IRSA and every AWS credential source without extra code, and is maintained by AWS; trailing checksums are disabled (`WhenRequired`) because several S3-compatible servers reject `aws-chunked` uploads, and the envelope already authenticates every byte. Immutability uses a HEAD check plus a conditional PUT (`If-None-Match: *`), which SeaweedFS 4.57 (the pinned test and dev image) honors, as do AWS S3, R2 and MinIO. A random per-PUT token in the object metadata lets a retried PUT recognize its own earlier write. Put buffers the sealed object (bounded by the 25 MiB message limit) because nothing may be stored when the input fails or is too large; Get streams.
