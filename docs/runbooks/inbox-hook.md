# Runbook: Inbound MTA Hook (Stalwart → concord-inbox)

**Severity:** P2/P3 · **Alerts:** `ConcordInboxHookTempfailing`, `ConcordInboxRouteDeliveriesFailing`, `ConcordInboxReportsRetrying`

Stalwart calls `POST /v1/inbox/mta-hook` on `concord-inbox` at DATA for every inbound message. The hook scans with ClamAV, resolves each recipient with the Mail Core, posts inbound-route events to customer webhooks, forwards DMARC and TLS reports to the core, and removes unknown recipients. Any hook failure answers `451 4.3.0` (Stalwart `tempfail-on-error`), so the sender retries and no mail is accepted unscanned.

Stalwart 0.11.x does not call the hook at RCPT. Unknown addresses are rejected at RCPT by Stalwart's directory, except on domains with inbound routes, whose catch-all sink accepts them; the hook removes them at DATA, and refuses the message `550 5.1.1` when no recipient is known.

## Symptoms

- Senders see `451 4.3.0 Temporary failure` and inbound mail arrives late.
- Inbound route webhooks stop arriving at customers.
- DMARC or TLS-RPT data stops updating in the API.

## Impact

Deferred mail is retried by senders for hours to days: delay, not loss. Route events are retried with the message (the event ID is stable, so customers deduplicate). Reports are retried the same way.

## Immediate mitigation

1. Find the reason: `sum by (reason) (rate(concord_inbox_hook_verdicts_total{verdict="tempfail"}[5m]))`.
2. `scan_error`: ClamAV is down or slow → [clamav-down.md](./clamav-down.md). Do not turn scanning off.
3. `resolve_error` or `report_retry`: the core is unreachable or rejects the token → [core-degraded.md](./core-degraded.md); check `/readyz` on `concord-inbox`.
4. `route_failed` or `attachment_error`: a route delivery or the attachment bucket is failing → [blob-store.md](./blob-store.md).
5. `ConcordInboxRouteDeliveriesFailing` alone: egress from `concord-inbox` is broken (DNS, network policy, proxy), not one customer. Customer endpoints answering errors count as `rejected` and do not alert.

## Diagnosis

- Hook requests that fail authentication answer `401` and appear in Stalwart's logs as hook errors: compare `CONCORD_INBOX_HOOK_SECRET` (and `_PREVIOUS` during rotation) with Stalwart's `session.hook.*.auth.secret`.
- `concord-inbox` logs carry redacted recipients (a hash of the local part plus the domain), route IDs and outcomes, never message content.
- Route URL `blocked`: the route points at a private or non-HTTPS address; this is the SSRF guard working, a customer configuration issue.
- Hook timeouts: Stalwart's hook timeout (30s) must exceed `CONCORD_CLAMD_TIMEOUT` plus `CONCORD_INBOX_ROUTE_TIMEOUT`.

## Fix

- Restore the failing dependency; deferred mail flows on the senders' next retry.
- Secret mismatch: set the new secret as `CONCORD_INBOX_HOOK_SECRET`, the old one as `CONCORD_INBOX_HOOK_SECRET_PREVIOUS`, roll `concord-inbox`, then update Stalwart, then drop the previous secret.

## Verification

- Tempfail share below 1% for 15 minutes.
- A test message to a route address reaches the receiver; a test DMARC report appears in the API.
- Stalwart's queue of deferred inbound sessions is draining.
