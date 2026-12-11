# Runbook: OpenBao Transit (Key Encryption Key) Failing

**Severity:** P1 (unavailable) / P2 (rejected) · **Alerts:** `ConcordKeysTransitUnavailable`, `ConcordKeysTransitRejected`

How the driver works: [OPERATIONS.md, Key encryption keys](../OPERATIONS.md#key-encryption-keys-openbao-transit).

## Symptoms

- `concord_keys_transit_request_duration_seconds_count{outcome="server_error"|"network_error"}` is most of the traffic: OpenBao or the path to it is down, sealed, or has lost its leader.
- `outcome="client_error"` rising: OpenBao answers 4xx, which the driver never retries. Split by `operation`: `login` is the Kubernetes auth role or the projected token, `encrypt` and `decrypt` are the policy, mount or key name, and a `decrypt` 400 is a wrapped key Transit refuses (corrupt, or another key).
- `outcome="invalid_response"`: OpenBao answered something that is not Transit (a proxy, a wrong address).
- Callers report `UNAVAILABLE` for: sealing or opening DKIM keys, DNS provider tokens, webhook and TOTP secrets, and message content (`concord_blob_operation_errors_total` follows).

## Impact

The core needs OpenBao for every seal and every open of a secret or message body; there is no data key cache. While it is down: sends that need to sign (DKIM key) or to store content are refused as retryable (SMTP `451 4.3.0`), message reads fail, DNS automation and webhooks that need a secret stop, and the queue stops moving. Nothing is lost: retryable work resumes by itself. Ciphertexts sealed by the legacy `local` keyring (while one is configured) keep opening, since they never call OpenBao.

## Immediate mitigation

1. Check OpenBao first: `bao status` on each node (sealed? leader?), and the seal OpenBao that auto-unseals it ([ADR-028](../adr/ADR-028-self-managed-infrastructure.md)). A sealed or leaderless cluster is the common cause; restore it before anything else.
2. If a deploy or a policy change came right before the alert, revert that pull request (the chart, `deploy/infra/modules/openbao-transit`, or the OpenBao platform values).
3. Do not switch the core to the `local` driver: it is refused when `CONCORD_ENV=prod`, and ciphertexts sealed by Transit cannot be opened without it.

## Diagnosis

1. Split `concord_keys_transit_request_duration_seconds_count` by `operation` and `outcome`; `concord_keys_transit_request_duration_seconds_bucket` shows slow requests before the errors (the per-attempt timeout is `CONCORD_KEYS_TRANSIT_TIMEOUT`, 5 s).
2. `login` failing with `client_error`: the role `concord-core` of the Kubernetes auth mount must bind the `concord-core` service account in namespace `concord` with audience `openbao`. Check the pod has the `openbao-token` volume (`CONCORD_KEYS_TRANSIT_JWT_PATH`) and that the Kubernetes auth method still trusts the cluster (its reviewer token or CA rotated).
3. `encrypt` or `decrypt` failing with 403: the policy `concord-core-keys` lost a path, or the token's policies changed. 404: the mount `transit` or key `concord-kek` is missing or renamed (compare `CONCORD_KEYS_TRANSIT_MOUNT` and `CONCORD_KEYS_TRANSIT_KEY_NAME`).
4. `network_error`: the NetworkPolicy (`platform/openbao:8200` egress), the OpenBao certificate (expired, or issued by a CA the pod does not trust: [cert-expiry.md](./cert-expiry.md)), DNS.
5. Logs carry request outcomes only; they never hold tokens, keys or plaintext. Do not search for them.

## Fix

| Finding | Action |
| :--- | :--- |
| OpenBao sealed, leaderless or down | Unseal or recover it ([postgres-failover.md](./postgres-failover.md) has the same triage pattern; OpenBao restore is in [OPERATIONS.md §3](../OPERATIONS.md#3-backup-restore--disaster-recovery)). The core recovers on its own; no restart is needed |
| Role, policy, mount or key drifted | Re-apply `deploy/infra/modules/openbao-transit` through Git. Never fix it by hand in OpenBao |
| Projected token missing | Restore the `openbao-token` volume in the chart (`CONCORD_KEYS_DRIVER=transit` adds it) and roll the pods |
| Certificate or CA problem | Renew the certificate ([cert-expiry.md](./cert-expiry.md)); `CONCORD_KEYS_TRANSIT_CA_FILE` adds a bundle if the internal CA moved |
| `decrypt` 400 on stored data | A ciphertext is corrupt or the key `concord-kek` was recreated. Never delete the key (`deletion_allowed=false`); restore OpenBao from a snapshot ([region-loss.md](./region-loss.md)). Treat it as [key-compromise.md](./key-compromise.md) until ruled out |

## Verification

- `outcome` is `ok` for all requests for 15 minutes and both alerts have resolved.
- `/readyz` of `concord-core` is healthy, sends are accepted and the delivery queue drains.
- A DKIM-signed test message goes out and an old message body opens (both need the key manager).
