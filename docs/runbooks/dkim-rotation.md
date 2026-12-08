# Runbook: DKIM Rotation Failing

**Severity:** P2 (platform steps) / P3 (publish and check) · **Alerts:** `ConcordDKIMRotationFailing`, `ConcordDKIMRotationPublishFailing`

How rotation works: [DNS.md §2, DKIM rotation](../DNS.md#dkim-rotation-automatic-zero-downtime). Suspected key leak: [key-compromise.md](./key-compromise.md).

## Symptoms

- `concord_dkim_rotation_failures_total{step}` rising. Platform steps: `list` (scan of due domains), `load`, `started` (key generation or sealing), `switched`, `retired`. Per-domain steps: `publish` (DNS provider write) and `check` (lookup of pending records).
- Core log `dkim rotation pass failed`, or per-domain warnings such as `dkim rotation could not load the domain`.
- `concord_dkim_rotations_total{step="switched"}` flat for days while rotations were started.

## Impact

Nothing breaks at once: the old key keeps signing until a new set is verified and switched. Keys older than the 90-day policy stay in use, which weakens the defence against a leaked key; erased keys may linger in the plan.

## Immediate mitigation

1. Platform steps: check the database and the key manager (OpenBao Transit) the rotator uses to seal new keys.
2. Do not start manual rotations while the platform step fails; each one adds a pending set.

## Diagnosis

1. Group the failures by `step`. `started` points at the key manager; `list` and `load` at the database; `switched` and `retired` at the transaction that moves states.
2. `publish` failures: the domain's DNS provider connection (expired token, changed zone). The audit log of the domain names it.
3. `check` failures: resolver trouble (compare with `ConcordDNSVerificationBurn`).

## Fix

| Finding | Action |
| :--- | :--- |
| Key manager or database | Restore it; the next pass (hourly) continues every rotation |
| One customer's provider connection | Ask the customer to reconnect the provider or publish the records shown in the DNS plan |
| Resolver | Fix Unbound on the nodes ([dns-drift.md](./dns-drift.md)) |

## Verification

- `concord_dkim_rotation_failures_total` stays flat for two passes.
- `concord_dkim_rotations_total{step="switched"}` increases for the domains that were waiting.
