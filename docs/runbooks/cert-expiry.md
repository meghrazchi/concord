# Runbook: Certificate Renewal Failure

**Severity:** P2 at 14 days to expiry, P1 at 3 days · **Alert:** `concord_cert_expiry_seconds < 14d`; cert-manager `Certificate` not ready

## Symptoms

- A `Certificate` resource stuck in `Issuing`; ACME orders failing.
- For customer hostnames (tracking, MTA-STS): one tenant's host fails while others renew.

## Impact

None until expiry. After expiry: API and console clients fail TLS; SMTP clients that verify certificates stop submitting; senders that enforce MTA-STS or DANE stop delivering inbound mail.

## Immediate mitigation

Renewal starts 30 days before expiry, so the alert leaves two weeks. If a certificate is within 3 days:

1. Force a retry: `cmctl renew <certificate> -n <namespace>`.
2. If the ACME provider is down or rate-limiting, switch the issuer to the secondary ACME provider configured in `deploy/gitops/platform/cert-manager` (PR, auto-merge).

## Diagnosis

- `cmctl status certificate <name>`; read the `Order` and `Challenge` events.
- DNS-01 failures: the DNS provider token expired or lost permission, or the `_acme-challenge` record does not propagate.
- HTTP-01 failures for customer hostnames: the customer removed or changed their CNAME. This is expected behaviour, not an incident; the domain's tracking or MTA-STS record shows as mismatched in their console.
- Rate limits: too many certificates for one registered domain in a week.

## Fix

- Rotate the DNS provider token through OpenBao.
- For MX certificates, check that the TLSA pre-publish hook ran before the new key went live ([dns-drift.md](./dns-drift.md)).
- For a customer hostname that will not validate after 7 days, stop retrying and disable the feature for that domain; the tenant is notified automatically.

## Verification

- `Certificate` ready with a new `notAfter`; `concord_cert_expiry_seconds` above 30 days.
- Canaries for the endpoint are green; for MX, the DANE check in the `auth-records` job passes.
