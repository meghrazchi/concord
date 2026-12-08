# Runbook: ClamAV Unavailable or Stale

**Severity:** P2 (P1 if the whole pool is down for more than 10 min) · **Alerts:** `concord_clamav_signature_age_seconds > 14400`, scanner pool healthy replicas below 2, scan latency p99 above 2 s

## Symptoms

- API sends with attachments return `503` with `Retry-After`; inbound mail with attachments gets `451 4.3.0`.
- `freshclam` errors in the sidecar logs.

## Impact

The system fails closed: nothing unscanned is stored or sent. Messages without attachments are unaffected. Senders and clients retry.

## Immediate mitigation

1. Pods OOM-killed or pending: raise replicas or memory by PR (`clamd` needs about 1.5 GB per instance with the full signature set).
2. Do **not** disable scanning or switch to fail-open. There is no flag for it by design.
3. Stale signatures only: scanning continues with the old set. This is a P2 to fix within hours, not an outage.

## Diagnosis

- Pod restarts and memory; a signature reload doubles memory briefly.
- `kubectl -n concord-data get pods -l app.kubernetes.io/name=clamav` and `kubectl -n concord-data logs deploy/clamav -c freshclam` (or `-c freshclam-init` for a pod stuck initializing): can it reach `database.clamav.net` on 443 (the NetworkPolicy allows HTTPS to public addresses only), and is it being rate-limited (`429`, "cool-down")? A pool large enough to be rate-limited needs a private mirror (`freshclam.mirror` in `deploy/charts/clamav`).
- `kubectl -n concord-data exec deploy/clamav -c clamd -- clamdscan --config-file=/etc/clamav-concord/client.conf --ping 1` answers `PONG` when the engine is up.
- Scan latency by file type: an archive-heavy burst from one tenant can saturate the pool. The bomb limits (depth 3, 10,000 members, 100:1 ratio) should reject these early.

## Fix

- Restore egress or the mirror, then restart the pods one at a time (`kubectl -n concord-data rollout restart deploy/clamav`); each downloads the current set before it turns ready.
- Scale the pool; add a per-tenant concurrency limit if one tenant saturates it.

## Verification

- At least 2 healthy replicas; signature age under 2 h.
- EICAR test (generated at runtime by the canary) is detected.
- No `503` or `451 4.3.0` responses attributable to the scanner.
