# Runbooks

One runbook per alert or operational event. Every alert rule carries a `runbook_url` that points here; `scripts/check-observability.sh` fails a rule without one, a link to a missing runbook, and a runbook without the six sections below ([OPERATIONS.md](../OPERATIONS.md#alerts-slos-and-dashboards-as-code)).

> **Status:** these runbooks are written against the design. The `concordctl` commands and dashboard names are the specification for the tooling built in each phase. Each runbook must be exercised in a game day before launch ([PLAN.md §8](../../PLAN.md#8-production-readiness-checklist-launch-gate)), and corrected then.

## Conventions

- Every runbook has the same sections: **Symptoms**, **Impact**, **Immediate mitigation**, **Diagnosis**, **Fix**, **Verification**.
- Mitigate first. Diagnosis comes after customers are safe.
- Changes go through Git (revert a PR, change a value). `concordctl ops …` commands are for actions that must take effect in seconds; each one writes an audit log entry and needs the `sre` staff role.
- Never paste customer content, recipient addresses, or secrets into the incident channel. Use message IDs and organization IDs.

## Index

| Runbook | Severity | Trigger |
| :--- | :--- | :--- |
| [bootstrap.md](./bootstrap.md) | — | Day-0 manual steps and their owners |
| [ip-blocklisted.md](./ip-blocklisted.md) | P1 | An egress IP or platform domain is on a DNSBL |
| [dmarc-failure-spike.md](./dmarc-failure-spike.md) | P2 | DMARC reports show Concord's own IPs failing DMARC for a domain |
| [tenant-abuse.md](./tenant-abuse.md) | P1/P2 | Breaker trip, anomaly hold, external abuse report |
| [breaker-tripped.md](./breaker-tripped.md) | P2 | A reputation circuit breaker opened or an organization is held for review: diagnose, reset after remediation |
| [ip-warmup.md](./ip-warmup.md) | P3/P2 | Adding an egress IP, a stalled warmup, sends waiting on warmup caps |
| [core-degraded.md](./core-degraded.md) | P1 | Mail Core availability or latency SLO burn |
| [delivery-queue.md](./delivery-queue.md) | P1/P2 | Core errors from the worker, outbox give-ups, dead letters, slow handoff |
| [credential-invalidation.md](./credential-invalidation.md) | P2 | A core replica is not receiving credential or OAuth token cache invalidations, or revocations cannot be published |
| [workload-identity.md](./workload-identity.md) | P2 | The Mail Core refuses calls by workload identity (no or invalid token, caller not on the allow-list) or cannot read the cluster signing keys |
| [webhook-dispatch.md](./webhook-dispatch.md) | P2/P3 | Webhook deliveries failing inside Concord |
| [smtp-submission.md](./smtp-submission.md) | P1/P3 | SMTP submission 4xx, failing probe, AUTH spikes, connection caps, rejected PROXY headers |
| [mcp-degraded.md](./mcp-degraded.md) | P2 | Tool calls failing server-side, failing MCP probe |
| [dkim-rotation.md](./dkim-rotation.md) | P2/P3 | DKIM key rotation failing |
| [delegated-dkim.md](./delegated-dkim.md) | P2 | Publishing delegated DKIM keys to the platform `_dk` zone failing |
| [background-jobs.md](./background-jobs.md) | P2/P3 | Reputation, body purge or usage metering jobs failing |
| [billing-payments.md](./billing-payments.md) | P2/P3 | Billing webhooks failing or unmatched, payment grace check stalled, restricted surge, payment method drift, credit drift or reconciliation with Stripe, customer provisioning |
| [credits.md](./credits.md) | P1/P2/P3 | Credit ledger balance mismatch, staff credit entry without audit row, credit checks or expiry stalled, purchase in the wrong currency |
| [feedback-reports.md](./feedback-reports.md) | P3 | DMARC and TLS-RPT reports dropped |
| [unsubscribe-failing.md](./unsubscribe-failing.md) | P2 | One-click unsubscribe failing |
| [service-down.md](./service-down.md) | P1/P2 | A service down, unscraped, short of replicas or crash-looping |
| [monitoring-down.md](./monitoring-down.md) | P1 | Dead man's switch: alerting itself is down |
| [blob-store.md](./blob-store.md) | P1/P2 | Message content bucket unavailable, corrupt objects, configuration errors |
| [content-scorer.md](./content-scorer.md) | P2 | External spam scorer unavailable; probation mail refused |
| [search.md](./search.md) | P2/P3 | Mail search slow or failing, search indexing failing or backlogged |
| [postgres-failover.md](./postgres-failover.md) | P1/P2 | Failover, replication lag, disk pressure, restore |
| [nats-quorum.md](./nats-quorum.md) | P2 | JetStream quorum loss, outbox fallback active |
| [valkey-failover.md](./valkey-failover.md) | P2 | Failover, memory pressure, limiter in fallback mode |
| [kumomta-queue.md](./kumomta-queue.md) | P1/P2 | Queue growth, ISP deferrals, spool disk, node drain |
| [stalwart-mx.md](./stalwart-mx.md) | P1 | Inbound rejections, a mail node down, IMAP outage, restore, ARC key |
| [stalwart-queue.md](./stalwart-queue.md) | P2/P3 | Stalwart queue backlog, relay to `concord-smtp` failing |
| [stalwart-store.md](./stalwart-store.md) | P1/P2/P3 | Stalwart PostgreSQL or blob store errors, corruption, cache volume full |
| [stalwart-backup.md](./stalwart-backup.md) | P2/P3 | Stalwart database or blob backup stale, failing, or not restore-tested |
| [inbox-reconcile.md](./inbox-reconcile.md) | P2/P3 | concord-inbox reconciler stalled, failing, or holding back deletes; purged-organization cleanup stalled or failing |
| [inbox-hook.md](./inbox-hook.md) | P2/P3 | Inbound MTA hook deferring mail, route deliveries failing, reports retrying |
| [webmail-proxy.md](./webmail-proxy.md) | P2/P3 | Webmail JMAP proxy failing against Stalwart or the core, requests for other accounts |
| [scheduler.md](./scheduler.md) | P2/P3 | Scheduled sends starting late, scheduler unable to claim, stale leases, abandoned runs |
| [clamav-down.md](./clamav-down.md) | P2 | Scanner pool unhealthy, stale signatures |
| [dns-drift.md](./dns-drift.md) | P1/P2 | Platform record drift, mass domain degradation, DNSSEC/DANE failure |
| [cert-expiry.md](./cert-expiry.md) | P2 | Renewal failure, TLSA mismatch |
| [edge-certificates.md](./edge-certificates.md) | P2/P3 | Per-domain customer certificates: renewal expiring, orders failing, ACME rate limit, handshake errors |
| [keys-transit.md](./keys-transit.md) | P1/P2 | OpenBao Transit (the key encryption key) down, sealed or refusing the core |
| [key-compromise.md](./key-compromise.md) | P1 | DKIM key, KEK, API key, or CI credential compromise |
| [region-loss.md](./region-loss.md) | P1 | Primary region unavailable |
| [deploy-rollback.md](./deploy-rollback.md) | P1/P2 | Failed canary, bad migration |
| [postmortem-template.md](./postmortem-template.md) | — | Template for the review after every P1 and repeated P2 |

Drill results are committed to `drills/` as `YYYY-MM-DD-<name>.md`.
