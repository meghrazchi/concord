# Service Levels & Support (Draft)

> **Status:** draft for commercial and legal review. The numbers are derived from the internal SLOs in [SECURITY_AND_OBSERVABILITY.md Part IV](../SECURITY_AND_OBSERVABILITY.md#part-iv-service-level-objectives-slos-as-code), which are deliberately stricter than what is promised here. Related: [OPERATIONS.md](./OPERATIONS.md).

## 1. Availability commitments

Measured per calendar month from the synthetic canaries and server-side metrics, and published on the status page.

| Service | Internal SLO | Customer commitment |
| :--- | :--- | :--- |
| Send API (`POST /v1/send/*`) | 99.95% | 99.9% |
| SMTP submission (465/587) | 99.95% | 99.9% |
| Inbound mail acceptance (MX) | 99.99% | 99.9% |
| Mailbox access (IMAP, webmail) | 99.9% | 99.5% |
| MCP and tool calling | 99.9% | 99.5% |
| Console, DNS verification, webhooks dispatch | 99.9% | Best effort |

**What counts as downtime:** the service returns errors caused by Concord, or does not respond, for more than one minute as seen by the external canaries.

**What does not count:** scheduled maintenance announced 72 hours ahead (rare; zero-downtime is the norm); rejections that are policy decisions (suppression, quota, paused sending, unverified domain); deferrals or rejections by receiving mail providers; problems in the customer's DNS, network, or client; suspension under the Acceptable Use Policy; a declared regional disaster, for which the recovery targets below apply.

Concord does **not** promise inbox placement or delivery times at third-party providers. It does promise that every message it accepts is authenticated, queued durably, and attempted according to the published retry schedule (up to 72 hours).

## 2. Data durability and recovery

| Commitment | Target |
| :--- | :--- |
| Accepted messages lost | None within a region (synchronous replication and outbox) |
| Regional disaster: maximum data loss | 15 minutes |
| Regional disaster: time to restore service | 4 hours (inbound mail is queued, not bounced, meanwhile) |

## 3. Service credits

| Monthly availability of an affected service | Credit on that month's fee |
| :--- | :--- |
| Below the commitment but ≥ 99.0% | 10% |
| < 99.0% and ≥ 95.0% | 25% |
| < 95.0% | 50% |

Credits are requested within 30 days, applied to the next invoice, and capped at 50% of the monthly fee. They are the sole remedy for missed availability.

## 4. Support

| Severity | Example | First response (paid plans) | Hours |
| :--- | :--- | :--- | :--- |
| Urgent | Cannot send or receive at all | 1 hour | 24×7 |
| High | A feature is failing; sending is paused and you believe it is an error | 4 hours | Business hours |
| Normal | Questions, configuration help | 1 business day | Business hours |

- Channels: the console help form and `support@`. Enterprise plans add a shared channel and a named contact.
- Free plans: community support, best effort.
- Abuse and security reports are handled separately: `abuse@` (acknowledged within 1 business day, 1 hour for phishing and malware) and the process in [SECURITY.md](../SECURITY.md).

## 5. Communication

- Incidents are posted on the status page within 15 minutes of detection and updated every 30 minutes for major incidents.
- A written incident review is published within 5 working days for any incident that breaks a commitment.
- Events that affect one customer only (a paused stream, a degraded domain) are sent to that customer's admins by email, webhook, and console banner.
