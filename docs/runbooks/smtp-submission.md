# Runbook: SMTP Submission Degraded

**Severity:** P1 (probe or SLO page) / P3 (auth or connection pressure) · **Alerts:** `ConcordSMTPSubmissionBurn`, `ConcordProbeSMTPFailing`, `ConcordSMTPAuthFailureSpike`, `ConcordSMTPConnectionsRejected`

Service behaviour: [SMTP.md](../SMTP.md).

## Symptoms

- `concord_smtp_messages_total{code_class="4xx"}` rising against `2xx`: messages end with `451 4.3.0` (core unavailable or internal error) or `452 4.7.1` (tenant limits).
- The synthetic probe of `smtp.concord.example:587` (banner and STARTTLS) fails.
- `concord_smtp_auth_total{result=~"failure|locked"}` spikes: credential stuffing or a customer with a revoked key retrying.
- `concord_smtp_connections_rejected_total` rising: connections refused at the global or per-IP cap (`421 4.7.0`).

## Impact

Customers that send through SMTP get temporary failures and retry from their side; mail is delayed, not lost. A failing probe means the listener or its TLS is down for everyone.

## Immediate mitigation

1. Probe failing: check the `concord-smtp` pods ([service-down.md](./service-down.md)) and the certificate ([cert-expiry.md](./cert-expiry.md)).
2. 4xx from `451 4.3.0`: the core is the cause; follow [core-degraded.md](./core-degraded.md).
3. 4xx from `452 4.7.1` only: tenant limits are working; no platform action (the SLO counts them until smtpd labels the cause).
4. Auth spike from a few addresses: block them at the edge through the Cilium policy in Git. Locked keys unlock by themselves.
5. Connection caps hit by legitimate load: raise the replica count (HPA) before the caps.

## Diagnosis

1. Split by `code_class`; read the core's `SendMessage` errors in the same window.
2. `concord_smtp_sessions_active` against the caps; `concord_smtp_data_duration_seconds` for slow transactions.
3. Logs of `concord-smtp`: auth results carry the key ID, never the secret.

## Fix

| Finding | Action |
| :--- | :--- |
| Core unavailable | Fix the core; SMTP recovers with it |
| Listener or TLS broken | Roll back the deploy or renew the certificate |
| Credential stuffing | Block at the edge, tell the owner of a targeted key to rotate it |
| Capacity | Scale `concord-smtp`; change caps only through values in Git |

## Verification

- `code_class="2xx"` dominates again and the burn alert resolves.
- The synthetic probe passes twice in a row.
