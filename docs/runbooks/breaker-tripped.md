# Runbook: Reputation Circuit Breaker Tripped or Volume Hold

**Severity:** P2 (P1 when several organizations trip at once or a review hold blocks transactional mail) · **Trigger:** `concord_reputation_breaker_transitions_total{to="open"}` increases, a `circuit_breaker.*.tripped` audit entry, a tenant asking why sends fail with `SENDING_PAUSED`

How the breakers work: [DELIVERABILITY.md §4.7](../DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector).

## Symptoms

- Sends fail with `429 SENDING_PAUSED` (SMTP `451 4.7.1`), with `breaker_scope` and `breaker_cause` in the problem document.
- The tenant received a `sending.paused` webhook.
- `GET /v1/reputation` (or the MCP tool `deliverability.health`) for the organization shows a breaker `open`, or the `volume` breaker open with `review_required`.
- Many trips across organizations at the same time: suspect the platform (an IP listed, a KumoMTA misclassification, a bad deploy of the bounce classifier), not the tenants.

## Impact

The tripped organization stream or domain stream (or, for a volume hold, the whole organization) cannot send. Other tenants are protected; that is the point. An automatic trip resumes by itself at a reduced rate after its cool-down (1 h, doubling per trip, at most 24 h). A third trip within 7 days and every volume hold wait for an operator.

## Immediate mitigation

1. Do nothing to the breaker until you know why it tripped. It is protecting shared IP reputation.
2. If several organizations tripped within minutes, check `ip-blocklisted.md` and the bounce reasons KumoMTA reports for the pool first; a platform problem can make every tenant look bad.
3. For phishing, malware or a compromised account, follow [tenant-abuse.md](./tenant-abuse.md) and suspend the organization instead.

## Diagnosis

1. Read the breaker: `GET /v1/reputation` with a support credential for the organization, or the organization's audit log (`circuit_breaker.<scope>.tripped`). Note `cause`, `trips`, the windows' counts and `cooldown_until`.
2. `hard_bounce_rate`: an old or bought list, or a typo-heavy signup form. Check the bounce reasons (unknown user vs policy or block).
3. `complaint_rate`: unexpected mail, missing unsubscribe, a changed sending pattern.
4. `volume_spike`: compare this hour's volume with the 7-day baseline. A planned launch or migration is a false positive; a stolen credential or a list import is not.
5. Logs: `reputation breaker transition` carries organization, scope, stream, domain ID, cause and states (no addresses).

## Fix

| Finding | Action |
| :--- | :--- |
| First or second automatic trip, cause understood | Let the cool-down run; the tenant fixes the list or content. Half-open then sends at most 100 recipients an hour and closes after 200 clean outcomes |
| Third trip (`review_required`) and the tenant has remediated | `concord-core reputation reset -org <org_id> -scope organization -stream <stream>` (or `-scope domain -domain <domain_id> -stream <stream>`) |
| Legitimate volume spike (planned launch) | `concord-core reputation reset -org <org_id> -scope volume -exempt 24h`; the detector stays off for the exemption so the baseline catches up |
| Platform cause (classifier bug, listed IP) | Fix the platform first, then reset each affected organization and record the incident |
| Abuse | Keep paused and follow [tenant-abuse.md](./tenant-abuse.md) |

`concord-core reputation reset` is a one-shot command of the `concord-core` image, like `concord-core migrate`: run it as a Job with the Mail Core's environment (the same Valkey and database secrets), from a reviewed change, never from a tenant credential. Every reset is audited as `circuit_breaker.<scope>.reset` and sends `sending.resumed`. Tell the tenant what happened and what they changed.

## Verification

- `GET /v1/reputation` shows the breaker `closed` (or `half_open` and recovering).
- The tenant's sends are accepted; `concord_reputation_breaker_transitions_total{to="open"}` stops increasing for the organization's scope.
- Bounce and complaint rates stay under the warn thresholds for the next 24 h.
