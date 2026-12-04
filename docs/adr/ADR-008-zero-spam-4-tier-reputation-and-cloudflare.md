# ADR-008: 4-Tier Anti-Spam Reputation Pools, Circuit Breakers & Cloudflare Perimeter

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extended by:** ADR-016 (multi-provider DNS automation) and ADR-023 (deliverability policy-as-code)

## Context

Operating a B2B email platform where external businesses send both transactional and marketing mail creates severe spam-reputation risk: one abusive signup or uncleaned marketing list can trigger Gmail/Microsoft IP blocks if traffic shares a single outbound IP pool, and misconfiguring Cloudflare HTTP proxying can break raw mail ports.

## Decision

1. Enforce **4-Tier KumoMTA Outbound IP Pool Isolation**: `probation_pool` (new signups), `tx_pool` (verified transactional), `mkt_pool` (verified marketing), and `ded_<org>_pool` (dedicated enterprise IPs with automated 30-day warmup).
2. Enforce **Automated 5-Minute Circuit Breakers** in Valkey (`> 4.0%` hard bounce or `> 0.08%` spam complaint pauses a domain's marketing stream automatically), instant `5xx`/FBL suppression, and mandatory **`RFC 8058` One-Click Unsubscribe** headers on all marketing mail.
3. Split **Cloudflare Edge Routing** strictly:
   - **Orange Cloud (WAF + CDN):** `app`, `api`, `mcp`, `unsub`, `track`, and `ops` (protected by **Cloudflare Zero Trust Access**).
   - **Grey Cloud (DNS Only + Matching `PTR`/FCrDNS):** `mx1` (`25`), `smtp` (`465`/`587`), `imap` (`993`), `pop` (`995`), and `mta-*` egress IPs, plus **Cloudflare DNS API** for automated CNAME-delegated DKIM rotation.

## Consequences

- **Positive:** Transactional OTPs are completely insulated from marketing reputation fluctuations; new unverified B2B signups cannot poison core IP pools; zero-downtime DKIM key rotation.
- **Negative / Mitigations:** Requires maintaining at least 3+ clean dedicated IPv4 addresses in production (`probation`, `tx`, `mkt`); budgeted explicitly in infrastructure sizing.
