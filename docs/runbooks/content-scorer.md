# Runbook: Content Spam Scorer Unavailable

**Severity:** P2 · **Alert:** `ConcordContentScorerUnavailable`

How content checks work: [DELIVERABILITY.md §3](../DELIVERABILITY.md) (gate `spam_score`, Rspamd).

## Symptoms

- `concord_content_spam_verdicts_total{verdict="unavailable"}` is a large share of the scorer's verdicts.
- Probation tenants' sends fail with `UNAVAILABLE` (retryable); established tenants get the `spam_score_unavailable` warning.
- The Rspamd driver fails fast for 30 s after 5 consecutive failures (its circuit breaker), so a short outage shows as a burst.

## Impact

Probation mail is refused until Rspamd answers again (the gate fails closed). Established tenants keep sending on the built-in lint alone, without the external score.

## Immediate mitigation

1. Check the Rspamd pods and `CONCORD_RSPAMD_URL` reachability from the core.
2. A deploy of Rspamd or of its rules in the last hour: roll it back.
3. Do not turn the scorer off to let probation mail through without a decision from the abuse desk; probation exists to stop unknown senders.

## Diagnosis

1. Rspamd latency against `CONCORD_RSPAMD_TIMEOUT` (2 s): slow answers count as failures.
2. Large messages: a scorer size limit lower than the message limit gives `MESSAGE_TOO_LARGE`, not `unavailable`.
3. Compare with `concord_content_lint_verdicts_total`: the built-in lint keeps working.

## Fix

| Finding | Action |
| :--- | :--- |
| Rspamd down or overloaded | Restore or scale it through Git |
| Timeout too tight for normal load | Raise `CONCORD_RSPAMD_TIMEOUT` through values in Git |
| Network policy blocks the core | Fix the policy through Git |

## Verification

- `verdict="unavailable"` returns to near zero for 15 minutes and probation sends are accepted.
