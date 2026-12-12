# Runbook: Edge Customer Certificates

**Severity:** P2/P3 · **Alerts:** `ConcordEdgeCertificateExpiringSoon`, `ConcordEdgeCertificateOrdersFailing`, `ConcordEdgeAcmeRateLimited`, `ConcordEdgeHandshakeErrors`

The edge obtains, renews and serves the TLS certificate of every verified customer host (`mta-sts.`, `links.`, `autoconfig.` and `autodiscover.<domain>`) with ACME HTTP-01. Before every order it asks the Mail Core (`CertificateService`), which confirms the exact host, the verified domain and CNAME, the active organization and the enabled purpose; the core stores the certificate with its private key sealed by the key manager ([ADR-022 addendum](../adr/ADR-022-zero-trust-runtime-security.md), [OPERATIONS.md "Edge certificates"](../OPERATIONS.md#edge-certificates), [DNS.md](../DNS.md)). The metrics carry no host or domain: find the host in the edge log (`certificate order failed`, with `kind` and `class`) and in the domain's view in the admin console.

Metrics: `concord_edge_certificate_orders_total{kind, outcome, reason}`, `concord_edge_acme_rate_limited_total`, `concord_edge_certificate_handshakes_total{result}`, `concord_edge_certificates_expiring_soon` (edge) and `concord_certificate_decisions_total{result, refusal}`, `concord_certificate_orders_total{outcome, failure}` (core).

## Symptoms

- `ConcordEdgeCertificateExpiringSoon`: a certificate within 14 days of expiry is still in the work list; renewal started 30 days before expiry and has failed since.
- `ConcordEdgeCertificateOrdersFailing`: more orders fail than succeed over an hour. A single customer who removed a CNAME fails alone and does not fire this.
- `ConcordEdgeAcmeRateLimited`: the ACME server answered with a rate limit.
- `ConcordEdgeHandshakeErrors`: handshakes for customer hosts end in `result="error"` (the core or the store is unreachable); refused names are internet noise and do not count.
- A customer reports a certificate warning on `links.<domain>` or a missing MTA-STS policy.

## Impact

- A new host gets no certificate: tracking cannot be switched on for the domain (`tracking_certificate_ready` stays false) and links already sent on it fail TLS, MTA-STS is not published for it, mail clients cannot auto-configure.
- An expired certificate fails TLS for that host only: MTA-STS-enforcing senders then defer mail to that domain (the policy stays valid for its `max_age`, so the exposure grows with it).
- Hosts with a valid certificate keep serving. The edge keeps its in-memory cache and the core is the source of truth, so a core outage does not drop served hosts.

## Immediate mitigation

1. Nothing needs doing within 14 days of expiry for an isolated host: renewal retries with backoff (5 minutes up to 24 hours).
2. If a certificate is within 3 days of expiry and renewal still fails, fix the cause below first. As a last resort for one host, set the cert-manager path from [OPERATIONS.md](../OPERATIONS.md#edge-certificates): add the host to `edge.hosts.*` in the chart values (PR) so cert-manager issues it, and the host is served from the ingress instead.
3. For a mass failure (`ConcordEdgeCertificateOrdersFailing`), do not restart the edge: restarts do not help and each retry spends ACME rate limit.

## Diagnosis

1. `kubectl -n concord logs deploy/concord-api-edge | grep "certificate order failed"`: the `class` is one of `challenge_failed`, `acme_rate_limited`, `acme_unavailable`, `other`.
2. `challenge_failed`: the ACME server could not fetch `http://<host>/.well-known/acme-challenge/<token>`. Check that the host's CNAME still points at the platform (the domain view shows the check), that the Traefik route `concord-api-edge-acme-challenge` exists on the plain-HTTP entry point, and that a request for that path reaches the edge (it answers 404 for a token it did not order and for any host the core refuses). A customer who removed their CNAME is expected: the core stops wanting the host at the next reconcile, and the certificate is removed.
3. `acme_rate_limited`: see the next section. `concord_edge_acme_rate_limited_total` rising confirms it.
4. `acme_unavailable`: the ACME server answered 5xx or timed out. Check the edge's egress (`NetworkPolicy` `acmeEgress`, the NAT range) and the CA's status page.
5. `other` or `store_refused` reasons: read the core log (`concord_certificate_orders_total{outcome="failed"}`) and the `CertificateService` calls in the core's request log. A stored-key failure points at the key manager: see [keys-transit.md](./keys-transit.md).
6. Handshake errors: can the edge reach the core's `CertificateService` (`concord_workload_refusals_total{procedure=~".*CertificateService.*"}`, see [workload-identity.md](./workload-identity.md))? Is `CONCORD_EDGE_CERTIFICATES=true` on the core, or did the core restart without it?
7. `concord_edge_certificate_protections_total{reason}` rising: `decision_cache_full` or `lookup_rate_limited` means a flood of unknown names (scanning); known hosts keep serving from cache. No action unless real customers' first handshakes fail.
8. Refusals by the core are normal and counted in `concord_certificate_decisions_total{result="refused", refusal}`: `cname_not_verified`, `domain_inactive`, `organization_inactive`, `purpose_disabled`, `unknown_domain`, `invalid_host`, `automation_disabled`. A flood of `invalid_host` or `unknown_domain` is scanning, not a fault.

## Fix

| Finding | Action |
| :--- | :--- |
| ACME rate limit (per registered domain, 50 per week at Let's Encrypt; the core caps itself at 40 per week per registered domain and 150 per account per 3 hours) | Wait: the core backs the host off for at least an hour and the work list retries. Raise nothing. If an onboarding burst exhausted the account limit, orders resume by themselves; for a one-off big import, stage the onboarding |
| Challenge route missing or not reaching the edge | Fix `edge.customerTLS` in the chart values through Git (`entryPoint`, `httpEntryPoint`, `platformHosts`), let Argo CD sync |
| Edge cannot reach the ACME server | Fix `edge.customerTLS.acmeEgress` and the NAT or egress gateway through Git |
| ACME account key missing or wrong | Put the PEM at the OpenBao path `edge.customerTLS.acmeAccountKey.remoteKey` and let ExternalSecrets sync; the edge refuses to start without it. Every replica must hold the same key |
| Key manager failing | [keys-transit.md](./keys-transit.md) |
| Customer removed the CNAME | Nothing: the host is cleaned at the next reconcile. Ask the customer to restore the record if unintended |
| Host stuck in backoff after the cause is fixed | It retries by itself (at most 24 hours). To retry now, trigger the domain's reconcile from the admin console; do not edit the table |

## Verification

- `concord_edge_certificates_expiring_soon` returns to 0 and the alert clears.
- `concord_edge_certificate_orders_total{outcome="issued"}` rises for the affected kind and the failures stop.
- `openssl s_client -connect <edge address>:443 -servername <host>` shows a certificate for exactly that host, issued by the ACME CA.
- For a tracking host, the domain view shows the links certificate as ready.
