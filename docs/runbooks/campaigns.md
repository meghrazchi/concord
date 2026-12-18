# Runbook: Campaigns (fan-out in the Mail Core)

**Severity:** P2/P3 · **Alerts:** `ConcordCampaignStartLagHigh`, `ConcordCampaignPausedByBackpressure`, `ConcordCampaignFailed`

A campaign sends one marketing message to each contact of an audience. Its send time is a one-off schedule: `concord-scheduler` claims it with a fencing token and the core fans the campaign out in batches of 100 contacts, each through the normal send path (suppression, consent, compliance and the `send:mkt` budget all apply). Progress and the position in the audience are stored with the campaign, so a crash, a pause or a lost lease resumes where it stopped and never sends a contact twice (the idempotency key is `cmp-<campaign>-<contact>`).

## Symptoms

- A customer says a campaign did not start, stopped half-way or shows `failed` or `paused`.
- `concord_core_campaign_start_lag_seconds` grows; `concord_core_campaign_runs_total{result="paused"}` or `{result="failed"}` increases.
- `GET /v1/campaigns/{id}` shows the `status` and a `failure_reason` code.

## Impact

A late start delays marketing mail by the same amount. A `paused` campaign has sent part of its audience and waits for a person; a `failed` one will not continue by itself. Transactional mail is not affected: marketing runs on its own fair-share lane and the transactional lane yields to no one.

## Immediate mitigation

1. **Start lag:** this is the scheduler's lag, see [scheduler.md](./scheduler.md).
2. **Paused, `failure_reason` `QUOTA_EXCEEDED`, `RATE_LIMITED` or `SENDING_PAUSED`:** the send path pushed back. The quota resets daily; a rate limit clears by itself; `SENDING_PAUSED` means the organization or domain was paused (compliance, reputation or billing): do not resume until that is resolved ([deliverability-incident.md](./deliverability-incident.md)). Then `POST /v1/campaigns/{id}/resume` continues from the stored position.
3. **Failed:** read `failure_reason`. `TEMPLATE_NOT_FOUND` or `TEMPLATE_INVALID` (unpublished or broken template), `DOMAIN_NOT_VERIFIED` or `DOMAIN_NOT_ALIGNED`, `CONTENT_REJECTED`, `COMPLIANCE_MISSING`, `SPAM_SCORE_TOO_HIGH` and `MALWARE_DETECTED` are campaign-wide refusals: five in a row stop the campaign. `NOT_FOUND` means the audience was deleted. `UNAVAILABLE` after the run was given up means the send path stayed down ([core-degraded.md](./core-degraded.md)). A failed campaign cannot be resumed, and a new campaign to the same audience mails everyone again (its idempotency keys differ), so the customer first builds an audience of the contacts the failed one did not reach.

## Diagnosis

- `sum by (outcome) (rate(concord_core_campaign_recipients_total[5m]))` (`sent`, `suppressed`, `skipped`) shows progress; `histogram_quantile(0.95, sum by (le) (rate(concord_core_campaign_batch_seconds_bucket[10m])))` shows the batch time (a slow batch is a slow send path).
- Counts on the campaign: `suppressed` are unsubscribed, bounced, complained or suppressed addresses; `skipped` are contacts pending confirmation.
- Logs carry campaign and schedule IDs and reason codes, never addresses, names or content.

## Fix

- Never edit `campaigns` or `campaign_recipients` rows by hand: pause, resume and cancel through the API keep the schedule's fencing token and the stored position consistent.
- To stop a campaign that is misbehaving, `POST /v1/campaigns/{id}/cancel`: it stops before the next batch and messages already accepted are not recalled.

## Verification

- `concord_core_campaign_runs_total{result="completed"}` rises for the resumed campaign and `GET /v1/campaigns/{id}` shows `completed` with `counts.total` equal to the audience size at the time.
- No new `ConcordCampaignFailed` for an hour.
