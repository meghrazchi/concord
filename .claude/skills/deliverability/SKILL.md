---
name: deliverability
description: Email deliverability and anti-spam rules for Concord — SPF/DKIM/DMARC alignment, DNS records, IP pools and warmup, bounce/complaint handling, unsubscribe compliance, content linting, and inbound spam filtering. Use when changing any send path, the policy engine, KumoMTA/Stalwart config, DNS automation, templates, or when the user asks why mail lands in spam or how to avoid it.
---

# Concord deliverability skill

The source of truth is `docs/DELIVERABILITY.md` and ADR-023. This skill is the enforcement checklist.

## 1. Any new or changed send path

- [ ] It ends in `concord-core` and passes **all** gates in `internal/core/policy` (no bypass flag, not even for "internal" mail).
- [ ] The stream is explicit (`transactional` or `marketing`) and routed to the correct IP pool (probation/tx/mkt/dedicated).
- [ ] Suppression is checked per recipient, and hard bounces and complaints are written back.
- [ ] Rejections map to correct enhanced status codes (RFC 3463) and stable reason codes.
- [ ] An e2e test asserts `dkim=pass`, `spf=pass`, and `dmarc=pass` on the received message.

## 2. Authentication & DNS

- DKIM `d=` equals the `From:` domain (aligned). Dual RSA-2048 + Ed25519, relaxed/relaxed, oversign `From`, `To`, `Subject`, `Date`, `Message-ID`.
- Return-path is `bounce.<customer domain>` (aligned SPF), with VERP-encoded local part.
- SPF stays ≤ 10 lookups after merge, with exactly one SPF record.
- DMARC must exist before `active`. Nudge the customer to `quarantine`/`reject` after 14 days of clean aggregate reports.
- Every egress IP: PTR ↔ A ↔ EHLO match. No shared EHLO names across pools.

## 3. Marketing-stream requirements

- `List-Unsubscribe: <https://unsub…/u/{token}>, <mailto:…>` + `List-Unsubscribe-Post: List-Unsubscribe=One-Click`. `POST` executes immediately; `GET` only shows confirmation (scanner-safe).
- Physical postal address in the footer, plus consent provenance stored per contact.
- Never send to purchased or unknown-provenance lists. Double opt-in for imports without provenance.
- Precedence: honor unsubscribes within seconds, across all of the tenant's lists.

## 4. Reputation guardrails (never relax without an ADR)

| Signal | Threshold | Automatic action |
| :--- | :--- | :--- |
| Hard bounce rate (domain, rolling) | > 4% | pause stream (circuit breaker) |
| Complaint rate | > 0.08% | pause marketing, notify admins |
| Gmail Postmaster spam rate | > 0.1% | alert; > 0.3% pause |
| Deferral ratio per ISP | > 15% for 10 min | shaping backs off; alert |
| DNSBL listing | any | drain IP from pool, page |
| Volume spike | > 5× 7-day baseline | hold batch for review |

## 5. Content

- `text/plain` alternative, HTML < 102 KB, no URL shorteners, link text domain == href domain, `alt` on images, no JS or forms.
- Tracking and click domains are the customer's own CNAME (`links.<domain>`).
- New templates get an Rspamd score in the sandbox: ≥ 5 blocks (probation), ≥ 3 warns.

## 6. Inbound

- Stalwart verifies SPF/DKIM/DMARC/ARC, enforces sender DMARC policy, and runs spam scoring + ClamAV (fail closed with `451`).
- Reject unknown recipients at `RCPT` (no backscatter). Forwarding uses ARC sealing.

## 7. Debugging "my mail goes to spam"

1. `domains.verify_dns` / `concordctl deliverability audit-dns --zone <domain>`.
2. Inspect the `Authentication-Results` of a seed-inbox copy (all three must pass and align).
3. Check pool and IP DNSBL status and Postmaster reputation for the domain.
4. Check the tenant's bounce and complaint trend plus breaker history.
5. Run the template through `templates.validate` for spam score and lint.
6. Check volume pattern (spiky vs. consistent) and warmup stage of the IP.
