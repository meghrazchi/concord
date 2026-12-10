# Runbook: SMTP Submission Degraded

**Severity:** P1 (probe, SLO page or PROXY headers rejected) / P3 (auth, connection, PROXY header or mailbox relay pressure) · **Alerts:** `ConcordSMTPSubmissionBurn`, `ConcordProbeSMTPFailing`, `ConcordSMTPProxyHeadersRejected`, `ConcordSMTPAuthFailureSpike`, `ConcordSMTPConnectionsRejected`, `ConcordSMTPProxyHeaderFailures`, `ConcordSMTPRelayClientsRefused`, `ConcordSMTPRelayMessagesFailing`

Service behaviour: [SMTP.md](../SMTP.md).

## Symptoms

- `concord_smtp_messages_total{code_class="4xx"}` rising against `2xx`: messages end with `451 4.3.0` (core unavailable or internal error) or `452 4.7.1` (tenant limits).
- The synthetic probe of `smtp.concord.example:587` (banner and STARTTLS) fails.
- `concord_smtp_auth_total{result=~"failure|locked"}` spikes: credential stuffing or a customer with a revoked key retrying.
- `concord_smtp_connections_rejected_total` rising: connections refused at the global or per-IP cap (`421 4.7.0`).
- `concord_smtp_proxy_headers_total{result=~"missing|invalid|timeout|overload"}` rising (only with `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` set, [SMTP.md](../SMTP.md) §8): connections from the load balancer are closed without a reply before any banner. Clients see a dropped connection, not an SMTP code.
- `concord_smtp_relay_connections_total{outcome!="accepted"}` rising (only with `CONCORD_SMTP_RELAY_ADDR` set, [SMTP.md](../SMTP.md) §9): a client of the mailbox relay is refused in the TLS handshake (`no_certificate`, `untrusted_certificate`, `identity_not_allowed`).
- `concord_smtp_relay_messages_total{outcome=~"deferred|rejected"}` dominating: Stalwart's relayed mailbox mail is refused by the core (`rejected`: the sender or From address is not allowed, policy) or cannot be accepted now (`deferred`: core unavailable, limits, suspended organization).

## Impact

Customers that send through SMTP get temporary failures and retry from their side; mail is delayed, not lost. A failing probe means the listener or its TLS is down for everyone. `ConcordSMTPProxyHeadersRejected` means the same: the balancer and the listener disagree about the PROXY protocol, and most submissions are refused.

## Immediate mitigation

1. Probe failing: check the `concord-smtp` pods ([service-down.md](./service-down.md)) and the certificate ([cert-expiry.md](./cert-expiry.md)).
2. 4xx from `451 4.3.0`: the core is the cause; follow [core-degraded.md](./core-degraded.md).
3. 4xx from `452 4.7.1` only: tenant limits are working; no platform action (the SLO counts them until smtpd labels the cause).
4. Auth spike from a few addresses: block them at the edge through the Cilium policy in Git. Locked keys unlock by themselves.
5. Connection caps hit by legitimate load: raise the replica count (HPA) before the caps.
6. PROXY headers rejected (`missing` dominates): the balancer stopped sending the header, or `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` was set before the balancer was switched. Revert the last change to the balancer services (`deploy/infra`) or to the variable (`deploy/gitops`) so both sides agree again; never widen the trusted CIDRs to make the alert stop.
7. `invalid` dominates: something other than the balancer now connects from a trusted address, or the balancer sends a family the listener refuses (not TCP over IPv4/IPv6). Check the trusted CIDRs hold only the balancer's private `/32`.
8. `timeout` or `overload`: headers arrive late or too many are pending at once. Look at the balancer's health and the pods' CPU; scale `concord-smtp` if `overload` follows load.
9. Relay clients refused: Stalwart's client certificate expired, was issued by another CA, or its identity is not in `CONCORD_SMTP_RELAY_ALLOWED_CLIENTS` (`relay.allowedClients`). Mailbox mail queues in Stalwart and is retried; fix the certificate or the allow-list in Git. Never add an identity you cannot account for, and never disable the client-certificate requirement.
10. Relayed mail deferred: the core is the cause (see 2) unless only one organization is affected (suspended or limited). `rejected` is a per-message answer to the mailbox user (From not allowed, policy): no platform action.

## Diagnosis

1. Split by `code_class`; read the core's `SendMessage` errors in the same window.
2. `concord_smtp_sessions_active` against the caps; `concord_smtp_data_duration_seconds` for slow transactions.
3. Logs of `concord-smtp`: auth results carry the key ID, never the secret.
4. `sum by (result) (rate(concord_smtp_proxy_headers_total[5m]))` on the SMTP dashboard ("PROXY protocol" row). Rejections are logged at debug level without any address; raise the log level of one pod briefly if the result alone does not explain them.
5. Compare the time the rejections started with the last change to the balancer services in `deploy/infra` and to `CONCORD_SMTP_PROXY_*` in `deploy/gitops`.
6. `sum by (outcome) (rate(concord_smtp_relay_connections_total[5m]))` and `sum by (outcome) (rate(concord_smtp_relay_messages_total[5m]))` show which stage fails. A burst of `no_certificate` from an address that is not a Stalwart pod is something else probing the relay port: check the relay NetworkPolicy (`relay.allowedFrom`).

## Fix

| Finding | Action |
| :--- | :--- |
| Core unavailable | Fix the core; SMTP recovers with it |
| Listener or TLS broken | Roll back the deploy or renew the certificate |
| Credential stuffing | Block at the edge, tell the owner of a targeted key to rotate it |
| Capacity | Scale `concord-smtp`; change caps only through values in Git |
| Balancer and listener disagree on the PROXY protocol | Enable the PROXY protocol on the 465 and 587 services and set `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` in the same change (SMTP.md §8) |
| Relay client refused | Renew or reissue Stalwart's client certificate from the internal CA, or correct `relay.allowedClients` in Git |
| Unexpected peer in the trusted range | Narrow the CIDRs to the balancer's `/32`; treat it as a possible spoofing attempt (THREAT_MODEL T39) |

## Verification

- `code_class="2xx"` dominates again and the burn alert resolves.
- The synthetic probe passes twice in a row.
- `concord_smtp_proxy_headers_total` shows only `proxied` and `local`, and the PROXY alerts resolve.
- `concord_smtp_relay_connections_total` grows only with `outcome="accepted"` and Stalwart's outbound queue drains.
