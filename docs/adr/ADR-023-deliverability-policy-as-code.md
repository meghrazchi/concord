# ADR-023: Deliverability & Anti-Spam Policy-as-Code ("Never Land in Spam")

- **Status:** Accepted
- **Date:** 2026-12-04
- **Extends:** ADR-008, ADR-011

## Context

Inbox placement depends on authentication (SPF/DKIM/DMARC alignment), infrastructure hygiene (FCrDNS, TLS, IP reputation), sender behavior (bounce and complaint rates, volume consistency), and content. Gmail, Yahoo, and Microsoft (Outlook.com) now **require** SPF + DKIM + DMARC, aligned From, one-click unsubscribe for bulk mail, and a spam rate below 0.3% (target < 0.1%) for senders above 5,000 messages a day. Manual operator diligence does not scale. These rules must be machine-enforced at every layer.

## Decision

Encode deliverability as **policy-as-code** in `internal/core/policy` (Go), evaluated on every message by the Mail Core, plus continuous automated verification:

1. **Pre-send gates (blocking):**
   - The sending domain is `active` with SPF pass, DKIM published, and DMARC present (`p=none` allowed only during onboarding with automated graduation reminders). The `From:` domain must align with the DKIM `d=` domain.
   - Recipient address syntax and MX existence (cached), plus global and tenant suppression lookups. Role accounts (`abuse@`, `postmaster@`) are blocked on the marketing stream.
   - Marketing stream: `List-Unsubscribe` + `List-Unsubscribe-Post: List-Unsubscribe=One-Click` are mandatory, the physical address footer is present, and consent provenance (opt-in source and timestamp) is required for each list import.
   - **Content lint:** HTML must have a plain-text alternative, a text-to-image ratio guard, no URL shorteners, no mismatched link text vs. href domain, size < 102 KB HTML (Gmail clipping), and no `javascript:` or forms. An **Rspamd** content score is computed in the sandbox for probation tenants: a score ≥ 5 blocks, ≥ 3 warns.
2. **Reputation controls (automatic):** 4-tier IP pools (ADR-008), automated per-IP warmup schedules (daily caps grow ~1.5–2× when bounce < 2% and complaints < 0.05%), per-ISP shaping, and circuit breakers on bounce > 4% or complaints > 0.08%.
3. **Abuse prevention:** new tenants start in `probation` (low daily quota, manual KYC signals: business domain age via RDAP, payment verification). An anomaly detector flags volume spikes > 5× the 7-day baseline and new-domain sends, and holds suspicious batches for review.
4. **Continuous verification (CI + runtime):** `deliverability.yml` checks DNSBLs every 30 min, audits authentication records, and runs a **seed-list placement test** (seed mailboxes at Gmail/Outlook/Yahoo/iCloud read via IMAP, then parse `Authentication-Results` and the Inbox vs. Spam folder). Any regression fails the deploy gate.
5. **Inbound protection:** Stalwart's built-in spam filter (Rspamd-compatible rules, Bayes, DNSBL, SPF/DKIM/DMARC/ARC verdicts) plus ClamAV, with per-tenant quarantine and user-trainable "Report spam" feedback.

## Alternatives Considered

- **Operator runbooks only:** Too error-prone at multi-tenant scale.
- **Third-party placement SaaS only (GlockApps etc.):** Useful, and optional as a supplement, but self-hosted seed mailboxes keep the check free, private, and automatable.

## Consequences

- **Positive:** Bulk-sender requirements are met by construction, abusive tenants are contained automatically, and regressions are caught before they hurt reputation.
- **Negative / Mitigations:** Strict gates can frustrate legitimate new senders, mitigated by clear, actionable error messages (from the core and the `domains.verify_dns` MCP tool) and a self-serve graduation path.
