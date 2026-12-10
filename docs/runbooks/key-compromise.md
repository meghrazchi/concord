# Runbook: Key or Credential Compromise

**Severity:** P1 · **Trigger:** a secret found in a public place, a secret-scanning alert, unexplained use of a credential, a lost device holding a recovery share, a compromised CI run

Treat a suspected compromise as real. Rotate first, investigate second. This is a security incident: follow the evidence and notification steps in [COMPLIANCE.md §5](../COMPLIANCE.md#5-security-incidents--breach-notification).

## By type

### Customer API, SMTP, or MCP key

1. Revoke: `concordctl ops credential revoke <key_prefix>` (or the tenant does it in the console). Revocation reaches every core pod within milliseconds over NATS (30 s at most if a message is lost; see [credential-invalidation.md](./credential-invalidation.md)).
2. Keys with the `concord_` prefixes found by GitHub secret scanning are revoked automatically; confirm in the audit log.
3. Review what the key sent since first suspicious use; handle any abuse with [tenant-abuse.md](./tenant-abuse.md). Notify the tenant.

### DKIM private key (one domain)

1. Start a rotation now: `POST /v1/domains/{id}/dkim/rotate` with the tenant's `dns:write` key and an `Idempotency-Key` (or the tenant uses the MCP tool `domains.rotate_dkim`). It adds a pending key set and, with a DNS provider connection, publishes it. Without one, give the tenant the new TXT records from the answer or `GET /v1/domains/{id}/dns-plan`.
2. Signing switches to the new set once the rotator has seen its records twice, 2× TTL apart (watch `concord_dkim_rotations_total{step="switched"}` and the `domain.dkim_rotation.switch` audit entry). Until then the old key keeps signing.
3. The old set then stays published for `CONCORD_DKIM_ROTATION_RETIRE_AFTER` (7 days) before its private key is erased and its records are withdrawn ([DNS.md §2](../DNS.md#dkim-rotation-automatic-zero-downtime)). An emergency mode that withdraws the compromised public key at once is not built yet: to stop receivers from accepting it sooner, remove its `<selector>._domainkey` TXT record from the zone by hand after the switch; mail signed with it and still in transit will then fail DKIM, which is the accepted cost.
4. Find how the key leaked. Keys exist only envelope-encrypted in PostgreSQL and in worker memory.

### Key-encryption key (KEK)

1. Create a new KEK version in KMS/OpenBao Transit and make it primary.
2. Run the re-wrap job for all DEKs (`concordctl ops crypto rewrap --from v<n>`); it does not decrypt payloads.
3. If the KEK material itself may have left the KMS (as opposed to misuse of access), every protected secret must be regenerated: rotate all DKIM keys, webhook signing secrets, and TOTP secrets. Plan this as a multi-day incident.
4. Disable the old KEK version after the re-wrap is verified. Do not delete it for 30 days.

### Database or service credentials

Dynamic credentials expire within 24 h. Revoke the lease now in OpenBao (`bao lease revoke -prefix database/creds/<role>`); services fetch new ones automatically.

### CI/CD (GitHub Actions, OIDC trust, signing)

1. Disable the affected workflow and revoke environment secrets (DNS, Argo CD, seed credentials).
2. Check the OIDC trust policies have not been widened; check recent runs for unexpected jobs or actions.
3. Verify every image deployed since the suspected time: signature and provenance must name this repository's `release.yml` at a reviewed commit. Roll back anything that does not verify.
4. Rotate secrets, re-enable workflows, and require a second reviewer on workflow changes for 30 days.

### OpenBao recovery share or break-glass credential

Rekey OpenBao with a new set of shares (key ceremony in [bootstrap.md](./bootstrap.md)). Rotate the break-glass credential. Review all audit entries for its use.

## Verification

- The old credential fails when tested.
- Audit log reviewed from the earliest possible exposure; findings recorded in the incident.
- Affected customers notified where their data or sending was involved.
